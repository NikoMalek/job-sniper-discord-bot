package scrapers

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"math"
	"math/rand"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/data"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/httpclient"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/locations"
	"github.com/PuerkitoBio/goquery"
)

const (
	// FreehireSlug is the stable identifier of the portal.
	FreehireSlug = "freehire"
	// FreehireSource is the human-readable name shown in notifications.
	FreehireSource = "Freehire"

	freehireBaseHost  = "freehire.me"
	freehireBaseURL   = "https://" + freehireBaseHost
	freehireSearchURL = freehireBaseURL + "/api/v1/jobs/search"
	freehireLogoBase  = "https://logo." + freehireBaseHost + "/"

	// FreehireProxyMode and FreehireProxyHost describe the Worker fallback.
	FreehireProxyMode = "fallback"
	FreehireProxyHost = freehireBaseHost

	freehirePageSize     = 50
	freehireMaxPages     = 3
	freehireCacheTTL     = 240 * time.Second
	freehireCacheLimit   = 32
	freehireSearchMinGap = 400 * time.Millisecond
	freehireSearchMaxGap = 900 * time.Millisecond
	freehireUserAgent    = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36"
)

// FreehireOptions holds the deterministic dependencies of the scraper.
type FreehireOptions struct {
	Fetcher    httpclient.Fetcher
	Clock      func() time.Time
	CacheClock func() time.Time
	Sleep      func(context.Context, time.Duration) error
	Random     func() float64
}

type freehireCacheKey struct {
	termsKey  string
	countries string
	workMode  string
	ageBucket int
}

type freehireJob struct {
	Job         job.Job
	Countries   []string
	Cities      []string
	RawLocation string
	Remote      bool
}

type freehireResult struct {
	Records      map[string]freehireJob
	Order        []string
	PagesFetched int
	FoundCount   int
	Complete     bool
}

func (r freehireResult) clone() freehireResult {
	records := make(map[string]freehireJob, len(r.Records))
	for id, record := range r.Records {
		records[id] = record
	}
	return freehireResult{
		Records:      records,
		Order:        append([]string(nil), r.Order...),
		PagesFetched: r.PagesFetched,
		FoundCount:   r.FoundCount,
		Complete:     r.Complete,
	}
}

type freehireCachedSearch struct {
	ExpiresAt    time.Time
	Records      map[string]freehireJob
	Order        []string
	PagesFetched int
	FoundCount   int
}

func (c freehireCachedSearch) result() freehireResult {
	return freehireResult{
		Records:      c.Records,
		Order:        c.Order,
		PagesFetched: c.PagesFetched,
		FoundCount:   c.FoundCount,
		Complete:     true,
	}
}

type freehireSearchCall struct {
	done   chan struct{}
	result freehireResult
	err    error
}

// FreehireScraper fetches the public Freehire search API (GET /api/v1/jobs/search)
// sorted newest-first by posted_at, filtering country and remote mode on the
// server and city locally. Search results are cached across cycles and guilds.
type FreehireScraper struct {
	BaseScraper

	fetcher    httpclient.Fetcher
	clock      func() time.Time
	cacheClock func() time.Time
	sleep      func(context.Context, time.Duration) error
	random     func() float64

	mu        sync.Mutex
	cache     map[freehireCacheKey]freehireCachedSearch
	cacheKeys []freehireCacheKey
	inFlight  map[freehireCacheKey]*freehireSearchCall
}

// NewFreehireScraper builds a Freehire scraper with production defaults for
// any omitted dependency.
func NewFreehireScraper(options FreehireOptions) *FreehireScraper {
	fetcher := options.Fetcher
	if fetcher == nil {
		fetcher = httpclient.NewClient(httpclient.Options{
			Source:     FreehireSource,
			ProxyMode:  FreehireProxyMode,
			ProxyHosts: []string{FreehireProxyHost},
		})
	}
	clock := options.Clock
	if clock == nil {
		clock = time.Now
	}
	cacheClock := options.CacheClock
	if cacheClock == nil {
		cacheClock = time.Now
	}
	sleeper := options.Sleep
	if sleeper == nil {
		sleeper = sleepContext
	}
	random := options.Random
	if random == nil {
		random = rand.Float64
	}
	return &FreehireScraper{
		BaseScraper: NewBaseScraper(FreehireSlug, FreehireSource, nil),
		fetcher:     fetcher,
		clock:       clock,
		cacheClock:  cacheClock,
		sleep:       sleeper,
		random:      random,
		cache:       make(map[freehireCacheKey]freehireCachedSearch),
		inFlight:    make(map[freehireCacheKey]*freehireSearchCall),
	}
}

func (s *FreehireScraper) now() time.Time { return s.clock().UTC() }

// BeginCycle resets per-cycle HTTP transport state such as the circuit breaker.
func (s *FreehireScraper) BeginCycle() {
	if s.fetcher != nil {
		s.fetcher.BeginCycle()
	}
}

// Plan maps the neutral location intent into Freehire's search plan.
func (s *FreehireScraper) Plan(intent *locations.LocationIntent) PortalPlan {
	if intent == nil || intent.Kind == "worldwide" {
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Worldwide",
			Note:           "sin filtro geográfico ni de modalidad: incluye ofertas remotas y presenciales.",
		}
	}
	if intent.Kind == "remote" {
		country := intent.Country()
		if country == nil {
			return PortalPlan{
				Supported:      true,
				SearchLocation: "Remoto",
				Note:           "solo ofertas remotas de cualquier país (`work_mode=remote`).",
			}
		}
		return PortalPlan{
			Supported:      true,
			SearchLocation: "Remoto, " + country.NameES,
			Note:           "solo ofertas remotas disponibles para " + country.NameES + ".",
		}
	}
	if intent.Kind == "country" {
		if country := intent.Country(); country != nil {
			return PortalPlan{
				Supported:      true,
				SearchLocation: country.NameES,
				Note:           "incluye ofertas presenciales de " + country.NameES + " y remotas disponibles para ese país.",
			}
		}
	}
	country := intent.Country()
	if country == nil {
		searchLocation := intent.City
		if searchLocation == "" {
			searchLocation = "Worldwide"
		}
		return PortalPlan{
			Supported:      true,
			SearchLocation: searchLocation,
			Note:           "la API no filtra por ciudad sin país; se buscan ofertas globales y se filtra localmente.",
		}
	}
	place := intent.City
	if place == "" {
		place = country.NameES
	}
	return PortalPlan{
		Supported:      true,
		SearchLocation: intent.Label(),
		Note: fmt.Sprintf(
			"filtra por %s en la API y por %s localmente (incluye ofertas sin ciudad informada y remotas para %s).",
			country.NameES, place, country.NameES,
		),
	}
}

// FetchJobs queries Freehire for each keyword, filters by freshness, skips
// closed postings and fake-freshness reposts, and applies local city filtering.
func (s *FreehireScraper) FetchJobs(
	ctx context.Context,
	keywords []string,
	location string,
	maxAgeHours float64,
	knownJobIDs map[string]struct{},
) ([]job.Job, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("freehire fetch canceled: %w", err)
	}
	if math.IsNaN(maxAgeHours) || math.IsInf(maxAgeHours, 0) || maxAgeHours <= 0 {
		return nil, fmt.Errorf("invalid maxAgeHours: %v", maxAgeHours)
	}
	terms := freehireSearchTerms(keywords)
	if len(terms) == 0 {
		return []job.Job{}, nil
	}

	intent, err := locations.ParseOrNone(location)
	if err != nil {
		return nil, fmt.Errorf("parse freehire location %q: %w", location, err)
	}
	if intent == nil {
		fallback := locations.LocationIntent{Kind: "worldwide"}
		intent = &fallback
	}

	countriesParam, workModeParam := freehireQueryFilters(intent)
	cutoff := s.now().Add(-time.Duration(maxAgeHours * float64(time.Hour)))
	ageBucket := freehireAgeBucket(maxAgeHours)

	transport := "direct"
	if describer, ok := s.fetcher.(interface{ DescribeTransport() string }); ok {
		transport = describer.DescribeTransport()
	}
	slog.Info(fmt.Sprintf(
		"Freehire transport: %s (countries=%s work_mode=%s)",
		transport,
		freehireLogValue(countriesParam),
		freehireLogValue(workModeParam),
	))

	result, err := s.cachedFetch(ctx, terms, countriesParam, workModeParam, cutoff, ageBucket)
	if err != nil {
		return nil, err
	}

	knownCount := 0
	locationSkipped := 0
	results := make([]job.Job, 0, len(result.Order))
	for _, id := range result.Order {
		record, exists := result.Records[id]
		if !exists {
			continue
		}
		if _, known := knownJobIDs[id]; known {
			knownCount++
			continue
		}
		if !freehireMatchesIntent(record, intent) {
			locationSkipped++
			continue
		}
		formatted := record.Job
		formatted.Location = freehireFormatDisplayLocation(record, intent)
		results = append(results, formatted)
	}

	slog.Info(fmt.Sprintf(
		"Freehire cycle: keywords=%d pages=%d found=%d unique=%d known=%d location_skipped=%d returned=%d",
		len(terms), result.PagesFetched, result.FoundCount, len(result.Records),
		knownCount, locationSkipped, len(results),
	))
	return results, nil
}

func freehireLogValue(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

func freehireSearchTerms(keywords []string) []string {
	terms := make([]string, 0, len(keywords))
	seen := make(map[string]struct{}, len(keywords))
	for _, raw := range keywords {
		term := strings.Join(strings.Fields(raw), " ")
		if term == "" {
			continue
		}
		key := strings.ToLower(term)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		terms = append(terms, term)
	}
	return terms
}

func freehireTermsKey(terms []string) string {
	keys := make([]string, 0, len(terms))
	for _, term := range terms {
		keys = append(keys, strings.ToLower(term))
	}
	sort.Strings(keys)
	return strings.Join(keys, "\x00")
}

func freehireAgeBucket(maxAgeHours float64) int {
	bucket := int(math.Round(maxAgeHours * 60))
	if bucket < 1 {
		return 1
	}
	return bucket
}

func freehireQueryFilters(intent *locations.LocationIntent) (countries, workMode string) {
	if intent == nil {
		return "", ""
	}
	if intent.Kind == "remote" {
		workMode = "remote"
	}
	code := strings.ToUpper(strings.TrimSpace(intent.CountryCode))
	if code == "" {
		return "", workMode
	}
	if code == "CAM" {
		// Central America synthetic code used by countries.json.
		return "bz,cr,sv,gt,hn,ni,pa", workMode
	}
	return strings.ToLower(code), workMode
}

func (s *FreehireScraper) cachedFetch(
	ctx context.Context,
	terms []string,
	countriesParam string,
	workModeParam string,
	cutoff time.Time,
	ageBucket int,
) (freehireResult, error) {
	key := freehireCacheKey{
		termsKey:  freehireTermsKey(terms),
		countries: countriesParam,
		workMode:  workModeParam,
		ageBucket: ageBucket,
	}

	now := s.cacheClock()
	s.mu.Lock()
	if cached, ok := s.cache[key]; ok && cached.ExpiresAt.After(now) {
		s.mu.Unlock()
		return cached.result().clone(), nil
	}
	if call, ok := s.inFlight[key]; ok {
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return freehireResult{}, fmt.Errorf("wait for freehire search: %w", ctx.Err())
		case <-call.done:
			return call.result.clone(), call.err
		}
	}
	call := &freehireSearchCall{done: make(chan struct{})}
	s.inFlight[key] = call
	s.mu.Unlock()

	result, err := s.fetchAllKeywords(ctx, terms, countriesParam, workModeParam, cutoff)
	if err == nil && result.Complete {
		expiresAt := s.cacheClock().Add(freehireCacheTTL)
		s.mu.Lock()
		s.pruneCacheLocked(s.cacheClock())
		if _, exists := s.cache[key]; !exists {
			s.cacheKeys = append(s.cacheKeys, key)
		}
		s.cache[key] = freehireCachedSearch{
			ExpiresAt:    expiresAt,
			Records:      result.clone().Records,
			Order:        append([]string(nil), result.Order...),
			PagesFetched: result.PagesFetched,
			FoundCount:   result.FoundCount,
		}
		s.mu.Unlock()
	}

	call.result = result.clone()
	call.err = err
	s.mu.Lock()
	delete(s.inFlight, key)
	s.mu.Unlock()
	close(call.done)
	return result, err
}

func (s *FreehireScraper) pruneCacheLocked(now time.Time) {
	for _, key := range s.cacheKeys {
		if entry, ok := s.cache[key]; ok && !entry.ExpiresAt.After(now) {
			delete(s.cache, key)
		}
	}
	remaining := make([]freehireCacheKey, 0, len(s.cacheKeys))
	for _, key := range s.cacheKeys {
		if _, ok := s.cache[key]; ok {
			remaining = append(remaining, key)
		}
	}
	s.cacheKeys = remaining
	for len(s.cacheKeys) > freehireCacheLimit {
		oldest := s.cacheKeys[0]
		delete(s.cache, oldest)
		s.cacheKeys = s.cacheKeys[1:]
	}
}

func (s *FreehireScraper) searchDelay() time.Duration {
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
	span := freehireSearchMaxGap - freehireSearchMinGap
	return freehireSearchMinGap + time.Duration(value*float64(span))
}

func (s *FreehireScraper) fetchAllKeywords(
	ctx context.Context,
	terms []string,
	countriesParam string,
	workModeParam string,
	cutoff time.Time,
) (freehireResult, error) {
	result := freehireResult{
		Records:  make(map[string]freehireJob),
		Order:    make([]string, 0),
		Complete: true,
	}
	headers := map[string]string{
		"User-Agent":      freehireUserAgent,
		"Accept":          "application/json",
		"Accept-Language": "es-CL,es;q=0.9,en;q=0.8",
	}

	for termIdx, term := range terms {
		if err := ctx.Err(); err != nil {
			return freehireResult{}, fmt.Errorf("freehire fetch canceled: %w", err)
		}
		if s.fetcher.CircuitOpen() {
			result.Complete = false
			break
		}
		if termIdx > 0 {
			if err := s.sleep(ctx, s.searchDelay()); err != nil {
				return freehireResult{}, err
			}
		}

		for page := 0; page < freehireMaxPages; page++ {
			if err := ctx.Err(); err != nil {
				return freehireResult{}, fmt.Errorf("freehire fetch canceled: %w", err)
			}
			if s.fetcher.CircuitOpen() {
				result.Complete = false
				break
			}
			if page > 0 {
				if err := s.sleep(ctx, s.searchDelay()); err != nil {
					return freehireResult{}, err
				}
			}

			params := map[string]string{
				"q":      term,
				"sort":   "posted_at",
				"limit":  strconv.Itoa(freehirePageSize),
				"offset": strconv.Itoa(page * freehirePageSize),
			}
			if countriesParam != "" {
				params["countries"] = countriesParam
			}
			if workModeParam != "" {
				params["work_mode"] = workModeParam
			}

			resp, err := s.fetcher.Fetch(ctx, httpclient.Request{
				URL:     freehireSearchURL,
				Params:  params,
				Headers: headers,
				Label:   fmt.Sprintf("search %q page %d", term, page+1),
			})
			if err != nil {
				if ctx.Err() != nil {
					return freehireResult{}, err
				}
				result.Complete = false
				break
			}
			if resp == nil || resp.StatusCode != 200 {
				result.Complete = false
				break
			}
			result.PagesFetched++

			payload, err := parseFreehireResponse(resp.Body)
			if err != nil {
				slog.Warn("Freehire invalid JSON payload", "keyword", term, "page", page+1, "error", err)
				result.Complete = false
				break
			}
			if len(payload.Data) == 0 {
				break
			}

			result.FoundCount += len(payload.Data)
			hitOlder := false
			for _, item := range payload.Data {
				postedAt, ok := parseFreehireTimestamp(item.PostedAt)
				if !ok {
					continue
				}
				if postedAt.Before(cutoff) {
					hitOlder = true
					continue
				}
				if strings.TrimSpace(item.ClosedAt) != "" {
					continue
				}
				if item.Reality != nil && item.Reality.FakeFreshness {
					continue
				}
				record, valid := freehireRecordFromItem(item, postedAt)
				if !valid {
					continue
				}
				if _, exists := result.Records[record.Job.ID]; !exists {
					result.Records[record.Job.ID] = record
					result.Order = append(result.Order, record.Job.ID)
				}
			}

			// Because results are ordered by posted_at descending, hitting any
			// item older than cutoff means subsequent pages are also too old.
			if hitOlder || len(payload.Data) < freehirePageSize {
				break
			}
			if payload.Meta.Total > 0 && (page+1)*freehirePageSize >= payload.Meta.Total {
				break
			}
		}
	}
	return result, nil
}

type freehireResponse struct {
	Data []freehireAPIItem `json:"data"`
	Meta struct {
		Total  int `json:"total"`
		Limit  int `json:"limit"`
		Offset int `json:"offset"`
	} `json:"meta"`
}

type freehireAPIItem struct {
	PublicSlug  string   `json:"public_slug"`
	Source      string   `json:"source"`
	SourceType  string   `json:"source_type"`
	ExternalID  string   `json:"external_id"`
	URL         string   `json:"url"`
	ApplyURL    string   `json:"apply_url"`
	Title       string   `json:"title"`
	Company     string   `json:"company"`
	Location    string   `json:"location"`
	Description string   `json:"description"`
	Countries   []string `json:"countries"`
	Cities      []string `json:"cities"`
	WorkMode    string   `json:"work_mode"`
	Remote      *bool    `json:"remote"`
	PostedAt    string   `json:"posted_at"`
	ClosedAt    string   `json:"closed_at"`
	Enrichment  *struct {
		Summary string `json:"summary"`
	} `json:"enrichment"`
	Reality *struct {
		FakeFreshness bool `json:"fake_freshness"`
	} `json:"reality"`
}

func parseFreehireResponse(body []byte) (freehireResponse, error) {
	cleaned := strings.TrimPrefix(strings.TrimSpace(string(body)), "\xef\xbb\xbf")
	var payload freehireResponse
	if err := json.Unmarshal([]byte(cleaned), &payload); err != nil {
		return freehireResponse{}, fmt.Errorf("decode Freehire JSON: %w", err)
	}
	return payload, nil
}

func parseFreehireTimestamp(raw string) (time.Time, bool) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, text); err == nil {
			return parsed.UTC(), true
		}
	}
	return time.Time{}, false
}

func freehireCleanTitle(raw string) string {
	title := strings.Join(strings.Fields(html.UnescapeString(raw)), " ")
	if title == "" {
		return ""
	}
	trimmed := strings.TrimLeft(title, "#")
	if trimmed == "" {
		return ""
	}
	if len(trimmed) < len(title) && strings.HasPrefix(trimmed, " ") {
		title = strings.TrimSpace(trimmed)
	}
	return title
}

func freehireRecordFromItem(item freehireAPIItem, postedAt time.Time) (freehireJob, bool) {
	title := freehireCleanTitle(item.Title)
	if title == "" {
		return freehireJob{}, false
	}

	slug := strings.TrimSpace(item.PublicSlug)
	id := slug
	if id == "" {
		ext := strings.TrimSpace(item.ExternalID)
		if ext == "" {
			return freehireJob{}, false
		}
		if src := strings.TrimSpace(item.Source); src != "" {
			id = src + ":" + ext
		} else {
			id = ext
		}
	}

	jobURL := ""
	if slug != "" {
		jobURL = freehireBaseURL + "/jobs/" + url.PathEscape(slug)
	} else {
		for _, candidate := range []string{item.URL, item.ApplyURL} {
			candidate = strings.TrimSpace(candidate)
			if parsed, err := url.Parse(candidate); err == nil && isHTTPScheme(parsed.Scheme) && parsed.Hostname() != "" {
				jobURL = parsed.String()
				break
			}
		}
	}
	if jobURL == "" {
		return freehireJob{}, false
	}

	company := strings.Join(strings.Fields(html.UnescapeString(item.Company)), " ")
	if company == "" {
		company = "Empresa no especificada"
	}

	isRemote := (item.Remote != nil && *item.Remote) || strings.EqualFold(strings.TrimSpace(item.WorkMode), "remote")
	rawLoc := strings.Join(strings.Fields(html.UnescapeString(item.Location)), " ")

	countries := make([]string, 0, len(item.Countries))
	for _, code := range item.Countries {
		if cleaned := strings.ToUpper(strings.TrimSpace(code)); cleaned != "" {
			countries = append(countries, cleaned)
		}
	}
	cities := make([]string, 0, len(item.Cities))
	for _, city := range item.Cities {
		if cleaned := strings.Join(strings.Fields(city), " "); cleaned != "" {
			cities = append(cities, cleaned)
		}
	}

	description := freehireBuildDescription(item)
	publishedTime := postedAt.UTC()
	publishedLabel := fmt.Sprintf(
		"%d %s %d",
		publishedTime.Day(),
		boardMonthsES[int(publishedTime.Month())-1],
		publishedTime.Year(),
	)

	return freehireJob{
		Job: job.Job{
			ID:                  id,
			Title:               title,
			Company:             company,
			Location:            rawLoc,
			URL:                 jobURL,
			Source:              FreehireSource,
			Origin:              freehireFormatOrigin(item.Source, item.SourceType),
			PublishedAt:         publishedLabel,
			PublishedAtDatetime: &publishedTime,
			CompanyLogoURL:      freehireCompanyLogoURL(company),
			Description:         description,
		},
		Countries:   countries,
		Cities:      cities,
		RawLocation: rawLoc,
		Remote:      isRemote,
	}, true
}

func freehireCompanyLogoURL(company string) string {
	cleaned := strings.Join(strings.Fields(company), " ")
	if cleaned == "" {
		return ""
	}
	lower := strings.ToLower(cleaned)
	for _, placeholder := range []string{
		"empresa confidencial",
		"empresa no especificada",
		"confidencial",
		"confidential",
		"importante empresa",
		"sin especificar",
		"anonymous",
		"stealth",
	} {
		if lower == placeholder || strings.HasPrefix(lower, placeholder+" ") {
			return ""
		}
	}
	return freehireLogoBase + url.PathEscape(cleaned)
}

var freehireOriginNames = map[string]string{
	"adp":             "ADP",
	"ashby":           "Ashby",
	"bamboohr":        "BambooHR",
	"breezy":          "Breezy HR",
	"comeet":          "Comeet",
	"getonbrd":        "Get on Board",
	"greenhouse":      "Greenhouse",
	"himalayas":       "Himalayas",
	"hiringroom":      "HiringRoom",
	"icims":           "iCIMS",
	"jobvite":         "Jobvite",
	"lever":           "Lever",
	"linkedin":        "LinkedIn",
	"loxo":            "Loxo",
	"manatal":         "Manatal",
	"pandapelatam":    "Pandapé",
	"personio":        "Personio",
	"pinpoint":        "Pinpoint",
	"recruitee":       "Recruitee",
	"reddit":          "Reddit",
	"remoteok":        "Remote OK",
	"remotive":        "Remotive",
	"rippling":        "Rippling",
	"smartrecruiters": "SmartRecruiters",
	"telegram":        "Telegram",
	"torre":           "Torre",
	"wellfound":       "Wellfound",
	"weworkremotely":  "We Work Remotely",
	"workable":        "Workable",
	"workday":         "Workday",
}

func freehireFormatOrigin(source, sourceType string) string {
	raw := strings.ToLower(strings.TrimSpace(source))
	if raw == "" {
		return ""
	}
	label := ""
	switch {
	case freehireOriginNames[raw] != "":
		label = freehireOriginNames[raw]
	case strings.HasPrefix(raw, "whatjobs"):
		label = "WhatJobs"
	default:
		words := strings.Fields(strings.NewReplacer("-", " ", "_", " ").Replace(raw))
		for i, w := range words {
			runes := []rune(w)
			if len(runes) > 0 {
				words[i] = strings.ToUpper(string(runes[:1])) + string(runes[1:])
			}
		}
		label = strings.Join(words, " ")
	}
	switch strings.ToLower(strings.TrimSpace(sourceType)) {
	case "ats":
		return "🏢 " + label + " (ATS)"
	case "company":
		return "💼 " + label + " (Sitio de empresa)"
	case "aggregator":
		return "🌐 " + label
	case "social":
		return "💬 " + label + " (Social)"
	default:
		return "📌 " + label
	}
}

func freehireBuildDescription(item freehireAPIItem) string {
	summary := ""
	if item.Enrichment != nil {
		summary = strings.Join(strings.Fields(html.UnescapeString(item.Enrichment.Summary)), " ")
	}
	body := freehireHTMLToText(item.Description)
	switch {
	case summary != "" && body != "":
		if strings.EqualFold(summary, body) {
			return summary
		}
		return summary + "\n\n" + body
	case summary != "":
		return summary
	default:
		return body
	}
}

func freehireHTMLToText(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "<") {
		return strings.Join(strings.Fields(html.UnescapeString(raw)), " ")
	}
	// Separate adjacent block elements so goquery.Text() does not glue headings
	// and paragraphs together (e.g. "<h3>Resumen</h3><p>Texto</p>").
	spaced := strings.NewReplacer(
		"</p>", "</p> ",
		"</div>", "</div> ",
		"</li>", "</li> ",
		"</h1>", "</h1> ",
		"</h2>", "</h2> ",
		"</h3>", "</h3> ",
		"</h4>", "</h4> ",
		"<br>", " ",
		"<br/>", " ",
		"<br />", " ",
	).Replace(raw)
	doc, err := goquery.NewDocumentFromReader(strings.NewReader("<div>" + spaced + "</div>"))
	if err != nil {
		return strings.Join(strings.Fields(html.UnescapeString(raw)), " ")
	}
	return strings.Join(strings.Fields(doc.Text()), " ")
}

func freehireMatchesIntent(record freehireJob, intent *locations.LocationIntent) bool {
	if intent == nil || intent.Kind == "worldwide" {
		return true
	}
	if intent.Kind == "remote" {
		if !record.Remote {
			return false
		}
		if intent.CountryCode == "" {
			return true
		}
		return freehireMatchesCountry(record, intent.CountryCode)
	}
	if intent.CountryCode != "" && !freehireMatchesCountry(record, intent.CountryCode) {
		return false
	}
	if intent.Kind == "country" || strings.TrimSpace(intent.City) == "" {
		return true
	}
	// City intent: allow remote jobs available for that country, jobs with no
	// specific city listed, or jobs whose city/location matches the requested city.
	if record.Remote {
		return true
	}
	wantedCity := locations.Normalize(intent.City)
	if wantedCity == "" {
		return true
	}
	if len(record.Cities) == 0 && freehireRawLocationIsCountryOnly(record.RawLocation, intent.Country()) {
		return true
	}
	for _, city := range record.Cities {
		normalized := locations.Normalize(city)
		if normalized == wantedCity || strings.Contains(normalized, wantedCity) || strings.Contains(wantedCity, normalized) {
			return true
		}
	}
	normalizedLoc := locations.Normalize(record.RawLocation)
	if normalizedLoc != "" && strings.Contains(normalizedLoc, wantedCity) {
		return true
	}
	return false
}

func freehireMatchesCountry(record freehireJob, countryCode string) bool {
	code := strings.ToUpper(strings.TrimSpace(countryCode))
	if code == "" {
		return true
	}
	if len(record.Countries) == 0 {
		// Global/unrestricted remote jobs may omit countries[].
		return record.Remote
	}
	if code == "CAM" {
		camSet := map[string]struct{}{
			"BZ": {}, "CR": {}, "SV": {}, "GT": {}, "HN": {}, "NI": {}, "PA": {},
		}
		for _, c := range record.Countries {
			if _, ok := camSet[c]; ok {
				return true
			}
		}
		return false
	}
	for _, c := range record.Countries {
		if strings.EqualFold(c, code) {
			return true
		}
	}
	return false
}

func freehireRawLocationIsCountryOnly(raw string, country *data.Country) bool {
	norm := locations.Normalize(raw)
	if norm == "" {
		return true
	}
	if country == nil {
		return false
	}
	return norm == locations.Normalize(country.NameES) || norm == locations.Normalize(country.NameEN)
}

func freehireFormatDisplayLocation(record freehireJob, intent *locations.LocationIntent) string {
	raw := strings.TrimSpace(record.RawLocation)
	parts := strings.Split(raw, ",")
	if len(parts) > 4 || len(raw) > 100 {
		// Compact multi-country remote strings (e.g. 50-country LATAM/Americas lists)
		// so embeds remain clean and readable.
		countryCount := len(record.Countries)
		if countryCount < len(parts) {
			countryCount = len(parts)
		}
		if intent != nil && intent.Country() != nil {
			others := countryCount - 1
			if record.Remote {
				if others > 0 {
					return fmt.Sprintf("Remoto (%s y %d países más)", intent.Country().NameES, others)
				}
				return "Remoto (" + intent.Country().NameES + ")"
			}
			if others > 0 {
				return fmt.Sprintf("%s y %d países más", intent.Country().NameES, others)
			}
			return intent.Country().NameES
		}
		if record.Remote {
			return fmt.Sprintf("Remoto (%d países)", countryCount)
		}
		return fmt.Sprintf("%d países", countryCount)
	}

	if raw == "" {
		if record.Remote {
			if intent != nil && intent.Country() != nil {
				return "Remoto (" + intent.Country().NameES + ")"
			}
			return "Remoto"
		}
		if intent != nil && intent.Country() != nil {
			return intent.Country().NameES
		}
		return "Worldwide"
	}

	if record.Remote && !strings.Contains(strings.ToLower(raw), "remot") {
		return raw + " (Remoto)"
	}
	return raw
}
