package scrapers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/data"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/httpclient"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/locations"
)

const (
	// BNESlug is the stable identifier of the portal.
	BNESlug = "bne"
	// BNESource is the human-readable name shown in notifications.
	BNESource = "BNE"

	bneBaseHost       = "www.bne.cl"
	bneBaseURL        = "https://" + bneBaseHost
	bneSearchURL      = bneBaseURL + "/api/ofertas/busqueda"
	bneOfferURLPrefix = bneBaseURL + "/ofertas/"

	// BNEProxyMode and BNEProxyHost describe the Worker fallback.
	BNEProxyMode = "fallback"
	BNEProxyHost = bneBaseHost

	bnePageSize         = 20
	bneMaxPages         = 3
	bneSearchTTL        = 4 * time.Minute
	bneSearchCacheLimit = 32
	bneSearchMinDelay   = 500 * time.Millisecond
	bneSearchMaxDelay   = time.Second

	bneDatePrecisionNote = "BNE solo indica fecha de publicación (sin hora): `max_age` filtra por fecha calendario en hora de Chile."
)

var (
	bneUserAgents = []string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36",
	}
	bneMonths = [...]string{
		"ene", "feb", "mar", "abr", "may", "jun",
		"jul", "ago", "sep", "oct", "nov", "dic",
	}
	bneFallbackLocation = time.FixedZone("America/Santiago", -4*60*60)
)

type bneCatalogView struct {
	Regions      []data.BNERegion
	RegionLookup map[string]data.BNERegion
}

var (
	bneCatalogOnce sync.Once
	bneCatalog     *bneCatalogView
)

func loadBNECatalog() (*bneCatalogView, error) {
	var err error
	bneCatalogOnce.Do(func() {
		catalog, loadErr := data.Load(context.Background())
		if loadErr != nil {
			err = fmt.Errorf("load BNE catalog: %w", loadErr)
			return
		}
		bneCatalog = buildBNECatalogView(catalog.BNE())
	})
	if err != nil || bneCatalog == nil {
		return nil, err
	}
	return bneCatalog, nil
}

func buildBNECatalogView(catalog data.BNECatalog) *bneCatalogView {
	view := &bneCatalogView{
		Regions:      append([]data.BNERegion(nil), catalog.Regions...),
		RegionLookup: make(map[string]data.BNERegion, len(catalog.Regions)*4),
	}
	for _, region := range catalog.Regions {
		names := append([]string{region.Label}, region.Aliases...)
		for _, name := range names {
			key := locations.Normalize(name)
			if key == "" {
				continue
			}
			if _, exists := view.RegionLookup[key]; !exists {
				view.RegionLookup[key] = region
			}
		}
	}
	return view
}

func emptyBNECatalogView() *bneCatalogView {
	return &bneCatalogView{
		RegionLookup: make(map[string]data.BNERegion),
	}
}

// BNEOptions holds the deterministic dependencies of the scraper.
type BNEOptions struct {
	Fetcher    httpclient.Fetcher
	Clock      func() time.Time
	CacheClock func() time.Time
	Sleep      func(context.Context, time.Duration) error
	Random     func() float64
	// Location interprets calendar publication dates. Defaults to America/Santiago.
	Location *time.Location
}

type bneRecord struct {
	Job           job.Job
	PublishedDate string
}

type bneCandidateSet struct {
	Records map[string]bneRecord
	Order   []string
}

func newBNECandidateSet() bneCandidateSet {
	return bneCandidateSet{Records: make(map[string]bneRecord)}
}

func (c bneCandidateSet) clone() bneCandidateSet {
	clone := newBNECandidateSet()
	for id, record := range c.Records {
		clone.Records[id] = record
	}
	clone.Order = append(clone.Order, c.Order...)
	return clone
}

type bneContext struct {
	TermsKey   string
	RegionID   int
	CutoffDate string
}

type bneCachedSearch struct {
	ExpiresAt    time.Time
	Candidates   bneCandidateSet
	PagesFetched int
	FoundCount   int
}

type bneSearchCall struct {
	done       chan struct{}
	candidates bneCandidateSet
	pages      int
	found      int
	complete   bool
	err        error
}

type bneResolved struct {
	RegionID int
	Label    string
	Matched  bool
}

// BNEScraper searches the public BNE (Bolsa Nacional de Empleo, Chile) JSON API.
// Search items already carry the full description, so no detail fetches are needed.
type BNEScraper struct {
	BaseScraper

	fetcher    httpclient.Fetcher
	clock      func() time.Time
	cacheClock func() time.Time
	sleep      func(context.Context, time.Duration) error
	random     func() float64
	location   *time.Location
	catalog    *bneCatalogView

	mu          sync.Mutex
	searchCache map[bneContext]bneCachedSearch
	searchKeys  []bneContext
	searchCalls map[bneContext]*bneSearchCall
}

// NewBNEScraper builds a scraper. Missing dependencies receive the production
// defaults; tests inject a fake fetcher, clocks and sleeper.
func NewBNEScraper(options BNEOptions) *BNEScraper {
	fetcher := options.Fetcher
	if fetcher == nil {
		fetcher = httpclient.NewClient(httpclient.Options{
			Source:     BNESource,
			ProxyMode:  BNEProxyMode,
			ProxyHosts: []string{BNEProxyHost},
		})
	}
	clock := options.Clock
	if clock == nil {
		clock = time.Now
	}
	cacheClock := options.CacheClock
	if cacheClock == nil {
		cacheClock = clock
	}
	sleeper := options.Sleep
	if sleeper == nil {
		sleeper = sleepContext
	}
	random := options.Random
	if random == nil {
		random = rand.Float64
	}
	location := options.Location
	if location == nil {
		loaded, err := time.LoadLocation("America/Santiago")
		if err != nil {
			slog.Warn(
				"America/Santiago timezone is unavailable; using a fixed UTC-4 offset",
				"error", err,
			)
			loaded = bneFallbackLocation
		}
		location = loaded
	}
	catalog, err := loadBNECatalog()
	if err != nil {
		slog.Warn("BNE built-in location catalog is unavailable", "error", err)
		catalog = emptyBNECatalogView()
	}
	return &BNEScraper{
		BaseScraper: NewBaseScraper(BNESlug, BNESource, []string{"CL"}),
		fetcher:     fetcher,
		clock:       clock,
		cacheClock:  cacheClock,
		sleep:       sleeper,
		random:      random,
		location:    location,
		catalog:     catalog,
		searchCache: make(map[bneContext]bneCachedSearch),
		searchCalls: make(map[bneContext]*bneSearchCall),
	}
}

// Plan maps a neutral location intent to BNE's Chile region filter.
func (s *BNEScraper) Plan(intent *locations.LocationIntent) PortalPlan {
	if !s.Covers(intent) {
		return PortalPlan{Reason: s.PauseReason(intent)}
	}
	if intent == nil {
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Chile",
			Note:           bneWithDateNote("solo puede buscar ofertas en Chile y no tiene filtro de modalidad."),
		}
	}
	switch intent.Kind {
	case "worldwide":
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Chile",
			Note:           bneWithDateNote("solo puede buscar ofertas en Chile y no tiene filtro de modalidad."),
		}
	case "remote":
		if intent.Country() == nil {
			return PortalPlan{
				Supported:      true,
				SearchLocation: "Chile",
				Note:           bneWithDateNote("solo puede buscar ofertas en Chile y no tiene filtro de modalidad."),
			}
		}
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Chile",
			Note:           bneWithDateNote("BNE no tiene filtro remoto; se buscan todas las ofertas de Chile."),
		}
	case "country":
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Chile",
			Note:           bneDatePrecisionNote,
		}
	}
	if region, ok := s.findRegion(intent.City); ok {
		note := ""
		if locations.Normalize(intent.City) != locations.Normalize(region.Label) {
			note = fmt.Sprintf("BNE filtra por región: se buscará en %s.", region.Label)
		}
		return PortalPlan{
			Supported:      true,
			SearchLocation: region.Label + ", Chile",
			Note:           bneWithDateNote(note),
		}
	}
	return PortalPlan{
		Supported:      true,
		SearchLocation: "Chile",
		Note: bneWithDateNote(fmt.Sprintf(
			"no reconoció «%s» entre las regiones de Chile; se buscará en todo el país.",
			intent.City,
		)),
	}
}

func bneWithDateNote(note string) string {
	trimmed := strings.TrimSpace(note)
	if trimmed == "" {
		return bneDatePrecisionNote
	}
	return trimmed + " " + bneDatePrecisionNote
}

func (s *BNEScraper) findRegion(value string) (data.BNERegion, bool) {
	if s.catalog == nil {
		return data.BNERegion{}, false
	}
	region, ok := s.catalog.RegionLookup[locations.Normalize(value)]
	return region, ok
}

func (s *BNEScraper) resolveSearchLocation(location string) bneResolved {
	normalized := locations.Normalize(location)
	if normalized == "" || normalized == "chile" || normalized == "worldwide" ||
		normalized == "todo el mundo" || normalized == "todo chile" ||
		normalized == "remoto" || normalized == "remote" || normalized == "remoto, chile" {
		return bneResolved{Label: "Chile", Matched: true}
	}
	trimmed := strings.TrimSpace(strings.TrimSuffix(normalized, ", chile"))
	if trimmed == "" || trimmed == "chile" || trimmed == "remoto" || trimmed == "remote" {
		return bneResolved{Label: "Chile", Matched: true}
	}
	if region, ok := s.findRegion(trimmed); ok {
		return bneResolved{RegionID: region.ID, Label: region.Label, Matched: true}
	}
	return bneResolved{Label: "Chile"}
}

// FetchJobs queries the BNE search API for recent offers matching keywords and
// location. Known job IDs and offers older than the cutoff date are skipped.
func (s *BNEScraper) FetchJobs(
	ctx context.Context,
	keywords []string,
	location string,
	maxAgeHours float64,
	knownJobIDs map[string]struct{},
) ([]job.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("bne fetch jobs: %w", err)
	}
	if math.IsNaN(maxAgeHours) || math.IsInf(maxAgeHours, 0) || maxAgeHours <= 0 {
		return nil, fmt.Errorf("bne fetch jobs: invalid max age %.2f", maxAgeHours)
	}
	terms := cleanBoardTerms(keywords)
	if len(terms) == 0 {
		return []job.Job{}, nil
	}

	resolved := s.resolveSearchLocation(location)
	if !resolved.Matched {
		slog.Warn(
			"BNE location is not in the location catalog; searching all of Chile",
			"location", location,
		)
	}

	cutoffLocal := s.now().In(s.location).Add(-time.Duration(maxAgeHours * float64(time.Hour)))
	cutoffDate := cutoffLocal.Format("2006-01-02")

	headers := map[string]string{
		"User-Agent":      bneUserAgent(s.random()),
		"Accept":          "application/json",
		"Content-Type":    "application/json",
		"Accept-Language": "es-CL,es;q=0.9,en;q=0.8",
	}

	transport := "direct"
	if describer, ok := s.fetcher.(interface{ DescribeTransport() string }); ok {
		transport = describer.DescribeTransport()
	}
	slog.Info(fmt.Sprintf(
		"BNE transport: %s (region=%s cutoff=%s)",
		transport, bneRegionLabel(resolved.RegionID), cutoffDate,
	))

	key := bneContext{
		TermsKey:   boardTermsKey(terms),
		RegionID:   resolved.RegionID,
		CutoffDate: cutoffDate,
	}
	candidates, pagesFetched, foundCount, err := s.cachedCandidates(
		ctx, terms, resolved.RegionID, cutoffDate, key, headers,
	)
	if err != nil {
		return nil, err
	}

	known := knownJobIDs
	if known == nil {
		known = map[string]struct{}{}
	}
	results := make([]job.Job, 0, len(candidates.Order))
	knownCount, tooOldCount := 0, 0
	for _, id := range candidates.Order {
		record, exists := candidates.Records[id]
		if !exists {
			continue
		}
		if _, exists := known[id]; exists {
			knownCount++
			continue
		}
		if record.PublishedDate != "" && record.PublishedDate < cutoffDate {
			tooOldCount++
			continue
		}
		results = append(results, record.Job)
	}

	slog.Info(fmt.Sprintf(
		"BNE cycle: keywords=%d pages=%d found=%d unique=%d known=%d too_old=%d returned=%d",
		len(terms), pagesFetched, foundCount, len(candidates.Records),
		knownCount, tooOldCount, len(results),
	))
	return results, nil
}

func bneRegionLabel(regionID int) string {
	if regionID <= 0 {
		return "all"
	}
	return strconv.Itoa(regionID)
}

func (s *BNEScraper) now() time.Time { return s.clock().UTC() }

// BeginCycle resets per-cycle HTTP transport state such as the circuit breaker.
func (s *BNEScraper) BeginCycle() {
	if s.fetcher != nil {
		s.fetcher.BeginCycle()
	}
}

func bneRetryCount(retries int) *int { return &retries }

func bneUserAgent(value float64) string {
	index := int(math.Floor(value * float64(len(bneUserAgents))))
	if index < 0 {
		index = 0
	}
	if index >= len(bneUserAgents) {
		index = len(bneUserAgents) - 1
	}
	return bneUserAgents[index]
}

func (s *BNEScraper) searchDelay() time.Duration {
	return bneDelay(bneSearchMinDelay, bneSearchMaxDelay, s.random())
}

func bneDelay(minimum, maximum time.Duration, value float64) time.Duration {
	if math.IsNaN(value) {
		value = 0.5
	}
	if value < 0 {
		value = 0
	}
	if value > 1 {
		value = 1
	}
	span := maximum - minimum
	return minimum + time.Duration(value*float64(span))
}

func (s *BNEScraper) cachedCandidates(
	ctx context.Context,
	terms []string,
	regionID int,
	cutoffDate string,
	key bneContext,
	headers map[string]string,
) (bneCandidateSet, int, int, error) {
	now := s.cacheClock()
	s.mu.Lock()
	if cached, ok := s.searchCache[key]; ok && cached.ExpiresAt.After(now) {
		s.mu.Unlock()
		return cached.Candidates.clone(), cached.PagesFetched, cached.FoundCount, nil
	}
	if call, ok := s.searchCalls[key]; ok {
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return bneCandidateSet{}, 0, 0, fmt.Errorf("wait for BNE search: %w", ctx.Err())
		case <-call.done:
			return call.candidates.clone(), call.pages, call.found, call.err
		}
	}
	call := &bneSearchCall{done: make(chan struct{})}
	s.searchCalls[key] = call
	s.mu.Unlock()

	candidates, pages, found, complete, err := s.searchCandidates(
		ctx, terms, regionID, cutoffDate, headers,
	)
	if err == nil && complete {
		expiresAt := s.cacheClock().Add(bneSearchTTL)
		s.mu.Lock()
		s.pruneSearchCache(s.cacheClock())
		if _, exists := s.searchCache[key]; !exists {
			s.searchKeys = append(s.searchKeys, key)
		}
		s.searchCache[key] = bneCachedSearch{
			ExpiresAt:    expiresAt,
			Candidates:   candidates.clone(),
			PagesFetched: pages,
			FoundCount:   found,
		}
		s.mu.Unlock()
	}

	call.candidates = candidates.clone()
	call.pages = pages
	call.found = found
	call.complete = complete
	call.err = err
	s.mu.Lock()
	delete(s.searchCalls, key)
	s.mu.Unlock()
	close(call.done)
	return candidates, pages, found, err
}

func (s *BNEScraper) pruneSearchCache(now time.Time) {
	for _, key := range s.searchKeys {
		if cached, ok := s.searchCache[key]; ok && !cached.ExpiresAt.After(now) {
			delete(s.searchCache, key)
		}
	}
	remaining := make([]bneContext, 0, len(s.searchKeys))
	for _, key := range s.searchKeys {
		if _, ok := s.searchCache[key]; ok {
			remaining = append(remaining, key)
		}
	}
	s.searchKeys = remaining
	for len(s.searchKeys) > bneSearchCacheLimit {
		oldest := s.searchKeys[0]
		delete(s.searchCache, oldest)
		s.searchKeys = s.searchKeys[1:]
	}
}

type bneSearchRequest struct {
	TextoBusqueda    string `json:"textoBusqueda,omitempty"`
	IDsRegion        []int  `json:"idsRegion,omitempty"`
	FechaPublicacion string `json:"fechaPublicacion,omitempty"`
}

func (s *BNEScraper) searchCandidates(
	ctx context.Context,
	terms []string,
	regionID int,
	cutoffDate string,
	headers map[string]string,
) (bneCandidateSet, int, int, bool, error) {
	candidates := newBNECandidateSet()
	pagesFetched, foundCount := 0, 0
	complete := true

	for _, keyword := range terms {
		seenForKeyword := make(map[string]struct{})
		payload := bneSearchRequest{
			TextoBusqueda:    keyword,
			FechaPublicacion: cutoffDate,
		}
		if regionID > 0 {
			payload.IDsRegion = []int{regionID}
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return bneCandidateSet{}, 0, 0, false, fmt.Errorf("encode BNE search body: %w", err)
		}

		for page := 0; page < bneMaxPages; page++ {
			if err := ctx.Err(); err != nil {
				return bneCandidateSet{}, 0, 0, false, fmt.Errorf("bne search: %w", err)
			}
			if s.fetcher.CircuitOpen() {
				slog.Warn(
					"BNE search circuit open; keeping jobs from previous keywords",
					"retained", len(candidates.Records),
				)
				complete = false
				return candidates, pagesFetched, foundCount, complete, nil
			}

			params := map[string]string{
				"page": strconv.Itoa(page),
				"size": strconv.Itoa(bnePageSize),
			}
			response, err := s.fetcher.Fetch(ctx, httpclient.Request{
				Method:  http.MethodPost,
				URL:     bneSearchURL,
				Params:  params,
				Headers: headers,
				Body:    body,
				Retries: bneRetryCount(2),
				Label:   fmt.Sprintf("search '%s' page %d", keyword, page+1),
			})
			if err != nil {
				if ctx.Err() != nil {
					return bneCandidateSet{}, 0, 0, false, fmt.Errorf("bne search: %w", ctx.Err())
				}
				slog.Warn(
					"BNE search stopped for keyword at page",
					"keyword", keyword, "page", page+1, "error", err,
				)
				complete = false
				break
			}
			if response == nil {
				slog.Warn(
					"BNE search stopped for keyword at page",
					"keyword", keyword, "page", page+1, "error", err,
				)
				complete = false
				break
			}
			if !response.IsSuccess() {
				slog.Warn(
					"BNE search returned a non-success status",
					"keyword", keyword, "page", page+1, "status", response.StatusCode,
				)
				complete = false
				break
			}

			parsed, err := bneParseSearchPage(response.Body)
			if err != nil {
				slog.Warn(
					"BNE search returned invalid JSON",
					"keyword", keyword, "page", page+1, "error", err,
				)
				complete = false
				break
			}
			pagesFetched++
			foundCount += len(parsed.Content)
			if len(parsed.Content) == 0 {
				break
			}

			newForKeyword := 0
			for _, item := range parsed.Content {
				record, ok := bneRecordFromItem(item)
				if !ok {
					continue
				}
				if _, seen := seenForKeyword[record.Job.ID]; !seen {
					seenForKeyword[record.Job.ID] = struct{}{}
					newForKeyword++
				}
				if _, exists := candidates.Records[record.Job.ID]; exists {
					continue
				}
				candidates.Records[record.Job.ID] = record
				candidates.Order = append(candidates.Order, record.Job.ID)
			}

			if parsed.Last || len(parsed.Content) < bnePageSize || newForKeyword == 0 {
				break
			}
			if parsed.TotalPages > 0 && page+1 >= parsed.TotalPages {
				break
			}
			if page+1 < bneMaxPages {
				if err := s.sleep(ctx, s.searchDelay()); err != nil {
					return bneCandidateSet{}, 0, 0, false, fmt.Errorf("bne search delay: %w", err)
				}
			}
		}
	}
	return candidates, pagesFetched, foundCount, complete, nil
}

type bneSearchPage struct {
	Content       []bneOfferItem `json:"content"`
	TotalElements int            `json:"totalElements"`
	TotalPages    int            `json:"totalPages"`
	Last          bool           `json:"last"`
}

type bneOfferItem struct {
	ID               int64           `json:"id"`
	CodigoOferta     string          `json:"codigoOferta"`
	NombrePuesto     string          `json:"nombrePuesto"`
	Descripcion      string          `json:"descripcion"`
	FechaPublicacion string          `json:"fechaPublicacion"`
	Empresario       *bneEmpresario  `json:"empresario"`
	Region           *bneNamedEntity `json:"region"`
	Comuna           *bneNamedEntity `json:"comuna"`
}

type bneEmpresario struct {
	NombreComercial string `json:"nombreComercial"`
	Logotipo        string `json:"logotipo"`
}

type bneNamedEntity struct {
	ID     int    `json:"id"`
	Nombre string `json:"nombre"`
}

func bneParseSearchPage(body []byte) (bneSearchPage, error) {
	var page bneSearchPage
	if err := json.Unmarshal(body, &page); err != nil {
		return bneSearchPage{}, fmt.Errorf("decode BNE search JSON: %w", err)
	}
	return page, nil
}

func bneRecordFromItem(item bneOfferItem) (bneRecord, bool) {
	if item.ID <= 0 {
		return bneRecord{}, false
	}
	title := strings.Join(strings.Fields(item.NombrePuesto), " ")
	if title == "" {
		return bneRecord{}, false
	}
	id := strconv.FormatInt(item.ID, 10)

	company := ""
	logoURL := ""
	if item.Empresario != nil {
		company = strings.Join(strings.Fields(item.Empresario.NombreComercial), " ")
		logoURL = bneLogoURL(item.Empresario.Logotipo)
	}
	if company == "" {
		company = "No especificada"
	}

	comuna := ""
	region := ""
	if item.Comuna != nil {
		comuna = strings.Join(strings.Fields(item.Comuna.Nombre), " ")
	}
	if item.Region != nil {
		region = strings.Join(strings.Fields(item.Region.Nombre), " ")
	}
	location := bneFormatLocation(comuna, region)

	publishedDate, publishedDisplay := bneParseDate(item.FechaPublicacion)

	description := strings.ReplaceAll(item.Descripcion, "\r\n", "\n")
	description = strings.ReplaceAll(description, "\r", "\n")
	description = strings.TrimSpace(description)

	return bneRecord{
		Job: job.Job{
			ID:             id,
			Title:          title,
			Company:        company,
			Location:       location,
			URL:            bneOfferURLPrefix + id,
			Source:         BNESource,
			PublishedAt:    publishedDisplay,
			CompanyLogoURL: logoURL,
			Description:    description,
		},
		PublishedDate: publishedDate,
	}, true
}

func bneFormatLocation(comuna, region string) string {
	switch {
	case comuna != "" && region != "":
		if strings.EqualFold(comuna, region) {
			return comuna
		}
		return comuna + ", " + region
	case comuna != "":
		return comuna
	case region != "":
		return region
	default:
		return "Chile"
	}
}

func bneLogoURL(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	parsed, err := url.Parse(value)
	if err != nil || !isHTTPScheme(parsed.Scheme) || parsed.Hostname() == "" {
		return ""
	}
	return parsed.String()
}

func bneParseDate(raw string) (canonical, display string) {
	text := strings.TrimSpace(raw)
	if len(text) >= 10 {
		text = text[:10]
	}
	parsed, err := time.Parse("2006-01-02", text)
	if err != nil {
		return "", ""
	}
	return text, fmt.Sprintf("%d %s %d", parsed.Day(), bneMonths[int(parsed.Month())-1], parsed.Year())
}

var _ Scraper = (*BNEScraper)(nil)
