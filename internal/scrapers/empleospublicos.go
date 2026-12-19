package scrapers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"math"
	"math/rand"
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
	"github.com/PuerkitoBio/goquery"
)

const (
	// EmpleosPublicosSlug is the stable identifier of the portal.
	EmpleosPublicosSlug = "empleospublicos"
	// EmpleosPublicosSource is the human-readable name shown in notifications.
	EmpleosPublicosSource = "Empleos Públicos"

	epBaseHost       = "www.empleospublicos.cl"
	epBaseURL        = "https://" + epBaseHost
	epSearchURL      = epBaseURL + "/apiConvocatorias.ashx"
	epDefaultLogoURL = "https://www.serviciocivil.cl/wp-content/uploads/2022/08/logo-rrss-1.png"

	// EmpleosPublicosProxyMode and EmpleosPublicosProxyHost describe the Worker fallback.
	EmpleosPublicosProxyMode = "fallback"
	EmpleosPublicosProxyHost = epBaseHost

	epPageSize         = 20
	epMaxPages         = 3
	epMaxDetails       = 25
	epDetailTTL        = 6 * time.Hour
	epDetailLimit      = 500
	epSearchTTL        = 4 * time.Minute
	epSearchCacheLimit = 32
	epDetailMinDelay   = 400 * time.Millisecond
	epDetailMaxDelay   = 800 * time.Millisecond
	epSearchMinDelay   = 500 * time.Millisecond
	epSearchMaxDelay   = time.Second

	epDatePrecisionNote = "Empleos Públicos solo indica fecha de inicio (sin hora): `max_age` filtra por fecha calendario en hora de Chile."
)

var (
	epUserAgents = []string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36",
	}
	epMonths = [...]string{
		"ene", "feb", "mar", "abr", "may", "jun",
		"jul", "ago", "sep", "oct", "nov", "dic",
	}
	epFallbackLocation = time.FixedZone("America/Santiago", -4*60*60)
)

type epCatalogView struct {
	Regions      []data.EmpleosPublicosRegion
	RegionLookup map[string]data.EmpleosPublicosRegion
}

var (
	epCatalogOnce sync.Once
	epCatalog     *epCatalogView
)

func loadEPCatalog() (*epCatalogView, error) {
	var err error
	epCatalogOnce.Do(func() {
		catalog, loadErr := data.Load(context.Background())
		if loadErr != nil {
			err = fmt.Errorf("load Empleos Públicos catalog: %w", loadErr)
			return
		}
		epCatalog = buildEPCatalogView(catalog.EmpleosPublicos())
	})
	if err != nil || epCatalog == nil {
		return nil, err
	}
	return epCatalog, nil
}

func buildEPCatalogView(catalog data.EmpleosPublicosCatalog) *epCatalogView {
	view := &epCatalogView{
		Regions:      append([]data.EmpleosPublicosRegion(nil), catalog.Regions...),
		RegionLookup: make(map[string]data.EmpleosPublicosRegion, len(catalog.Regions)*4),
	}
	for _, region := range catalog.Regions {
		names := append([]string{region.Value, region.Label}, region.Aliases...)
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

func emptyEPCatalogView() *epCatalogView {
	return &epCatalogView{
		RegionLookup: make(map[string]data.EmpleosPublicosRegion),
	}
}

// EmpleosPublicosOptions holds the deterministic dependencies of the scraper.
type EmpleosPublicosOptions struct {
	Fetcher    httpclient.Fetcher
	Clock      func() time.Time
	CacheClock func() time.Time
	Sleep      func(context.Context, time.Duration) error
	Random     func() float64
	// Location interprets calendar publication dates. Defaults to America/Santiago.
	Location *time.Location
}

type epRecord struct {
	Job           job.Job
	PublishedDate string
	CanFetchBody  bool
}

type epCandidateSet struct {
	Records map[string]epRecord
	Order   []string
}

func newEPCandidateSet() epCandidateSet {
	return epCandidateSet{Records: make(map[string]epRecord)}
}

func (c epCandidateSet) clone() epCandidateSet {
	clone := newEPCandidateSet()
	for id, record := range c.Records {
		clone.Records[id] = record
	}
	clone.Order = append(clone.Order, c.Order...)
	return clone
}

// add stores a record under its ID. When two distinct notices arrive with the
// same URL-derived ID, the newcomer gets a deterministic suffix instead of
// being dropped.
func (c *epCandidateSet) add(record epRecord) string {
	base := record.Job.ID
	for salt := 0; ; salt++ {
		id := base
		if salt > 0 {
			id = epDisambiguatedID(base, record, salt)
		}
		existing, exists := c.Records[id]
		if !exists {
			record.Job.ID = id
			c.Records[id] = record
			c.Order = append(c.Order, id)
			return id
		}
		if epSameNotice(existing, record) {
			return id
		}
	}
}

func epSameNotice(left, right epRecord) bool {
	return strings.EqualFold(left.Job.URL, right.Job.URL) &&
		strings.EqualFold(left.Job.Title, right.Job.Title) &&
		strings.EqualFold(left.Job.Company, right.Job.Company) &&
		left.PublishedDate == right.PublishedDate
}

func epDisambiguatedID(base string, record epRecord, salt int) string {
	raw := base + "|" + strconv.Itoa(salt) + "|" +
		strings.ToLower(record.Job.URL) + "|" +
		strings.ToLower(record.Job.Title) + "|" +
		strings.ToLower(record.Job.Company) + "|" +
		record.PublishedDate
	sum := sha256.Sum256([]byte(raw))
	return base + "-" + hex.EncodeToString(sum[:4])
}

type epContext struct {
	TermsKey    string
	RegionValue string
	CutoffDate  string
}

type epCachedSearch struct {
	ExpiresAt    time.Time
	Candidates   epCandidateSet
	PagesFetched int
	FoundCount   int
}

type epSearchCall struct {
	done       chan struct{}
	candidates epCandidateSet
	pages      int
	found      int
	complete   bool
	err        error
}

type epDetailEntry struct {
	ExpiresAt   time.Time
	Description string
}

type epResolved struct {
	RegionValue string
	Label       string
	Matched     bool
}

// EmpleosPublicosScraper queries the public Empleos Públicos (Servicio Civil, Chile)
// JSON API and enriches recent portal notices with their objective/profile text.
type EmpleosPublicosScraper struct {
	BaseScraper

	fetcher    httpclient.Fetcher
	clock      func() time.Time
	cacheClock func() time.Time
	sleep      func(context.Context, time.Duration) error
	random     func() float64
	location   *time.Location
	catalog    *epCatalogView

	mu                 sync.Mutex
	searchCache        map[epContext]epCachedSearch
	searchKeys         []epContext
	searchCalls        map[epContext]*epSearchCall
	detailCache        map[string]epDetailEntry
	detailOrder        []string
	cycleDetails       int
	onSingleflightWait func()
}

// NewEmpleosPublicosScraper builds a scraper. Missing dependencies receive the
// production defaults; tests inject a fake fetcher, clocks and sleeper.
func NewEmpleosPublicosScraper(options EmpleosPublicosOptions) *EmpleosPublicosScraper {
	fetcher := options.Fetcher
	if fetcher == nil {
		fetcher = httpclient.NewClient(httpclient.Options{
			Source:     EmpleosPublicosSource,
			ProxyMode:  EmpleosPublicosProxyMode,
			ProxyHosts: []string{EmpleosPublicosProxyHost},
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
			loaded = epFallbackLocation
		}
		location = loaded
	}
	catalog, err := loadEPCatalog()
	if err != nil {
		slog.Warn("Empleos Públicos built-in location catalog is unavailable", "error", err)
		catalog = emptyEPCatalogView()
	}
	return &EmpleosPublicosScraper{
		BaseScraper: NewBaseScraper(EmpleosPublicosSlug, EmpleosPublicosSource, []string{"CL"}),
		fetcher:     fetcher,
		clock:       clock,
		cacheClock:  cacheClock,
		sleep:       sleeper,
		random:      random,
		location:    location,
		catalog:     catalog,
		searchCache: make(map[epContext]epCachedSearch),
		searchCalls: make(map[epContext]*epSearchCall),
		detailCache: make(map[string]epDetailEntry),
	}
}

// Plan maps a neutral location intent to Empleos Públicos' Chile region filter.
func (s *EmpleosPublicosScraper) Plan(intent *locations.LocationIntent) PortalPlan {
	if !s.Covers(intent) {
		return PortalPlan{Reason: s.PauseReason(intent)}
	}
	if intent == nil {
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Chile",
			Note:           epWithDateNote("solo puede buscar convocatorias en Chile y no tiene filtro de modalidad."),
		}
	}
	switch intent.Kind {
	case "worldwide":
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Chile",
			Note:           epWithDateNote("solo puede buscar convocatorias en Chile y no tiene filtro de modalidad."),
		}
	case "remote":
		if intent.Country() == nil {
			return PortalPlan{
				Supported:      true,
				SearchLocation: "Chile",
				Note:           epWithDateNote("solo puede buscar convocatorias en Chile y no tiene filtro de modalidad."),
			}
		}
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Chile",
			Note:           epWithDateNote("Empleos Públicos no tiene filtro remoto; se buscan todas las convocatorias de Chile."),
		}
	case "country":
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Chile",
			Note:           epDatePrecisionNote,
		}
	}
	if region, ok := s.findRegion(intent.City); ok {
		note := ""
		if locations.Normalize(intent.City) != locations.Normalize(region.Label) {
			note = fmt.Sprintf("Empleos Públicos filtra por región: se buscará en %s.", region.Label)
		}
		return PortalPlan{
			Supported:      true,
			SearchLocation: region.Label + ", Chile",
			Note:           epWithDateNote(note),
		}
	}
	return PortalPlan{
		Supported:      true,
		SearchLocation: "Chile",
		Note: epWithDateNote(fmt.Sprintf(
			"no reconoció «%s» entre las regiones de Chile; se buscará en todo el país.",
			intent.City,
		)),
	}
}

func epWithDateNote(note string) string {
	trimmed := strings.TrimSpace(note)
	if trimmed == "" {
		return epDatePrecisionNote
	}
	return trimmed + " " + epDatePrecisionNote
}

func (s *EmpleosPublicosScraper) findRegion(value string) (data.EmpleosPublicosRegion, bool) {
	if s.catalog == nil {
		return data.EmpleosPublicosRegion{}, false
	}
	region, ok := s.catalog.RegionLookup[locations.Normalize(value)]
	return region, ok
}

func (s *EmpleosPublicosScraper) resolveSearchLocation(location string) epResolved {
	normalized := locations.Normalize(location)
	if normalized == "" || normalized == "chile" || normalized == "worldwide" ||
		normalized == "todo el mundo" || normalized == "todo chile" ||
		normalized == "remoto" || normalized == "remote" || normalized == "remoto, chile" {
		return epResolved{Label: "Chile", Matched: true}
	}
	trimmed := strings.TrimSpace(strings.TrimSuffix(normalized, ", chile"))
	if trimmed == "" || trimmed == "chile" || trimmed == "remoto" || trimmed == "remote" {
		return epResolved{Label: "Chile", Matched: true}
	}
	if region, ok := s.findRegion(trimmed); ok {
		return epResolved{RegionValue: region.Value, Label: region.Label, Matched: true}
	}
	return epResolved{Label: "Chile"}
}

// FetchJobs queries open Empleos Públicos notices for keywords and region,
// filters by calendar publication date, and enriches recent notices with detail text.
func (s *EmpleosPublicosScraper) FetchJobs(
	ctx context.Context,
	keywords []string,
	location string,
	maxAgeHours float64,
	knownJobIDs map[string]struct{},
) ([]job.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("empleospublicos fetch jobs: %w", err)
	}
	if math.IsNaN(maxAgeHours) || math.IsInf(maxAgeHours, 0) || maxAgeHours <= 0 {
		return nil, fmt.Errorf("empleospublicos fetch jobs: invalid max age %.2f", maxAgeHours)
	}
	terms := cleanBoardTerms(keywords)
	if len(terms) == 0 {
		return []job.Job{}, nil
	}

	resolved := s.resolveSearchLocation(location)
	if !resolved.Matched {
		slog.Warn(
			"Empleos Públicos location is not in the location catalog; searching all of Chile",
			"location", location,
		)
	}

	cutoffLocal := s.now().In(s.location).Add(-time.Duration(maxAgeHours * float64(time.Hour)))
	cutoffDate := cutoffLocal.Format("2006-01-02")

	headers := map[string]string{
		"User-Agent":      epUserAgent(s.random()),
		"Accept":          "application/json, text/html;q=0.9",
		"Accept-Language": "es-CL,es;q=0.9,en;q=0.8",
		"Referer":         epBaseURL + "/",
	}

	transport := "direct"
	if describer, ok := s.fetcher.(interface{ DescribeTransport() string }); ok {
		transport = describer.DescribeTransport()
	}
	slog.Info(fmt.Sprintf(
		"Empleos Públicos transport: %s (region=%s cutoff=%s)",
		transport, dashOrValue(resolved.RegionValue), cutoffDate,
	))

	key := epContext{
		TermsKey:    boardTermsKey(terms),
		RegionValue: resolved.RegionValue,
		CutoffDate:  cutoffDate,
	}
	candidates, pagesFetched, foundCount, err := s.cachedCandidates(
		ctx, terms, resolved.RegionValue, cutoffDate, key, headers,
	)
	if err != nil {
		return nil, err
	}

	known := knownJobIDs
	if known == nil {
		known = map[string]struct{}{}
	}
	results := make([]job.Job, 0, len(candidates.Order))
	knownCount, tooOldCount, cachedDetails, fetchedDetails := 0, 0, 0, 0

	for _, id := range candidates.Order {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("empleospublicos detail pass: %w", err)
		}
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

		enriched := record.Job
		if record.CanFetchBody {
			if desc, ok := s.cachedDetail(id); ok {
				cachedDetails++
				if desc != "" {
					enriched.Description = epCombineDescription(desc, enriched.Description)
				}
			} else if !s.fetcher.CircuitOpen() && s.reserveDetailSlot() {
				detailResp, detailErr := s.fetcher.Fetch(ctx, httpclient.Request{
					URL:     enriched.URL,
					Headers: headers,
					Retries: epRetryCount(1),
					Label:   "job " + id,
				})
				if detailErr != nil && ctx.Err() != nil {
					return nil, fmt.Errorf("empleospublicos detail fetch: %w", ctx.Err())
				}
				fetchedDetails++
				if detailErr == nil && detailResp != nil && detailResp.IsSuccess() {
					desc := epParseDetailDescription(detailResp.Text())
					s.storeDetail(id, desc)
					if desc != "" {
						enriched.Description = epCombineDescription(desc, enriched.Description)
					}
				}
				if err := s.sleep(ctx, s.detailDelay()); err != nil {
					return nil, fmt.Errorf("empleospublicos detail delay: %w", err)
				}
			}
		}
		results = append(results, enriched)
	}

	slog.Info(fmt.Sprintf(
		"Empleos Públicos cycle: keywords=%d pages=%d found=%d unique=%d known=%d too_old=%d cached=%d fetched=%d returned=%d",
		len(terms), pagesFetched, foundCount, len(candidates.Records),
		knownCount, tooOldCount, cachedDetails, fetchedDetails, len(results),
	))
	return results, nil
}

// BeginCycle resets per-cycle transport state and the shared detail budget.
func (s *EmpleosPublicosScraper) BeginCycle() {
	s.mu.Lock()
	s.cycleDetails = 0
	s.mu.Unlock()
	if s.fetcher != nil {
		s.fetcher.BeginCycle()
	}
}

func (s *EmpleosPublicosScraper) reserveDetailSlot() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cycleDetails >= epMaxDetails {
		return false
	}
	s.cycleDetails++
	return true
}

func (s *EmpleosPublicosScraper) now() time.Time { return s.clock().UTC() }

func epRetryCount(retries int) *int { return &retries }

func epUserAgent(value float64) string {
	index := int(math.Floor(value * float64(len(epUserAgents))))
	if index < 0 {
		index = 0
	}
	if index >= len(epUserAgents) {
		index = len(epUserAgents) - 1
	}
	return epUserAgents[index]
}

func (s *EmpleosPublicosScraper) searchDelay() time.Duration {
	return epDelay(epSearchMinDelay, epSearchMaxDelay, s.random())
}

func (s *EmpleosPublicosScraper) detailDelay() time.Duration {
	return epDelay(epDetailMinDelay, epDetailMaxDelay, s.random())
}

func epDelay(minimum, maximum time.Duration, value float64) time.Duration {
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

func (s *EmpleosPublicosScraper) cachedCandidates(
	ctx context.Context,
	terms []string,
	regionValue string,
	cutoffDate string,
	key epContext,
	headers map[string]string,
) (epCandidateSet, int, int, error) {
	var call *epSearchCall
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
				return epCandidateSet{}, 0, 0, fmt.Errorf("wait for Empleos Públicos search: %w", ctx.Err())
			case <-existing.done:
				if existing.err != nil &&
					(errors.Is(existing.err, context.Canceled) || errors.Is(existing.err, context.DeadlineExceeded)) &&
					ctx.Err() == nil {
					continue
				}
				return existing.candidates.clone(), existing.pages, existing.found, existing.err
			}
		}
		call = &epSearchCall{done: make(chan struct{})}
		s.searchCalls[key] = call
		s.mu.Unlock()
		break
	}

	candidates, pages, found, complete, err := s.searchCandidates(
		ctx, terms, regionValue, cutoffDate, headers,
	)
	if err == nil && complete {
		expiresAt := s.cacheClock().Add(epSearchTTL)
		s.mu.Lock()
		if _, exists := s.searchCache[key]; !exists {
			s.searchKeys = append(s.searchKeys, key)
		}
		s.searchCache[key] = epCachedSearch{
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

func (s *EmpleosPublicosScraper) pruneSearchCache(now time.Time) {
	for _, key := range s.searchKeys {
		if cached, ok := s.searchCache[key]; ok && !cached.ExpiresAt.After(now) {
			delete(s.searchCache, key)
		}
	}
	remaining := make([]epContext, 0, len(s.searchKeys))
	for _, key := range s.searchKeys {
		if _, ok := s.searchCache[key]; ok {
			remaining = append(remaining, key)
		}
	}
	s.searchKeys = remaining
	for len(s.searchKeys) > epSearchCacheLimit {
		oldest := s.searchKeys[0]
		delete(s.searchCache, oldest)
		s.searchKeys = s.searchKeys[1:]
	}
}

func (s *EmpleosPublicosScraper) cachedDetail(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, exists := s.detailCache[id]
	if !exists {
		return "", false
	}
	if !entry.ExpiresAt.After(s.cacheClock()) {
		delete(s.detailCache, id)
		s.removeDetailOrder(id)
		return "", false
	}
	return entry.Description, true
}

func (s *EmpleosPublicosScraper) removeDetailOrder(id string) {
	remaining := s.detailOrder[:0]
	for _, value := range s.detailOrder {
		if value != id {
			remaining = append(remaining, value)
		}
	}
	s.detailOrder = remaining
}

func (s *EmpleosPublicosScraper) storeDetail(id, description string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cacheClock()
	if _, exists := s.detailCache[id]; exists {
		s.removeDetailOrder(id)
	}
	s.detailOrder = append(s.detailOrder, id)
	s.detailCache[id] = epDetailEntry{
		ExpiresAt:   now.Add(epDetailTTL),
		Description: description,
	}
	if len(s.detailCache) > epDetailLimit {
		for _, key := range s.detailOrder {
			if !s.detailCache[key].ExpiresAt.After(now) {
				delete(s.detailCache, key)
			}
		}
		remaining := s.detailOrder[:0]
		for _, key := range s.detailOrder {
			if _, exists := s.detailCache[key]; exists {
				remaining = append(remaining, key)
			}
		}
		s.detailOrder = remaining
		for len(s.detailCache) > epDetailLimit && len(s.detailOrder) > 0 {
			oldest := s.detailOrder[0]
			delete(s.detailCache, oldest)
			s.detailOrder = s.detailOrder[1:]
		}
	}
}

func (s *EmpleosPublicosScraper) searchCandidates(
	ctx context.Context,
	terms []string,
	regionValue string,
	cutoffDate string,
	headers map[string]string,
) (epCandidateSet, int, int, bool, error) {
	candidates := newEPCandidateSet()
	pagesFetched, foundCount := 0, 0
	complete := true
	var firstErr error

	for _, keyword := range terms {
		seenForKeyword := make(map[string]struct{})
		for page := 1; page <= epMaxPages; page++ {
			if err := ctx.Err(); err != nil {
				return epCandidateSet{}, 0, 0, false, fmt.Errorf("empleospublicos search: %w", err)
			}
			if s.fetcher.CircuitOpen() {
				slog.Warn(
					"Empleos Públicos search circuit open; keeping jobs from previous keywords",
					"retained", len(candidates.Records),
				)
				complete = false
				if pagesFetched == 0 && firstErr != nil {
					return epCandidateSet{}, 0, 0, false, firstErr
				}
				return candidates, pagesFetched, foundCount, complete, nil
			}

			params := map[string]string{
				"page":     strconv.Itoa(page),
				"pageSize": strconv.Itoa(epPageSize),
				"status":   "Abierta",
				"sort":     "recent",
				"q":        keyword,
			}
			if regionValue != "" {
				params["region"] = regionValue
			}
			response, err := s.fetcher.Fetch(ctx, httpclient.Request{
				URL:     epSearchURL,
				Params:  params,
				Headers: headers,
				Retries: epRetryCount(2),
				Label:   fmt.Sprintf("search '%s' page %d", keyword, page),
			})
			if err != nil && ctx.Err() != nil {
				return epCandidateSet{}, 0, 0, false, fmt.Errorf("empleospublicos search: %w", ctx.Err())
			}
			if err != nil || response == nil {
				if firstErr == nil {
					if err != nil {
						firstErr = fmt.Errorf("empleospublicos search '%s' page %d: %w", keyword, page, err)
					} else {
						firstErr = fmt.Errorf("empleospublicos search '%s' page %d: empty response", keyword, page)
					}
				}
				slog.Warn(
					"Empleos Públicos search stopped for keyword at page",
					"keyword", keyword, "page", page, "error", err,
				)
				complete = false
				break
			}
			if !response.IsSuccess() {
				if firstErr == nil {
					firstErr = fmt.Errorf("empleospublicos search '%s' page %d: HTTP %d", keyword, page, response.StatusCode)
				}
				slog.Warn(
					"Empleos Públicos search returned a non-success status",
					"keyword", keyword, "page", page, "status", response.StatusCode,
				)
				complete = false
				break
			}

			parsed, err := epParseSearchPage(response.Body)
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("empleospublicos search '%s' page %d: %w", keyword, page, err)
				}
				slog.Warn(
					"Empleos Públicos search returned invalid JSON",
					"keyword", keyword, "page", page, "error", err,
				)
				complete = false
				break
			}
			pagesFetched++
			foundCount += len(parsed.Data)
			if len(parsed.Data) == 0 {
				break
			}

			newForKeyword := 0
			recentOnPage := 0
			for _, item := range parsed.Data {
				record, ok := epRecordFromItem(item)
				if !ok {
					continue
				}
				if record.PublishedDate == "" || record.PublishedDate >= cutoffDate {
					recentOnPage++
				}
				id := candidates.add(record)
				if _, seen := seenForKeyword[id]; !seen {
					seenForKeyword[id] = struct{}{}
					newForKeyword++
				}
			}

			if len(parsed.Data) < epPageSize || newForKeyword == 0 || recentOnPage == 0 {
				break
			}
			if parsed.Total > 0 && page*epPageSize >= parsed.Total {
				break
			}
			if page < epMaxPages {
				if err := s.sleep(ctx, s.searchDelay()); err != nil {
					return epCandidateSet{}, 0, 0, false, fmt.Errorf("empleospublicos search delay: %w", err)
				}
			}
		}
	}
	if pagesFetched == 0 && firstErr != nil {
		return epCandidateSet{}, 0, 0, false, firstErr
	}
	return candidates, pagesFetched, foundCount, complete, nil
}

type epSearchPage struct {
	Total int              `json:"total"`
	Data  []map[string]any `json:"data"`
}

func epParseSearchPage(body []byte) (epSearchPage, error) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(string(body)), "\xef\xbb\xbf")
	var page epSearchPage
	if err := json.Unmarshal([]byte(cleaned), &page); err != nil {
		return epSearchPage{}, fmt.Errorf("decode Empleos Públicos JSON: %w", err)
	}
	if page.Data == nil {
		return epSearchPage{}, fmt.Errorf("decode Empleos Públicos JSON: missing data field")
	}
	return page, nil
}

func epReadField(item map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := item[key]; ok && value != nil {
			if text, ok := value.(string); ok {
				if trimmed := strings.TrimSpace(html.UnescapeString(text)); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func epRecordFromItem(item map[string]any) (epRecord, bool) {
	if item == nil {
		return epRecord{}, false
	}
	title := strings.Join(strings.Fields(epReadField(item, "Cargo")), " ")
	if title == "" {
		return epRecord{}, false
	}
	rawURL := epReadField(item, "url", "URL", "Url")
	concurso := epReadField(item, "concurso")
	if rawURL == "" && concurso != "" {
		rawURL = "https://adp.serviciocivil.cl/concursos-spl/opencms/convocatoria/" + url.PathEscape(concurso)
	}
	parsedURL, err := url.Parse(rawURL)
	if err != nil || !isHTTPScheme(parsedURL.Scheme) || parsedURL.Hostname() == "" {
		return epRecord{}, false
	}
	jobURL := parsedURL.String()

	institution := epTidyInstitution(epReadField(item, "Institución / Entidad", "Institucion / Entidad", "Institucion", "Entidad"))
	ministry := epReadField(item, "Ministerio")
	if strings.EqualFold(ministry, "Sin ministerio informado") {
		ministry = ""
	}
	company := institution
	if company == "" {
		company = ministry
	}
	if company == "" {
		company = "Servicio Público"
	}

	city := epReadField(item, "Ciudad")
	region := epReadField(item, "Región", "Region")
	location := epFormatLocation(city, region)

	publishedDate, publishedDisplay := epParseDate(epReadField(item, "Fecha Inicio"))
	id := epExtractID(parsedURL, concurso, title, company, publishedDate)
	if id == "" {
		return epRecord{}, false
	}

	summary := epBuildSummary(
		ministry,
		epReadField(item, "Área de Trabajo", "Area de Trabajo"),
		epReadField(item, "Tipo de Vacante"),
		epReadField(item, "Cargo Profesional"),
		epReadField(item, "Renta Bruta"),
		epReadField(item, "Fecha Cierre Convocatoria"),
	)

	canFetch := strings.EqualFold(parsedURL.Hostname(), epBaseHost) &&
		strings.Contains(strings.ToLower(parsedURL.Path), "convpostularavisotrabajo.aspx")

	displayTitle, description := epNormalizeOverlongTitle(title, summary)

	return epRecord{
		Job: job.Job{
			ID:             id,
			Title:          displayTitle,
			Company:        company,
			Location:       location,
			URL:            jobURL,
			Source:         EmpleosPublicosSource,
			PublishedAt:    publishedDisplay,
			CompanyLogoURL: epDefaultLogoURL,
			Description:    description,
		},
		PublishedDate: publishedDate,
		CanFetchBody:  canFetch,
	}, true
}

func epNormalizeOverlongTitle(title, summary string) (string, string) {
	runes := []rune(title)
	if len(runes) <= 220 {
		return title, summary
	}
	cut := 180
	for cut > 120 && runes[cut] != ' ' {
		cut--
	}
	if cut <= 120 {
		cut = 180
	}
	trimmed := strings.TrimRight(string(runes[:cut]), " ,;:-.") + "…"
	description := title
	if summary != "" {
		description = title + " — " + summary
	}
	return trimmed, description
}

func epExtractID(parsed *url.URL, concurso, title, company, publishedDate string) string {
	if strings.EqualFold(parsed.Hostname(), epBaseHost) {
		if id := strings.TrimSpace(parsed.Query().Get("i")); id != "" {
			return id
		}
	}
	if concurso != "" {
		return "adp-" + concurso
	}
	trimmedPath := strings.TrimRight(parsed.Path, "/")
	var raw string
	if epURLIdentifiesNotice(parsed) {
		// Keep ID stable across minor title edits when the URL identifies a specific vacancy.
		raw = strings.ToLower(parsed.Host) + trimmedPath + "?" + parsed.RawQuery
	} else {
		// A shared listing path (for example /concursos) does not identify
		// distinct notices by itself, so mix in notice-specific fields.
		raw = strings.ToLower(parsed.Host) + trimmedPath + "/" +
			"|" + strings.ToLower(title) + "|" + strings.ToLower(company) + "|" + publishedDate
	}
	sum := sha256.Sum256([]byte(raw))
	return "ext-" + hex.EncodeToString(sum[:8])
}

// epURLIdentifiesNotice reports whether the URL carries an identifier for a
// single notice instead of pointing at a shared listing.
func epURLIdentifiesNotice(parsed *url.URL) bool {
	if strings.TrimSpace(parsed.Query().Get("i")) != "" {
		return true
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		for index := 0; index < len(segment); index++ {
			if segment[index] >= '0' && segment[index] <= '9' {
				return true
			}
		}
	}
	return false
}

func epTidyInstitution(raw string) string {
	parts := strings.Split(raw, "/")
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		if text := strings.Join(strings.Fields(part), " "); text != "" {
			cleaned = append(cleaned, text)
		}
	}
	return strings.Join(cleaned, " / ")
}

func epFormatLocation(city, region string) string {
	city = strings.Join(strings.Fields(city), " ")
	region = strings.Join(strings.Fields(region), " ")
	switch {
	case city != "" && region != "":
		if strings.EqualFold(city, region) {
			return city
		}
		return city + ", " + region
	case city != "":
		return city
	case region != "":
		return region
	default:
		return "Chile"
	}
}

func epParseDate(raw string) (canonical, display string) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", ""
	}
	if space := strings.IndexByte(text, ' '); space > 0 {
		text = text[:space]
	}
	for _, layout := range []string{"02/01/2006", "2/1/2006", "2006-01-02"} {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed.Format("2006-01-02"),
				fmt.Sprintf("%d %s %d", parsed.Day(), epMonths[int(parsed.Month())-1], parsed.Year())
		}
	}
	return "", ""
}

func epFormatRent(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	if comma := strings.IndexByte(text, ','); comma >= 0 {
		text = text[:comma]
	}
	text = strings.ReplaceAll(text, ".", "")
	amount, err := strconv.ParseInt(text, 10, 64)
	if err != nil || amount <= 0 {
		return ""
	}
	digits := strconv.FormatInt(amount, 10)
	var b strings.Builder
	b.WriteByte('$')
	for i, ch := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(ch)
	}
	return b.String()
}

func epBuildSummary(ministry, area, vacancyType, professional, rentRaw, closeRaw string) string {
	parts := make([]string, 0, 5)
	if ministry != "" {
		parts = append(parts, ministry)
	}
	if area != "" {
		parts = append(parts, area)
	}
	if vacancyType != "" {
		parts = append(parts, vacancyType)
	}
	if professional != "" {
		parts = append(parts, professional)
	}
	if rent := epFormatRent(rentRaw); rent != "" {
		parts = append(parts, "Renta bruta: "+rent)
	}
	if _, closeDisplay := epParseDate(closeRaw); closeDisplay != "" {
		parts = append(parts, "Cierre: "+closeDisplay)
	}
	return strings.Join(parts, " · ")
}

func epCombineDescription(detail, summary string) string {
	detail = strings.TrimSpace(detail)
	summary = strings.TrimSpace(summary)
	switch {
	case detail != "" && summary != "":
		return detail + "\n" + summary
	case detail != "":
		return detail
	default:
		return summary
	}
}

func epParseDetailDescription(raw string) string {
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
	).Replace(raw)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(spaced))
	if err != nil {
		return ""
	}
	sections := make([]string, 0, 3)
	doc.Find(".detail-template__subsection").Each(func(_ int, sel *goquery.Selection) {
		heading := strings.ToLower(strings.Join(strings.Fields(sel.Find("h3").First().Text()), " "))
		if !strings.Contains(heading, "objetivo") && !strings.Contains(heading, "funci") {
			return
		}
		clone := sel.Clone()
		clone.Find("h3, script, style").Remove()
		rawText := strings.ReplaceAll(strings.ReplaceAll(clone.Text(), "\r\n", "\n"), "\r", "\n")
		lines := make([]string, 0)
		for _, line := range strings.Split(rawText, "\n") {
			if normalized := strings.Join(strings.Fields(line), " "); normalized != "" {
				lines = append(lines, normalized)
			}
		}
		if len(lines) > 0 {
			sections = append(sections, strings.Join(lines, "\n"))
		}
	})
	return strings.Join(sections, "\n")
}

var _ Scraper = (*EmpleosPublicosScraper)(nil)
