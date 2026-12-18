package scrapers

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/data"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/httpclient"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/locations"
	"github.com/PuerkitoBio/goquery"
)

const (
	// LaborumSlug is the stable identifier of the portal.
	LaborumSlug = "laborum"
	// LaborumSource is the human-readable name shown in notifications.
	LaborumSource = "Laborum"

	laborumBaseHost       = "www.laborum.cl"
	laborumBaseURL        = "https://" + laborumBaseHost
	laborumSearchURL      = laborumBaseURL + "/api/avisos/searchV2"
	laborumOfferURLPrefix = laborumBaseURL + "/empleos/"
	laborumSiteID         = "BMCL"

	// LaborumProxyMode and LaborumProxyHost describe the Worker fallback.
	LaborumProxyMode = "fallback"
	LaborumProxyHost = laborumBaseHost

	laborumPageSize         = 20
	laborumMaxPages         = 3
	laborumSearchTTL        = 4 * time.Minute
	laborumSearchCacheLimit = 32
	laborumSearchMinDelay   = 500 * time.Millisecond
	laborumSearchMaxDelay   = time.Second
	laborumRemoteSuffix     = " (Remoto)"
)

var (
	laborumUserAgents = []string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36",
	}
	laborumMonths = [...]string{
		"ene", "feb", "mar", "abr", "may", "jun",
		"jul", "ago", "sep", "oct", "nov", "dic",
	}
	laborumSlugPattern      = regexp.MustCompile(`[^a-z0-9]+`)
	laborumFallbackLocation = time.FixedZone("America/Santiago", -4*60*60)
)

type laborumCatalogView struct {
	Regions      []data.LaborumRegion
	RegionLookup map[string]data.LaborumRegion
}

var (
	laborumCatalogOnce sync.Once
	laborumCatalog     *laborumCatalogView
)

func loadLaborumCatalog() (*laborumCatalogView, error) {
	var err error
	laborumCatalogOnce.Do(func() {
		catalog, loadErr := data.Load(context.Background())
		if loadErr != nil {
			err = fmt.Errorf("load Laborum catalog: %w", loadErr)
			return
		}
		laborumCatalog = buildLaborumCatalogView(catalog.Laborum())
	})
	if err != nil || laborumCatalog == nil {
		return nil, err
	}
	return laborumCatalog, nil
}

func buildLaborumCatalogView(catalog data.LaborumCatalog) *laborumCatalogView {
	view := &laborumCatalogView{
		Regions:      append([]data.LaborumRegion(nil), catalog.Regions...),
		RegionLookup: make(map[string]data.LaborumRegion, len(catalog.Regions)*4),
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

func emptyLaborumCatalogView() *laborumCatalogView {
	return &laborumCatalogView{
		RegionLookup: make(map[string]data.LaborumRegion),
	}
}

// LaborumOptions holds the deterministic dependencies of the scraper.
type LaborumOptions struct {
	Fetcher    httpclient.Fetcher
	Clock      func() time.Time
	CacheClock func() time.Time
	Sleep      func(context.Context, time.Duration) error
	Random     func() float64
	// Location interprets naive fechaHoraPublicacion values. Defaults to America/Santiago.
	Location *time.Location
}

type laborumCandidateSet struct {
	Records map[string]job.Job
	Order   []string
}

func newLaborumCandidateSet() laborumCandidateSet {
	return laborumCandidateSet{Records: make(map[string]job.Job)}
}

func (c laborumCandidateSet) clone() laborumCandidateSet {
	clone := newLaborumCandidateSet()
	for id, record := range c.Records {
		clone.Records[id] = record
	}
	clone.Order = append(clone.Order, c.Order...)
	return clone
}

type laborumContext struct {
	TermsKey   string
	RegionSlug string
	RemoteOnly bool
	DateFilter string
}

type laborumCachedSearch struct {
	ExpiresAt    time.Time
	Candidates   laborumCandidateSet
	PagesFetched int
	FoundCount   int
}

type laborumSearchCall struct {
	done       chan struct{}
	candidates laborumCandidateSet
	pages      int
	found      int
	complete   bool
	err        error
}

type laborumResolved struct {
	RegionSlug string
	Label      string
	RemoteOnly bool
	Matched    bool
}

// LaborumScraper queries the public Laborum.cl (Chile) searchV2 JSON API.
// Search items already include the full description, company, logo and exact
// publication timestamp, so no per-job detail requests are needed.
type LaborumScraper struct {
	BaseScraper

	fetcher    httpclient.Fetcher
	clock      func() time.Time
	cacheClock func() time.Time
	sleep      func(context.Context, time.Duration) error
	random     func() float64
	location   *time.Location
	catalog    *laborumCatalogView
	preSession string

	mu                 sync.Mutex
	searchCache        map[laborumContext]laborumCachedSearch
	searchKeys         []laborumContext
	searchCalls        map[laborumContext]*laborumSearchCall
	onSingleflightWait func()
}

// NewLaborumScraper builds a scraper. Missing dependencies receive the
// production defaults; tests inject a fake fetcher, clocks and sleeper.
func NewLaborumScraper(options LaborumOptions) *LaborumScraper {
	fetcher := options.Fetcher
	if fetcher == nil {
		fetcher = httpclient.NewClient(httpclient.Options{
			Source:     LaborumSource,
			ProxyMode:  LaborumProxyMode,
			ProxyHosts: []string{LaborumProxyHost},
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
			loaded = laborumFallbackLocation
		}
		location = loaded
	}
	catalog, err := loadLaborumCatalog()
	if err != nil {
		slog.Warn("Laborum built-in location catalog is unavailable", "error", err)
		catalog = emptyLaborumCatalogView()
	}
	return &LaborumScraper{
		BaseScraper: NewBaseScraper(LaborumSlug, LaborumSource, []string{"CL"}),
		fetcher:     fetcher,
		clock:       clock,
		cacheClock:  cacheClock,
		sleep:       sleeper,
		random:      random,
		location:    location,
		catalog:     catalog,
		preSession:  laborumNewSessionToken(),
		searchCache: make(map[laborumContext]laborumCachedSearch),
		searchCalls: make(map[laborumContext]*laborumSearchCall),
	}
}

func laborumNewSessionToken() string {
	var b [16]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Plan maps a neutral location intent to Laborum's Chile region and remote filters.
func (s *LaborumScraper) Plan(intent *locations.LocationIntent) PortalPlan {
	if !s.Covers(intent) {
		return PortalPlan{Reason: s.PauseReason(intent)}
	}
	if intent == nil {
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Chile",
			Note:           "solo puede buscar ofertas en Chile y sin filtro de modalidad.",
		}
	}
	switch intent.Kind {
	case "worldwide":
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Chile",
			Note:           "solo puede buscar ofertas en Chile y sin filtro de modalidad.",
		}
	case "remote":
		if intent.Country() == nil {
			return PortalPlan{
				Supported:      true,
				SearchLocation: "Remoto, Chile",
				Note:           "solo puede buscar ofertas remotas en Chile.",
			}
		}
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Remoto, Chile",
		}
	case "country":
		return PortalPlan{Supported: true, SearchLocation: "Chile"}
	}
	if region, ok := s.findRegion(intent.City); ok {
		note := ""
		if locations.Normalize(intent.City) != locations.Normalize(region.Label) {
			note = fmt.Sprintf("Laborum filtra por región: se buscará en %s.", region.Label)
		}
		return PortalPlan{
			Supported:      true,
			SearchLocation: region.Label + ", Chile",
			Note:           note,
		}
	}
	return PortalPlan{
		Supported:      true,
		SearchLocation: "Chile",
		Note: fmt.Sprintf(
			"no reconoció «%s» entre las regiones de Chile; se buscará en todo el país.",
			intent.City,
		),
	}
}

func (s *LaborumScraper) findRegion(value string) (data.LaborumRegion, bool) {
	if s.catalog == nil {
		return data.LaborumRegion{}, false
	}
	region, ok := s.catalog.RegionLookup[locations.Normalize(value)]
	return region, ok
}

func (s *LaborumScraper) resolveSearchLocation(location string) laborumResolved {
	normalized := locations.Normalize(location)
	if normalized == "" || normalized == "chile" || normalized == "worldwide" ||
		normalized == "todo el mundo" || normalized == "todo chile" {
		return laborumResolved{Label: "Chile", Matched: true}
	}
	if normalized == "remoto" || normalized == "remote" ||
		normalized == "remoto, chile" || normalized == "remote, chile" {
		return laborumResolved{Label: "Remoto, Chile", RemoteOnly: true, Matched: true}
	}
	trimmed := strings.TrimSpace(strings.TrimSuffix(normalized, ", chile"))
	if trimmed == "" || trimmed == "chile" {
		return laborumResolved{Label: "Chile", Matched: true}
	}
	if trimmed == "remoto" || trimmed == "remote" {
		return laborumResolved{Label: "Remoto, Chile", RemoteOnly: true, Matched: true}
	}
	if region, ok := s.findRegion(trimmed); ok {
		return laborumResolved{RegionSlug: region.Slug, Label: region.Label, Matched: true}
	}
	return laborumResolved{Label: "Chile"}
}

// FetchJobs queries the Laborum searchV2 API for recent offers matching keywords
// and location, filtering out known IDs and offers older than maxAgeHours.
func (s *LaborumScraper) FetchJobs(
	ctx context.Context,
	keywords []string,
	location string,
	maxAgeHours float64,
	knownJobIDs map[string]struct{},
) ([]job.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("laborum fetch jobs: %w", err)
	}
	if math.IsNaN(maxAgeHours) || math.IsInf(maxAgeHours, 0) || maxAgeHours <= 0 {
		return nil, fmt.Errorf("laborum fetch jobs: invalid max age %.2f", maxAgeHours)
	}
	terms := cleanBoardTerms(keywords)
	if len(terms) == 0 {
		return []job.Job{}, nil
	}

	resolved := s.resolveSearchLocation(location)
	if !resolved.Matched {
		slog.Warn(
			"Laborum location is not in the location catalog; searching all of Chile",
			"location", location,
		)
	}

	cutoff := s.now().Add(-time.Duration(maxAgeHours * float64(time.Hour)))
	dateFilter := laborumDateFilter(maxAgeHours)

	headers := map[string]string{
		"User-Agent":          laborumUserAgent(s.random()),
		"Accept":              "application/json",
		"Content-Type":        "application/json",
		"Accept-Language":     "es-CL,es;q=0.9,en;q=0.8",
		"x-site-id":           laborumSiteID,
		"x-pre-session-token": s.preSession,
		"Origin":              laborumBaseURL,
		"Referer":             laborumBaseURL + "/empleos.html",
	}

	transport := "direct"
	if describer, ok := s.fetcher.(interface{ DescribeTransport() string }); ok {
		transport = describer.DescribeTransport()
	}
	slog.Info(fmt.Sprintf(
		"Laborum transport: %s (region=%s remote=%t)",
		transport, dashOrValue(resolved.RegionSlug), resolved.RemoteOnly,
	))

	key := laborumContext{
		TermsKey:   boardTermsKey(terms),
		RegionSlug: resolved.RegionSlug,
		RemoteOnly: resolved.RemoteOnly,
		DateFilter: dateFilter,
	}
	paginationCutoff := s.now().Add(-laborumDateFilterWindow(dateFilter))
	candidates, pagesFetched, foundCount, err := s.cachedCandidates(
		ctx, terms, resolved.RegionSlug, resolved.RemoteOnly, dateFilter, paginationCutoff, key, headers,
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
		if record.PublishedAtDatetime == nil || record.PublishedAtDatetime.UTC().Before(cutoff) {
			tooOldCount++
			continue
		}
		results = append(results, record)
	}

	slog.Info(fmt.Sprintf(
		"Laborum cycle: keywords=%d pages=%d found=%d unique=%d known=%d too_old=%d returned=%d",
		len(terms), pagesFetched, foundCount, len(candidates.Records),
		knownCount, tooOldCount, len(results),
	))
	return results, nil
}

// BeginCycle resets per-cycle transport state on the underlying fetcher.
func (s *LaborumScraper) BeginCycle() {
	if s.fetcher != nil {
		s.fetcher.BeginCycle()
	}
}

func laborumDateFilter(maxAgeHours float64) string {
	switch {
	case maxAgeHours <= 24:
		return "publicacion-menor-a-2-dias"
	case maxAgeHours <= 72:
		return "publicacion-menor-a-3-dias"
	case maxAgeHours <= 168:
		return "publicacion-menor-a-7-dias"
	default:
		return "publicacion-menor-a-1-mes"
	}
}

func laborumDateFilterWindow(dateFilter string) time.Duration {
	switch dateFilter {
	case "publicacion-menor-a-2-dias":
		return 48 * time.Hour
	case "publicacion-menor-a-3-dias":
		return 72 * time.Hour
	case "publicacion-menor-a-7-dias":
		return 168 * time.Hour
	default:
		return 31 * 24 * time.Hour
	}
}

func (s *LaborumScraper) now() time.Time { return s.clock().UTC() }

func laborumRetryCount(retries int) *int { return &retries }

func laborumUserAgent(value float64) string {
	index := int(math.Floor(value * float64(len(laborumUserAgents))))
	if index < 0 {
		index = 0
	}
	if index >= len(laborumUserAgents) {
		index = len(laborumUserAgents) - 1
	}
	return laborumUserAgents[index]
}

func (s *LaborumScraper) searchDelay() time.Duration {
	return laborumDelay(laborumSearchMinDelay, laborumSearchMaxDelay, s.random())
}

func laborumDelay(minimum, maximum time.Duration, value float64) time.Duration {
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

func (s *LaborumScraper) cachedCandidates(
	ctx context.Context,
	terms []string,
	regionSlug string,
	remoteOnly bool,
	dateFilter string,
	cutoff time.Time,
	key laborumContext,
	headers map[string]string,
) (laborumCandidateSet, int, int, error) {
	var call *laborumSearchCall
	for {
		now := s.cacheClock()
		s.mu.Lock()
		if cached, ok := s.searchCache[key]; ok && cached.ExpiresAt.After(now) {
			s.mu.Unlock()
			return cached.Candidates.clone(), cached.PagesFetched, cached.FoundCount, nil
		}
		if existing, ok := s.searchCalls[key]; ok {
			waitHook := s.onSingleflightWait
			s.mu.Unlock()
			if waitHook != nil {
				waitHook()
			}
			select {
			case <-ctx.Done():
				return laborumCandidateSet{}, 0, 0, fmt.Errorf("wait for Laborum search: %w", ctx.Err())
			case <-existing.done:
				if existing.err != nil &&
					(errors.Is(existing.err, context.Canceled) || errors.Is(existing.err, context.DeadlineExceeded)) &&
					ctx.Err() == nil {
					continue
				}
				return existing.candidates.clone(), existing.pages, existing.found, existing.err
			}
		}
		call = &laborumSearchCall{done: make(chan struct{})}
		s.searchCalls[key] = call
		s.mu.Unlock()
		break
	}

	candidates, pages, found, complete, err := s.searchCandidates(
		ctx, terms, regionSlug, remoteOnly, dateFilter, cutoff, headers,
	)
	if err == nil && complete {
		expiresAt := s.cacheClock().Add(laborumSearchTTL)
		s.mu.Lock()
		if _, exists := s.searchCache[key]; !exists {
			s.searchKeys = append(s.searchKeys, key)
		}
		s.searchCache[key] = laborumCachedSearch{
			ExpiresAt:    expiresAt,
			Candidates:   candidates.clone(),
			PagesFetched: pages,
			FoundCount:   found,
		}
		s.pruneSearchCache(s.cacheClock())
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

func (s *LaborumScraper) pruneSearchCache(now time.Time) {
	for _, key := range s.searchKeys {
		if cached, ok := s.searchCache[key]; ok && !cached.ExpiresAt.After(now) {
			delete(s.searchCache, key)
		}
	}
	remaining := make([]laborumContext, 0, len(s.searchKeys))
	for _, key := range s.searchKeys {
		if _, ok := s.searchCache[key]; ok {
			remaining = append(remaining, key)
		}
	}
	s.searchKeys = remaining
	for len(s.searchKeys) > laborumSearchCacheLimit {
		oldest := s.searchKeys[0]
		delete(s.searchCache, oldest)
		s.searchKeys = s.searchKeys[1:]
	}
}

type laborumFilter struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

type laborumSearchRequest struct {
	Filtros []laborumFilter `json:"filtros"`
	Query   string          `json:"query,omitempty"`
}

func (s *LaborumScraper) searchCandidates(
	ctx context.Context,
	terms []string,
	regionSlug string,
	remoteOnly bool,
	dateFilter string,
	cutoff time.Time,
	headers map[string]string,
) (laborumCandidateSet, int, int, bool, error) {
	candidates := newLaborumCandidateSet()
	pagesFetched, foundCount := 0, 0
	complete := true
	var firstErr error

	baseFilters := make([]laborumFilter, 0, 3)
	if dateFilter != "" {
		baseFilters = append(baseFilters, laborumFilter{
			ID:    "dias_fecha_publicacion",
			Value: dateFilter,
		})
	}
	if regionSlug != "" {
		baseFilters = append(baseFilters, laborumFilter{
			ID:    "provincia",
			Value: regionSlug,
		})
	}
	if remoteOnly {
		baseFilters = append(baseFilters, laborumFilter{
			ID:    "modalidad_trabajo",
			Value: "remoto",
		})
	}

	for _, keyword := range terms {
		seenForKeyword := make(map[string]struct{})
		payload := laborumSearchRequest{
			Filtros: baseFilters,
			Query:   keyword,
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return laborumCandidateSet{}, 0, 0, false, fmt.Errorf("encode Laborum search body: %w", err)
		}

		for page := 0; page < laborumMaxPages; page++ {
			if err := ctx.Err(); err != nil {
				return laborumCandidateSet{}, 0, 0, false, fmt.Errorf("laborum search: %w", err)
			}
			if s.fetcher.CircuitOpen() {
				slog.Warn(
					"Laborum search circuit open; keeping jobs from previous keywords",
					"retained", len(candidates.Records),
				)
				complete = false
				return candidates, pagesFetched, foundCount, complete, nil
			}

			params := map[string]string{
				"pageSize": strconv.Itoa(laborumPageSize),
				"page":     strconv.Itoa(page),
				"sort":     "RECIENTES",
			}
			response, err := s.fetcher.Fetch(ctx, httpclient.Request{
				Method:  http.MethodPost,
				URL:     laborumSearchURL,
				Params:  params,
				Headers: headers,
				Body:    body,
				Retries: laborumRetryCount(2),
				Label:   fmt.Sprintf("search '%s' page %d", keyword, page+1),
			})
			if err != nil && ctx.Err() != nil {
				return laborumCandidateSet{}, 0, 0, false, fmt.Errorf("laborum search: %w", ctx.Err())
			}
			if err != nil || response == nil {
				if firstErr == nil {
					if err != nil {
						firstErr = fmt.Errorf("laborum search '%s' page %d: %w", keyword, page+1, err)
					} else {
						firstErr = fmt.Errorf("laborum search '%s' page %d: empty response", keyword, page+1)
					}
				}
				slog.Warn(
					"Laborum search stopped for keyword at page",
					"keyword", keyword, "page", page+1, "error", err,
				)
				complete = false
				break
			}
			if !response.IsSuccess() {
				if firstErr == nil {
					firstErr = fmt.Errorf("laborum search '%s' page %d: HTTP %d", keyword, page+1, response.StatusCode)
				}
				slog.Warn(
					"Laborum search returned a non-success status",
					"keyword", keyword, "page", page+1, "status", response.StatusCode,
				)
				complete = false
				break
			}

			parsed, err := laborumParseSearchPage(response.Body)
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("laborum search '%s' page %d: %w", keyword, page+1, err)
				}
				slog.Warn(
					"Laborum search returned invalid JSON",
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
			recentOnPage := 0
			for _, item := range parsed.Content {
				record, ok := laborumJobFromItem(item, s.location)
				if !ok {
					continue
				}
				if record.PublishedAtDatetime != nil && !record.PublishedAtDatetime.UTC().Before(cutoff) {
					recentOnPage++
				}
				if _, seen := seenForKeyword[record.ID]; !seen {
					seenForKeyword[record.ID] = struct{}{}
					newForKeyword++
				}
				if _, exists := candidates.Records[record.ID]; exists {
					continue
				}
				candidates.Records[record.ID] = record
				candidates.Order = append(candidates.Order, record.ID)
			}

			if len(parsed.Content) < laborumPageSize || newForKeyword == 0 || recentOnPage == 0 {
				break
			}
			if parsed.Total > 0 && (page+1)*laborumPageSize >= parsed.Total {
				break
			}
			if page+1 < laborumMaxPages {
				if err := s.sleep(ctx, s.searchDelay()); err != nil {
					return laborumCandidateSet{}, 0, 0, false, fmt.Errorf("laborum search delay: %w", err)
				}
			}
		}
	}
	if pagesFetched == 0 && firstErr != nil {
		return laborumCandidateSet{}, 0, 0, false, firstErr
	}
	return candidates, pagesFetched, foundCount, complete, nil
}

type laborumSearchPage struct {
	Number  int                `json:"number"`
	Size    int                `json:"size"`
	Total   int                `json:"total"`
	Content []laborumOfferItem `json:"content"`
}

type laborumOfferItem struct {
	ID                   int64  `json:"id"`
	Titulo               string `json:"titulo"`
	Detalle              string `json:"detalle"`
	Empresa              string `json:"empresa"`
	Confidencial         bool   `json:"confidencial"`
	LogoURL              string `json:"logoURL"`
	FechaHoraPublicacion string `json:"fechaHoraPublicacion"`
	FechaPublicacion     string `json:"fechaPublicacion"`
	Localizacion         string `json:"localizacion"`
	ModalidadTrabajo     string `json:"modalidadTrabajo"`
}

func laborumParseSearchPage(body []byte) (laborumSearchPage, error) {
	var page laborumSearchPage
	if err := json.Unmarshal(body, &page); err != nil {
		return laborumSearchPage{}, fmt.Errorf("decode Laborum search JSON: %w", err)
	}
	if page.Content == nil {
		return laborumSearchPage{}, fmt.Errorf("decode Laborum search JSON: missing content field")
	}
	return page, nil
}

func laborumJobFromItem(item laborumOfferItem, loc *time.Location) (job.Job, bool) {
	if item.ID <= 0 {
		return job.Job{}, false
	}
	title := strings.Join(strings.Fields(html.UnescapeString(item.Titulo)), " ")
	if title == "" {
		return job.Job{}, false
	}
	id := strconv.FormatInt(item.ID, 10)

	posted, hasTime, ok := laborumParseDate(item.FechaHoraPublicacion, item.FechaPublicacion, loc)
	if !ok {
		return job.Job{}, false
	}

	company := strings.Join(strings.Fields(html.UnescapeString(item.Empresa)), " ")
	if company == "" {
		if item.Confidencial {
			company = "Confidencial"
		} else {
			company = "No especificada"
		}
	}

	location := strings.Join(strings.Fields(html.UnescapeString(item.Localizacion)), " ")
	if location == "" {
		location = "Chile"
	}
	modality := strings.ToLower(strings.TrimSpace(item.ModalidadTrabajo))
	if strings.Contains(modality, "remoto") && !strings.Contains(strings.ToLower(location), "remoto") {
		if location == "Chile" {
			location = "Remoto, Chile"
		} else {
			location += laborumRemoteSuffix
		}
	}

	publishedUTC := posted.UTC()
	return job.Job{
		ID:                  id,
		Title:               title,
		Company:             company,
		Location:            location,
		URL:                 laborumOfferURL(title, id),
		Source:              LaborumSource,
		PublishedAt:         laborumFormatPublished(posted, hasTime),
		CompanyLogoURL:      laborumLogoURL(item.LogoURL),
		Description:         laborumCleanDescription(item.Detalle),
		PublishedAtDatetime: &publishedUTC,
	}, true
}

func laborumOfferURL(title, id string) string {
	slug := strings.Trim(laborumSlugPattern.ReplaceAllString(locations.Normalize(title), "-"), "-")
	if slug == "" {
		return laborumOfferURLPrefix + id + ".html"
	}
	if len(slug) > 80 {
		slug = strings.TrimRight(slug[:80], "-")
	}
	return laborumOfferURLPrefix + slug + "-" + id + ".html"
}

func laborumLogoURL(raw string) string {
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

func laborumCleanDescription(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var text string
	if strings.Contains(trimmed, "<") && strings.Contains(trimmed, ">") {
		spaced := strings.NewReplacer(
			"</p>", "</p>\n",
			"</div>", "</div>\n",
			"</li>", "</li>\n",
			"</h1>", "</h1>\n",
			"</h2>", "</h2>\n",
			"</h3>", "</h3>\n",
			"</h4>", "</h4>\n",
			"</tr>", "</tr>\n",
			"<br>", "\n",
			"<br/>", "\n",
			"<br />", "\n",
			"<BR>", "\n",
			"<BR/>", "\n",
			"<BR />", "\n",
		).Replace(trimmed)
		if doc, err := goquery.NewDocumentFromReader(strings.NewReader("<div>" + spaced + "</div>")); err == nil {
			doc.Find("script, style").Remove()
			text = doc.Text()
		} else {
			text = html.UnescapeString(trimmed)
		}
	} else {
		text = html.UnescapeString(trimmed)
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		if normalized := strings.Join(strings.Fields(line), " "); normalized != "" {
			cleaned = append(cleaned, normalized)
		}
	}
	return strings.Join(cleaned, "\n")
}

func laborumParseDate(dateTimeText, dateOnlyText string, loc *time.Location) (time.Time, bool, bool) {
	if loc == nil {
		loc = laborumFallbackLocation
	}
	layouts := []struct {
		layout  string
		hasTime bool
	}{
		{"02-01-2006 15:04:05", true},
		{"02-01-2006 15:04", true},
		{"2006-01-02 15:04:05", true},
		{time.RFC3339, true},
		{"02-01-2006", false},
		{"2006-01-02", false},
	}
	for _, raw := range []string{strings.TrimSpace(dateTimeText), strings.TrimSpace(dateOnlyText)} {
		if raw == "" {
			continue
		}
		for _, entry := range layouts {
			if entry.layout == time.RFC3339 {
				if parsed, err := time.Parse(entry.layout, raw); err == nil {
					return parsed.In(loc), entry.hasTime, true
				}
				continue
			}
			if parsed, err := time.ParseInLocation(entry.layout, raw, loc); err == nil {
				return parsed, entry.hasTime, true
			}
		}
	}
	return time.Time{}, false, false
}

func laborumFormatPublished(value time.Time, hasTime bool) string {
	if !hasTime {
		return fmt.Sprintf(
			"%d %s %d",
			value.Day(), laborumMonths[int(value.Month())-1], value.Year(),
		)
	}
	return fmt.Sprintf(
		"%d %s %d, %02d:%02d",
		value.Day(), laborumMonths[int(value.Month())-1], value.Year(),
		value.Hour(), value.Minute(),
	)
}

var _ Scraper = (*LaborumScraper)(nil)
