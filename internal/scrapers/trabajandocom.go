package scrapers

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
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
	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/PuerkitoBio/goquery"
)

const (
	// TrabajandoSlug is the stable identifier of the portal.
	TrabajandoSlug = "trabajandocom"
	// TrabajandoSource is the human-readable name shown in notifications.
	TrabajandoSource = "Trabajando.com"

	trabajandoBaseHost        = "www.trabajando.cl"
	trabajandoBaseURL         = "https://" + trabajandoBaseHost
	trabajandoSearchURL       = trabajandoBaseURL + "/api/searchjob"
	trabajandoDetailURLPrefix = trabajandoBaseURL + "/api/ofertas/"
	trabajandoOfferURLPrefix  = trabajandoBaseURL + "/trabajo/"

	// TrabajandoProxyMode and TrabajandoProxyHost describe the Worker fallback.
	TrabajandoProxyMode = "fallback"
	TrabajandoProxyHost = trabajandoBaseHost

	// trabajandoRemoteJornadaID corresponds to "Teletrabajo" in Trabajando.cl facets.
	trabajandoRemoteJornadaID = "9"

	trabajandoPageSize       = 15
	trabajandoMaxPages       = 3
	trabajandoMaxDetails     = 25
	trabajandoDetailMinDelay = 400 * time.Millisecond
	trabajandoDetailMaxDelay = 900 * time.Millisecond
	trabajandoSearchMinDelay = 500 * time.Millisecond
	trabajandoSearchMaxDelay = time.Second
	trabajandoDetailTTL      = 6 * time.Hour
	trabajandoDetailLimit    = 500
	trabajandoSearchTTL      = 4 * time.Minute
	trabajandoDeferredTTL    = 3 * time.Hour
	trabajandoDeferredLimit  = 200
	trabajandoDeferredMaxCtx = 50
	trabajandoRemoteSuffix   = " (Remoto)"
)

var (
	trabajandoUserAgents = []string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36",
	}
	trabajandoMonths = [...]string{
		"ene", "feb", "mar", "abr", "may", "jun",
		"jul", "ago", "sep", "oct", "nov", "dic",
	}
	trabajandoFallbackLocation = time.FixedZone("America/Santiago", -4*60*60)
)

type trabajandoCatalogView struct {
	Regions        []data.TrabajandoRegion
	RegionLookup   map[string]data.TrabajandoRegion
	KeywordAliases map[string][]string
}

var (
	trabajandoCatalogOnce sync.Once
	trabajandoCatalog     *trabajandoCatalogView
)

func loadTrabajandoCatalog() (*trabajandoCatalogView, error) {
	var err error
	trabajandoCatalogOnce.Do(func() {
		catalog, loadErr := data.Load(context.Background())
		if loadErr != nil {
			err = fmt.Errorf("load Trabajando.com catalog: %w", loadErr)
			return
		}
		trabajandoCatalog = buildTrabajandoCatalogView(catalog.Trabajando(), catalog.KeywordAliases())
	})
	if err != nil || trabajandoCatalog == nil {
		return nil, err
	}
	return trabajandoCatalog, nil
}

func buildTrabajandoCatalogView(
	catalog data.TrabajandoCatalog, keywordAliases map[string][]string,
) *trabajandoCatalogView {
	view := &trabajandoCatalogView{
		Regions:        append([]data.TrabajandoRegion(nil), catalog.Regions...),
		RegionLookup:   make(map[string]data.TrabajandoRegion, len(catalog.Regions)*4),
		KeywordAliases: keywordAliases,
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

func emptyTrabajandoCatalogView() *trabajandoCatalogView {
	return &trabajandoCatalogView{
		RegionLookup:   make(map[string]data.TrabajandoRegion),
		KeywordAliases: make(map[string][]string),
	}
}

// TrabajandoOptions holds the deterministic dependencies of the scraper.
type TrabajandoOptions struct {
	Fetcher    httpclient.Fetcher
	Clock      func() time.Time
	CacheClock func() time.Time
	Sleep      func(context.Context, time.Duration) error
	Random     func() float64
	// Location interprets naive fechaPublicacion values. Defaults to America/Santiago.
	Location *time.Location
}

type trabajandoCandidateSet struct {
	Records map[string]job.Job
	Order   []string
}

func newTrabajandoCandidateSet() trabajandoCandidateSet {
	return trabajandoCandidateSet{Records: make(map[string]job.Job)}
}

func (c trabajandoCandidateSet) clone() trabajandoCandidateSet {
	clone := newTrabajandoCandidateSet()
	for id, record := range c.Records {
		clone.Records[id] = record
	}
	clone.Order = append(clone.Order, c.Order...)
	return clone
}

type trabajandoContext struct {
	TermsKey   string
	RegionID   string
	RemoteOnly bool
}

type trabajandoCachedSearch struct {
	ExpiresAt  time.Time
	Candidates trabajandoCandidateSet
	Pages      int
	Found      int
}

type trabajandoSearchCall struct {
	done       chan struct{}
	candidates trabajandoCandidateSet
	pages      int
	found      int
	err        error
}

type trabajandoDetailEntry struct {
	ExpiresAt time.Time
	Job       job.Job
}

type trabajandoDeferredEntry struct {
	ExpiresAt time.Time
	Job       job.Job
}

type trabajandoDeferredState struct {
	Order []string
	Items map[string]trabajandoDeferredEntry
}

type trabajandoResolved struct {
	RegionID   string
	RemoteOnly bool
	Matched    bool
}

type trabajandoSearchResponse struct {
	CantidadRegistros int                     `json:"cantidadRegistros"`
	CantidadPaginas   int                     `json:"cantidadPaginas"`
	PaginaActual      int                     `json:"paginaActual"`
	Ofertas           []trabajandoSearchOffer `json:"ofertas"`
}

type trabajandoSearchOffer struct {
	IDOferta          int64  `json:"idOferta"`
	NombreCargo       string `json:"nombreCargo"`
	URLLogo           string `json:"urlLogo"`
	NombreEmpresa     string `json:"nombreEmpresa"`
	DescripcionOferta string `json:"descripcionOferta"`
	PublicadoHace     string `json:"publicadoHace"`
	Ubicacion         string `json:"ubicacion"`
	NombreJornada     string `json:"nombreJornada"`
	FechaPublicacion  string `json:"fechaPublicacion"`
}

type trabajandoDetailResponse struct {
	IDOferta              int64  `json:"idOferta"`
	Slug                  string `json:"slug"`
	NombreCargo           string `json:"nombreCargo"`
	NombreEmpresaFantasia string `json:"nombreEmpresaFantasia"`
	DescripcionOferta     string `json:"descripcionOferta"`
	RequisitosMinimos     string `json:"requisitosMinimos"`
	NombreJornada         string `json:"nombreJornada"`
	URLLogo               string `json:"urlLogo"`
	Ubicacion             *struct {
		NombreRegion string `json:"nombreRegion"`
		NombreComuna string `json:"nombreComuna"`
	} `json:"ubicacion"`
}

// TrabajandoScraper queries Trabajando.cl's JSON search API, filters by
// exact publication time and enriches pending offers via /api/ofertas/{id}.
type TrabajandoScraper struct {
	BaseScraper

	fetcher    httpclient.Fetcher
	clock      func() time.Time
	cacheClock func() time.Time
	sleep      func(context.Context, time.Duration) error
	random     func() float64
	location   *time.Location
	catalog    *trabajandoCatalogView

	mu          sync.Mutex
	detailCache map[string]trabajandoDetailEntry
	detailOrder []string
	searchCache map[trabajandoContext]trabajandoCachedSearch
	searchCalls map[trabajandoContext]*trabajandoSearchCall
	deferred    map[trabajandoContext]*trabajandoDeferredState
}

// NewTrabajandoScraper builds a scraper. Missing dependencies receive the
// production defaults; tests inject a replay fetcher, clocks and sleeper.
func NewTrabajandoScraper(options TrabajandoOptions) *TrabajandoScraper {
	fetcher := options.Fetcher
	if fetcher == nil {
		fetcher = httpclient.NewClient(httpclient.Options{
			Source:     TrabajandoSource,
			ProxyMode:  TrabajandoProxyMode,
			ProxyHosts: []string{TrabajandoProxyHost},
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
			loaded = trabajandoFallbackLocation
		}
		location = loaded
	}
	catalog, err := loadTrabajandoCatalog()
	if err != nil {
		slog.Warn("Trabajando.com built-in location catalog is unavailable", "error", err)
		catalog = emptyTrabajandoCatalogView()
	}

	return &TrabajandoScraper{
		BaseScraper: NewBaseScraper(TrabajandoSlug, TrabajandoSource, []string{"CL"}),
		fetcher:     fetcher,
		clock:       clock,
		cacheClock:  cacheClock,
		sleep:       sleeper,
		random:      random,
		location:    location,
		catalog:     catalog,
		detailCache: make(map[string]trabajandoDetailEntry),
		searchCache: make(map[trabajandoContext]trabajandoCachedSearch),
		searchCalls: make(map[trabajandoContext]*trabajandoSearchCall),
		deferred:    make(map[trabajandoContext]*trabajandoDeferredState),
	}
}

// Plan maps a neutral location intent to Trabajando.cl's Chilean regions and
// Teletrabajo modality filter.
func (s *TrabajandoScraper) Plan(intent *locations.LocationIntent) PortalPlan {
	if !s.Covers(intent) {
		return PortalPlan{Reason: s.PauseReason(intent)}
	}
	if intent == nil || intent.Kind == "worldwide" {
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Chile",
			Note:           "solo cubre ofertas de Chile; incluye ofertas presenciales y remotas.",
		}
	}
	if intent.Kind == "remote" {
		if intent.CountryCode == "" {
			return PortalPlan{
				Supported:      true,
				SearchLocation: "Remoto, Chile",
				Note:           "solo cubre ofertas remotas (Teletrabajo) en Chile.",
			}
		}
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Remoto, Chile",
			Note:           "filtra por modalidad Teletrabajo en Chile.",
		}
	}
	if intent.Kind == "country" {
		return PortalPlan{Supported: true, SearchLocation: "Chile"}
	}

	if region, ok := s.findRegion(intent.City); ok {
		note := ""
		if locations.Normalize(intent.City) != locations.Normalize(region.Label) {
			note = fmt.Sprintf(
				"filtra por región; se busca en %s.", region.Label,
			)
		}
		return PortalPlan{
			Supported:      true,
			SearchLocation: region.Label + ", Chile",
			Note:           note,
		}
	}
	if intent.ChileBucketCity != "" {
		if region, ok := s.findRegion(intent.ChileBucketCity); ok {
			return PortalPlan{
				Supported:      true,
				SearchLocation: region.Label + ", Chile",
				Note: fmt.Sprintf(
					"filtra por región; se busca en %s.", region.Label,
				),
			}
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

func (s *TrabajandoScraper) findRegion(value string) (data.TrabajandoRegion, bool) {
	if s.catalog == nil {
		return data.TrabajandoRegion{}, false
	}
	region, ok := s.catalog.RegionLookup[locations.Normalize(value)]
	return region, ok
}

func (s *TrabajandoScraper) resolveSearchLocation(location string) trabajandoResolved {
	normalized := locations.Normalize(location)
	if normalized == "" || normalized == "chile" || normalized == "worldwide" || normalized == "todo el mundo" {
		return trabajandoResolved{Matched: true}
	}
	if normalized == "remoto" || normalized == "remote" ||
		normalized == "remoto, chile" || normalized == "remote, chile" {
		return trabajandoResolved{RemoteOnly: true, Matched: true}
	}

	rest := normalized
	if strings.HasSuffix(rest, ", chile") {
		rest = strings.TrimSpace(strings.TrimSuffix(rest, ", chile"))
	} else if strings.HasPrefix(rest, "chile, ") {
		rest = strings.TrimSpace(strings.TrimPrefix(rest, "chile, "))
	}
	if rest == "" {
		return trabajandoResolved{Matched: true}
	}
	if rest == "remoto" || rest == "remote" {
		return trabajandoResolved{RemoteOnly: true, Matched: true}
	}
	if region, ok := s.findRegion(rest); ok {
		return trabajandoResolved{RegionID: region.ID, Matched: true}
	}
	return trabajandoResolved{Matched: false}
}

// FetchJobs queries Trabajando.cl for recent matching jobs and enriches each
// pending job with its full description and canonical slug URL.
func (s *TrabajandoScraper) FetchJobs(
	ctx context.Context,
	keywords []string,
	location string,
	maxAgeHours float64,
	knownJobIDs map[string]struct{},
) ([]job.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("trabajandocom fetch jobs: %w", err)
	}
	if math.IsNaN(maxAgeHours) || math.IsInf(maxAgeHours, 0) {
		return nil, fmt.Errorf("trabajandocom fetch jobs: invalid max age %.2f", maxAgeHours)
	}
	terms := cleanBoardTerms(keywords)
	if len(terms) == 0 {
		return []job.Job{}, nil
	}

	resolved := s.resolveSearchLocation(location)
	if !resolved.Matched {
		slog.Warn(
			"Trabajando.com: location is not in the catalog; searching all of Chile",
			"source", s.Source(),
			"location", location,
		)
	}

	headers := map[string]string{
		"User-Agent":      s.pickUserAgent(),
		"Accept":          "application/json",
		"Accept-Language": "es-CL,es;q=0.9,en;q=0.8",
	}

	s.fetcher.BeginCycle()
	slog.Info(
		"Trabajando.com search starting",
		"source", s.Source(),
		"region", resolved.RegionID,
		"remote_only", resolved.RemoteOnly,
	)

	searchCtx := trabajandoContext{
		TermsKey:   boardTermsKey(terms),
		RegionID:   resolved.RegionID,
		RemoteOnly: resolved.RemoteOnly,
	}
	candidates, pagesFetched, foundCount, err := s.cachedCandidates(
		ctx, terms, resolved.RegionID, resolved.RemoteOnly, headers, searchCtx,
	)
	if err != nil {
		return nil, err
	}

	nowUTC := s.clock().UTC()
	cutoff := nowUTC.Add(-time.Duration(maxAgeHours * float64(time.Hour)))

	knownCount := 0
	for _, id := range candidates.Order {
		if _, known := knownJobIDs[id]; known {
			knownCount++
		}
	}

	pendingOrder := make([]string, 0, len(candidates.Order))
	pendingMap := make(map[string]job.Job, len(candidates.Order))
	tooOldCount := 0
	titleSkips := 0

	// Include still-recent deferred items first so they are retried in FIFO order.
	for _, deferredJob := range s.activeDeferred(searchCtx, knownJobIDs, cutoff) {
		if _, exists := pendingMap[deferredJob.ID]; exists {
			continue
		}
		if !s.matchesTitleKeywords(deferredJob.Title, terms) {
			titleSkips++
			continue
		}
		pendingMap[deferredJob.ID] = deferredJob
		pendingOrder = append(pendingOrder, deferredJob.ID)
	}
	for _, id := range candidates.Order {
		if _, known := knownJobIDs[id]; known {
			continue
		}
		if _, exists := pendingMap[id]; exists {
			continue
		}
		card := candidates.Records[id]
		if card.PublishedAtDatetime != nil && card.PublishedAtDatetime.UTC().Before(cutoff) {
			tooOldCount++
			continue
		}
		if !s.matchesTitleKeywords(card.Title, terms) {
			titleSkips++
			continue
		}
		pendingMap[id] = card
		pendingOrder = append(pendingOrder, id)
	}

	enriched := make([]job.Job, 0, len(pendingOrder))
	remainingOrder := make([]string, 0)
	remainingMap := make(map[string]job.Job)
	cachedCount, fetchedCount, expiredCount, errorCount := 0, 0, 0, 0
	detailRetries := httpclient.DefaultDetailRetries

	for index, id := range pendingOrder {
		if s.fetcher.CircuitOpen() || fetchedCount >= trabajandoMaxDetails {
			for _, deferredID := range pendingOrder[index:] {
				if _, exists := remainingMap[deferredID]; !exists {
					remainingOrder = append(remainingOrder, deferredID)
					remainingMap[deferredID] = pendingMap[deferredID]
				}
			}
			break
		}

		card := pendingMap[id]
		if cached, ok := s.cachedDetail(id); ok {
			cachedCount++
			merged := mergeTrabajandoCardAndCached(card, cached)
			if merged.PublishedAtDatetime == nil || !merged.PublishedAtDatetime.UTC().Before(cutoff) {
				enriched = append(enriched, merged)
			} else {
				tooOldCount++
			}
			continue
		}

		response, fetchErr := s.fetcher.Fetch(ctx, httpclient.Request{
			URL:     trabajandoDetailURLPrefix + id,
			Headers: headers,
			Retries: &detailRetries,
			Label:   "job " + id,
		})
		fetchedCount++
		if fetchErr != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("trabajandocom detail %s: %w", id, ctx.Err())
			}
			errorCount++
			remainingOrder = append(remainingOrder, id)
			remainingMap[id] = card
			continue
		}
		if response.StatusCode == http.StatusNotFound {
			expiredCount++
			continue
		}
		if !response.IsSuccess() {
			errorCount++
			remainingOrder = append(remainingOrder, id)
			remainingMap[id] = card
			continue
		}

		detailed, ok := parseTrabajandoDetail(response.Body, card)
		if !ok {
			slog.Warn(
				"Trabajando.com job detail returned invalid JSON; using card data",
				"source", s.Source(),
				"job_id", id,
			)
			detailed = card
		}
		s.storeDetail(id, detailed)
		enriched = append(enriched, detailed)

		if index+1 < len(pendingOrder) && fetchedCount < trabajandoMaxDetails {
			if err := s.sleep(ctx, s.delay(trabajandoDetailMinDelay, trabajandoDetailMaxDelay)); err != nil {
				return nil, fmt.Errorf("trabajandocom detail delay: %w", err)
			}
		}
	}

	s.updateDeferred(searchCtx, remainingOrder, remainingMap)

	slog.Info(
		fmt.Sprintf(
			"Trabajando.com cycle: keywords=%d pages=%d found=%d unique=%d known=%d cached=%d fetched=%d deferred=%d too_old=%d title_skips=%d expired=%d errors=%d",
			len(terms), pagesFetched, foundCount, len(candidates.Order),
			knownCount, cachedCount, fetchedCount, len(remainingOrder),
			tooOldCount, titleSkips, expiredCount, errorCount,
		),
		"source", s.Source(),
	)
	return enriched, nil
}

func (s *TrabajandoScraper) matchesTitleKeywords(title string, terms []string) bool {
	if strings.TrimSpace(title) == "" {
		return false
	}
	var aliases map[string][]string
	if s.catalog != nil {
		aliases = s.catalog.KeywordAliases
	}
	for _, term := range terms {
		normalized := matching.Normalize(term)
		if normalized == "" {
			continue
		}
		if matching.ContainsTerm(title, normalized) {
			return true
		}
		for _, alias := range aliases[normalized] {
			if matching.ContainsTerm(title, alias) {
				return true
			}
		}
	}
	return false
}

func mergeTrabajandoCardAndCached(card, cached job.Job) job.Job {
	merged := cached
	if card.PublishedAtDatetime != nil {
		merged.PublishedAtDatetime = card.PublishedAtDatetime
		merged.PublishedAt = card.PublishedAt
	}
	return merged
}

func (s *TrabajandoScraper) cachedCandidates(
	ctx context.Context,
	terms []string,
	regionID string,
	remoteOnly bool,
	headers map[string]string,
	key trabajandoContext,
) (trabajandoCandidateSet, int, int, error) {
	now := s.cacheClock()
	s.mu.Lock()
	if cached, ok := s.searchCache[key]; ok && cached.ExpiresAt.After(now) {
		s.mu.Unlock()
		return cached.Candidates.clone(), cached.Pages, cached.Found, nil
	}
	if call, ok := s.searchCalls[key]; ok {
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return trabajandoCandidateSet{}, 0, 0, fmt.Errorf("wait for Trabajando.com search: %w", ctx.Err())
		case <-call.done:
			return call.candidates.clone(), call.pages, call.found, call.err
		}
	}
	call := &trabajandoSearchCall{done: make(chan struct{})}
	s.searchCalls[key] = call
	s.mu.Unlock()

	candidates, pages, found, complete, err := s.searchCandidates(ctx, terms, regionID, remoteOnly, headers)
	if err == nil && complete {
		s.mu.Lock()
		s.pruneSearchCache(s.cacheClock())
		s.searchCache[key] = trabajandoCachedSearch{
			ExpiresAt:  s.cacheClock().Add(trabajandoSearchTTL),
			Candidates: candidates.clone(),
			Pages:      pages,
			Found:      found,
		}
		s.mu.Unlock()
	}

	s.mu.Lock()
	delete(s.searchCalls, key)
	s.mu.Unlock()
	call.candidates = candidates.clone()
	call.pages = pages
	call.found = found
	call.err = err
	close(call.done)
	return candidates, pages, found, err
}

func (s *TrabajandoScraper) searchCandidates(
	ctx context.Context,
	terms []string,
	regionID string,
	remoteOnly bool,
	headers map[string]string,
) (trabajandoCandidateSet, int, int, bool, error) {
	candidates := newTrabajandoCandidateSet()
	pagesFetched := 0
	foundCount := 0
	complete := true

	for _, keyword := range terms {
		if s.fetcher.CircuitOpen() {
			slog.Warn(
				"Trabajando.com search circuit open; keeping jobs from previous keywords",
				"source", s.Source(),
				"retained", len(candidates.Order),
			)
			complete = false
			break
		}

		maxPages := trabajandoMaxPages
		for page := 1; page <= maxPages; page++ {
			if s.fetcher.CircuitOpen() {
				complete = false
				break
			}
			params := map[string]string{
				"palabraClave": keyword,
				"pagina":       strconv.Itoa(page),
				"orden":        "FECHA_PUBLICACION",
			}
			if regionID != "" {
				params["region"] = regionID
			}
			if remoteOnly {
				params["jornadas"] = trabajandoRemoteJornadaID
			}
			response, err := s.fetcher.Fetch(ctx, httpclient.Request{
				URL:     trabajandoSearchURL,
				Params:  params,
				Headers: headers,
				Label:   fmt.Sprintf("search '%s' page %d", keyword, page),
			})
			if err != nil {
				if ctx.Err() != nil {
					return trabajandoCandidateSet{}, 0, 0, false, fmt.Errorf("trabajandocom search: %w", ctx.Err())
				}
				slog.Warn(
					"Trabajando.com search stopped for keyword",
					"source", s.Source(),
					"keyword", keyword,
					"page", page,
					"error", err,
				)
				complete = false
				break
			}
			if !response.IsSuccess() {
				slog.Warn(
					"Trabajando.com search returned non-success status",
					"source", s.Source(),
					"keyword", keyword,
					"page", page,
					"status", response.StatusCode,
				)
				complete = false
				break
			}

			var payload trabajandoSearchResponse
			if err := json.Unmarshal(response.Body, &payload); err != nil {
				slog.Warn(
					"Trabajando.com search returned invalid JSON",
					"source", s.Source(),
					"keyword", keyword,
					"page", page,
					"error", err,
				)
				complete = false
				break
			}

			pagesFetched++
			foundCount += len(payload.Ofertas)
			if payload.CantidadPaginas > 0 && payload.CantidadPaginas < maxPages {
				maxPages = payload.CantidadPaginas
			}
			if len(payload.Ofertas) == 0 {
				break
			}

			newJobs := 0
			for _, offer := range payload.Ofertas {
				card, ok := s.parseSearchOffer(offer)
				if !ok {
					continue
				}
				if _, exists := candidates.Records[card.ID]; exists {
					continue
				}
				candidates.Records[card.ID] = card
				candidates.Order = append(candidates.Order, card.ID)
				newJobs++
			}

			if page >= maxPages || len(payload.Ofertas) < trabajandoPageSize || newJobs == 0 {
				break
			}
			if err := s.sleep(ctx, s.delay(trabajandoSearchMinDelay, trabajandoSearchMaxDelay)); err != nil {
				return trabajandoCandidateSet{}, 0, 0, false, fmt.Errorf("trabajandocom page delay: %w", err)
			}
		}
	}

	return candidates, pagesFetched, foundCount, complete, nil
}

func (s *TrabajandoScraper) parseSearchOffer(offer trabajandoSearchOffer) (job.Job, bool) {
	if offer.IDOferta <= 0 {
		return job.Job{}, false
	}
	title := cleanWhitespace(offer.NombreCargo)
	if title == "" {
		return job.Job{}, false
	}

	id := strconv.FormatInt(offer.IDOferta, 10)
	company := cleanWhitespace(offer.NombreEmpresa)
	if company == "" {
		company = "No especificada"
	}
	locationText := formatTrabajandoLocation(offer.Ubicacion, offer.NombreJornada)
	posted := parseTrabajandoPublished(offer.FechaPublicacion, s.location)
	publishedLabel := cleanWhitespace(offer.PublicadoHace)
	if posted != nil {
		publishedLabel = formatTrabajandoPublished(*posted, s.location)
	}

	return job.Job{
		ID:                  id,
		Title:               title,
		Company:             company,
		Location:            locationText,
		URL:                 trabajandoOfferURLPrefix + id,
		Source:              TrabajandoSource,
		PublishedAt:         publishedLabel,
		CompanyLogoURL:      cleanTrabajandoLogo(offer.URLLogo),
		Description:         trabajandoHTMLText(offer.DescripcionOferta),
		PublishedAtDatetime: posted,
	}, true
}

func parseTrabajandoDetail(body []byte, card job.Job) (job.Job, bool) {
	var detail trabajandoDetailResponse
	if err := json.Unmarshal(body, &detail); err != nil {
		return job.Job{}, false
	}
	if detail.IDOferta == 0 && strings.TrimSpace(detail.NombreCargo) == "" &&
		strings.TrimSpace(detail.DescripcionOferta) == "" {
		return job.Job{}, false
	}

	enriched := card
	if title := cleanWhitespace(detail.NombreCargo); title != "" {
		enriched.Title = title
	}
	if company := cleanWhitespace(detail.NombreEmpresaFantasia); company != "" {
		enriched.Company = company
	}
	if slug := cleanTrabajandoSlug(detail.Slug); slug != "" {
		enriched.URL = trabajandoOfferURLPrefix + slug
	}
	if logo := cleanTrabajandoLogo(detail.URLLogo); logo != "" {
		enriched.CompanyLogoURL = logo
	}

	jornada := detail.NombreJornada
	if detail.Ubicacion != nil {
		parts := make([]string, 0, 2)
		if comuna := cleanWhitespace(detail.Ubicacion.NombreComuna); comuna != "" {
			parts = append(parts, comuna)
		}
		if region := cleanWhitespace(detail.Ubicacion.NombreRegion); region != "" {
			parts = append(parts, region)
		}
		if len(parts) > 0 {
			enriched.Location = formatTrabajandoLocation(strings.Join(parts, ", "), jornada)
		} else if jornada != "" {
			enriched.Location = formatTrabajandoLocation(enriched.Location, jornada)
		}
	} else if jornada != "" {
		enriched.Location = formatTrabajandoLocation(enriched.Location, jornada)
	}

	sections := make([]string, 0, 2)
	if desc := trabajandoHTMLText(detail.DescripcionOferta); desc != "" {
		sections = append(sections, desc)
	}
	if req := trabajandoHTMLText(detail.RequisitosMinimos); req != "" {
		sections = append(sections, req)
	}
	if len(sections) > 0 {
		enriched.Description = strings.Join(sections, "\n\n")
	}

	return enriched, true
}

func parseTrabajandoPublished(raw string, loc *time.Location) *time.Time {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil
	}
	if loc == nil {
		loc = trabajandoFallbackLocation
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		time.RFC3339,
		"2006-01-02",
	} {
		var parsed time.Time
		var err error
		if layout == time.RFC3339 {
			parsed, err = time.Parse(layout, text)
		} else {
			parsed, err = time.ParseInLocation(layout, text, loc)
		}
		if err == nil {
			utc := parsed.UTC()
			return &utc
		}
	}
	return nil
}

func formatTrabajandoPublished(value time.Time, loc *time.Location) string {
	if loc == nil {
		loc = trabajandoFallbackLocation
	}
	local := value.In(loc)
	return fmt.Sprintf(
		"%d %s %d, %02d:%02d",
		local.Day(), trabajandoMonths[int(local.Month())-1], local.Year(), local.Hour(), local.Minute(),
	)
}

func formatTrabajandoLocation(rawLocation, rawJornada string) string {
	locationText := cleanWhitespace(rawLocation)
	jornada := strings.ToLower(cleanWhitespace(rawJornada))
	isRemote := strings.Contains(jornada, "teletrabajo") || strings.Contains(jornada, "remoto")
	if isRemote {
		lower := strings.ToLower(locationText)
		if locationText == "" {
			return "Remoto"
		}
		if !strings.Contains(lower, "remoto") {
			return locationText + trabajandoRemoteSuffix
		}
	}
	if locationText == "" {
		return "No especificada"
	}
	return locationText
}

func cleanTrabajandoSlug(raw string) string {
	slug := strings.TrimSpace(raw)
	if slug == "" || strings.Contains(slug, "..") ||
		strings.ContainsAny(slug, "/\\?# \t\r\n@") {
		return ""
	}
	return slug
}

func cleanTrabajandoLogo(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	base, err := url.Parse(trabajandoBaseURL)
	if err != nil {
		return ""
	}
	ref, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	resolved := base.ResolveReference(ref)
	if !isHTTPScheme(resolved.Scheme) || strings.TrimSpace(resolved.Host) == "" {
		return ""
	}
	return resolved.String()
}

const (
	trabajandoMaxRawHTMLBytes  = 200_000
	trabajandoMaxDescRunes     = 20_000
	trabajandoMaxHTMLWalkDepth = 64
)

func trabajandoHTMLText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) > trabajandoMaxRawHTMLBytes {
		trimmed = truncateUTF8Bytes(trimmed, trabajandoMaxRawHTMLBytes)
	}
	unescaped := html.UnescapeString(trimmed)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader("<div>" + unescaped + "</div>"))
	if err != nil {
		return truncateRunesCap(cleanWhitespace(unescaped), trabajandoMaxDescRunes)
	}
	doc.Find("script, style, noscript").Remove()
	var (
		lines   []string
		current strings.Builder
	)
	flush := func() {
		if text := cleanWhitespace(current.String()); text != "" {
			lines = append(lines, text)
		}
		current.Reset()
	}
	trabajandoCollectText(doc.Selection, &lines, &current, flush, 0)
	flush()
	if len(lines) > 0 {
		return truncateRunesCap(strings.Join(lines, "\n"), trabajandoMaxDescRunes)
	}
	return truncateRunesCap(cleanWhitespace(doc.Text()), trabajandoMaxDescRunes)
}

func trabajandoCollectText(
	selection *goquery.Selection,
	lines *[]string,
	current *strings.Builder,
	flush func(),
	depth int,
) {
	if selection == nil || depth > trabajandoMaxHTMLWalkDepth {
		return
	}
	selection.Contents().Each(func(_ int, child *goquery.Selection) {
		switch goquery.NodeName(child) {
		case "#text":
			if text := child.Text(); text != "" {
				current.WriteString(text)
			}
		case "#comment":
			return
		case "br":
			flush()
		case "p", "li", "div", "ul", "ol", "h1", "h2", "h3", "h4", "h5", "h6":
			flush()
			trabajandoCollectText(child, lines, current, flush, depth+1)
			flush()
		default:
			trabajandoCollectText(child, lines, current, flush, depth+1)
		}
	})
}

func truncateUTF8Bytes(value string, maxBytes int) string {
	if maxBytes <= 0 || len(value) <= maxBytes {
		return value
	}
	cut := 0
	for index := range value {
		if index > maxBytes {
			break
		}
		cut = index
	}
	return value[:cut]
}

func truncateRunesCap(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	count := 0
	for index := range value {
		if count == limit {
			return value[:index]
		}
		count++
	}
	return value
}

func cleanWhitespace(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func (s *TrabajandoScraper) cachedDetail(jobID string) (job.Job, bool) {
	now := s.cacheClock()
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.detailCache[jobID]
	if !ok {
		return job.Job{}, false
	}
	if !entry.ExpiresAt.After(now) {
		delete(s.detailCache, jobID)
		return job.Job{}, false
	}
	return entry.Job, true
}

func (s *TrabajandoScraper) storeDetail(jobID string, record job.Job) {
	now := s.cacheClock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.detailCache) >= trabajandoDetailLimit {
		remaining := make([]string, 0, len(s.detailOrder))
		for _, id := range s.detailOrder {
			if entry, ok := s.detailCache[id]; ok && entry.ExpiresAt.After(now) {
				remaining = append(remaining, id)
			} else {
				delete(s.detailCache, id)
			}
		}
		s.detailOrder = remaining
		for len(s.detailCache) >= trabajandoDetailLimit && len(s.detailOrder) > 0 {
			oldest := s.detailOrder[0]
			s.detailOrder = s.detailOrder[1:]
			delete(s.detailCache, oldest)
		}
	}
	if _, exists := s.detailCache[jobID]; !exists {
		s.detailOrder = append(s.detailOrder, jobID)
	}
	s.detailCache[jobID] = trabajandoDetailEntry{
		ExpiresAt: now.Add(trabajandoDetailTTL),
		Job:       record,
	}
}

func (s *TrabajandoScraper) activeDeferred(
	contextKey trabajandoContext, known map[string]struct{}, cutoff time.Time,
) []job.Job {
	now := s.cacheClock()
	s.mu.Lock()
	defer s.mu.Unlock()
	state, ok := s.deferred[contextKey]
	if !ok {
		return nil
	}
	result := make([]job.Job, 0, len(state.Order))
	for _, id := range state.Order {
		entry, exists := state.Items[id]
		if !exists || !entry.ExpiresAt.After(now) {
			continue
		}
		if _, isKnown := known[id]; isKnown {
			continue
		}
		if entry.Job.PublishedAtDatetime != nil && entry.Job.PublishedAtDatetime.UTC().Before(cutoff) {
			continue
		}
		result = append(result, entry.Job)
	}
	return result
}

func (s *TrabajandoScraper) updateDeferred(
	contextKey trabajandoContext, order []string, items map[string]job.Job,
) {
	now := s.cacheClock()
	s.mu.Lock()
	defer s.mu.Unlock()

	if len(order) == 0 {
		delete(s.deferred, contextKey)
	} else {
		limit := len(order)
		if limit > trabajandoDeferredLimit {
			limit = trabajandoDeferredLimit
		}
		state := &trabajandoDeferredState{
			Order: make([]string, 0, limit),
			Items: make(map[string]trabajandoDeferredEntry, limit),
		}
		expiresAt := now.Add(trabajandoDeferredTTL)
		for _, id := range order[:limit] {
			state.Order = append(state.Order, id)
			state.Items[id] = trabajandoDeferredEntry{
				ExpiresAt: expiresAt,
				Job:       items[id],
			}
		}
		s.deferred[contextKey] = state
	}
	s.pruneDeferredLocked(now)
}

func (s *TrabajandoScraper) pruneDeferredLocked(now time.Time) {
	for ctxKey, state := range s.deferred {
		aliveOrder := make([]string, 0, len(state.Order))
		for _, id := range state.Order {
			if entry, ok := state.Items[id]; ok && entry.ExpiresAt.After(now) {
				aliveOrder = append(aliveOrder, id)
			} else {
				delete(state.Items, id)
			}
		}
		if len(aliveOrder) == 0 {
			delete(s.deferred, ctxKey)
		} else {
			state.Order = aliveOrder
		}
	}
	for len(s.deferred) > trabajandoDeferredMaxCtx {
		var oldestKey trabajandoContext
		var oldestTime time.Time
		first := true
		for ctxKey, state := range s.deferred {
			for _, entry := range state.Items {
				if first || entry.ExpiresAt.Before(oldestTime) {
					first = false
					oldestKey = ctxKey
					oldestTime = entry.ExpiresAt
				}
			}
		}
		delete(s.deferred, oldestKey)
	}
}

func (s *TrabajandoScraper) pruneSearchCache(now time.Time) {
	for key, cached := range s.searchCache {
		if !cached.ExpiresAt.After(now) {
			delete(s.searchCache, key)
		}
	}
}

func (s *TrabajandoScraper) pickUserAgent() string {
	value := s.random()
	if math.IsNaN(value) || value < 0 {
		value = 0
	}
	index := int(value * float64(len(trabajandoUserAgents)))
	if index >= len(trabajandoUserAgents) {
		index = len(trabajandoUserAgents) - 1
	}
	return trabajandoUserAgents[index]
}

func (s *TrabajandoScraper) delay(minDelay, maxDelay time.Duration) time.Duration {
	value := s.random()
	if math.IsNaN(value) {
		value = 0.5
	}
	if value < 0 {
		value = 0
	}
	if value > 1 {
		value = 1
	}
	return minDelay + time.Duration(value*float64(maxDelay-minDelay))
}
