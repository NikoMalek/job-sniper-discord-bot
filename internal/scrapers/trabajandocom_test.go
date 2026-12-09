package scrapers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/httpclient"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/locations"
)

type trabajandoStubResponse struct {
	status int
	body   string
	err    error
}

type trabajandoStubFetcher struct {
	mu          sync.Mutex
	calls       []httpclient.Request
	responses   map[string][]trabajandoStubResponse
	circuitOpen bool
}

func newTrabajandoStubFetcher() *trabajandoStubFetcher {
	return &trabajandoStubFetcher{
		responses: make(map[string][]trabajandoStubResponse),
	}
}

func (f *trabajandoStubFetcher) on(key string, res ...trabajandoStubResponse) {
	f.responses[key] = append(f.responses[key], res...)
}

func (f *trabajandoStubFetcher) BeginCycle() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.circuitOpen = false
}

func (f *trabajandoStubFetcher) CircuitOpen() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.circuitOpen
}

func (f *trabajandoStubFetcher) Fetch(_ context.Context, req httpclient.Request) (*httpclient.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	key := req.URL
	if req.Params["palabraClave"] != "" {
		key = req.URL + "|" + req.Params["palabraClave"] + "|p=" + req.Params["pagina"] +
			"|r=" + req.Params["region"] + "|j=" + req.Params["jornadas"]
	}
	queue := f.responses[key]
	if len(queue) == 0 {
		return nil, errors.New("unexpected request: " + key)
	}
	next := queue[0]
	f.responses[key] = queue[1:]
	if next.err != nil {
		if errors.Is(next.err, httpclient.ErrCircuitOpen) {
			f.circuitOpen = true
		}
		return nil, next.err
	}
	status := next.status
	if status == 0 {
		status = http.StatusOK
	}
	return &httpclient.Response{
		StatusCode: status,
		Body:       []byte(next.body),
		FinalURL:   req.URL,
	}, nil
}

func noSleep(context.Context, time.Duration) error { return nil }

func TestTrabajandoPlan(t *testing.T) {
	scraper := NewTrabajandoScraper(TrabajandoOptions{})

	tests := []struct {
		name           string
		rawLocation    string
		wantSupported  bool
		wantSearch     string
		wantNoteSubstr string
	}{
		{
			name:           "worldwide searches Chile",
			rawLocation:    "Worldwide",
			wantSupported:  true,
			wantSearch:     "Chile",
			wantNoteSubstr: "solo cubre ofertas de Chile",
		},
		{
			name:           "remote global uses Teletrabajo in Chile",
			rawLocation:    "Remoto",
			wantSupported:  true,
			wantSearch:     "Remoto, Chile",
			wantNoteSubstr: "Teletrabajo",
		},
		{
			name:           "remote Chile uses Teletrabajo",
			rawLocation:    "Remoto, Chile",
			wantSupported:  true,
			wantSearch:     "Remoto, Chile",
			wantNoteSubstr: "Teletrabajo",
		},
		{
			name:          "Chile searches all country",
			rawLocation:   "Chile",
			wantSupported: true,
			wantSearch:    "Chile",
		},
		{
			name:           "Santiago resolves to RM",
			rawLocation:    "Santiago, Chile",
			wantSupported:  true,
			wantSearch:     "Región Metropolitana de Santiago, Chile",
			wantNoteSubstr: "filtra por región",
		},
		{
			name:           "Viña del Mar resolves to Valparaíso",
			rawLocation:    "Viña del Mar, Chile",
			wantSupported:  true,
			wantSearch:     "Valparaíso, Chile",
			wantNoteSubstr: "Valparaíso",
		},
		{
			name:           "unknown Chilean city falls back to Chile",
			rawLocation:    "Pueblo Desconocido, Chile",
			wantSupported:  true,
			wantSearch:     "Chile",
			wantNoteSubstr: "todo el país",
		},
		{
			name:          "Spain is paused",
			rawLocation:   "Madrid, España",
			wantSupported: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			intent, err := locations.Parse(tt.rawLocation)
			if err != nil {
				t.Fatalf("parse %q: %v", tt.rawLocation, err)
			}
			plan := scraper.Plan(&intent)
			if plan.Supported != tt.wantSupported {
				t.Fatalf("Supported = %v, want %v (plan=%+v)", plan.Supported, tt.wantSupported, plan)
			}
			if plan.SearchLocation != tt.wantSearch {
				t.Errorf("SearchLocation = %q, want %q", plan.SearchLocation, tt.wantSearch)
			}
			if tt.wantNoteSubstr != "" && !strings.Contains(plan.Note, tt.wantNoteSubstr) {
				t.Errorf("Note = %q, want substring %q", plan.Note, tt.wantNoteSubstr)
			}
			if !tt.wantSupported && plan.Reason == "" {
				t.Error("unsupported plan must include pause reason")
			}
		})
	}
}

func TestTrabajandoFetchJobsEnrichesFiltersAndCaches(t *testing.T) {
	loc := time.FixedZone("America/Santiago", -3*3600)
	now := time.Date(2026, 12, 7, 19, 30, 0, 0, loc)
	fetcher := newTrabajandoStubFetcher()

	searchBody := `{
		"cantidadRegistros": 4,
		"cantidadPaginas": 1,
		"paginaActual": 1,
		"ofertas": [
			{
				"idOferta": 1001,
				"nombreCargo": "Backend Python Developer",
				"urlLogo": "https://staticcdn.trabajando.cl/company/1/logo.png",
				"nombreEmpresa": "Acme Chile",
				"descripcionOferta": "<p>Resumen breve</p>",
				"publicadoHace": "Publicada hoy",
				"ubicacion": "Providencia, Metropolitana de Santiago",
				"nombreJornada": "Teletrabajo",
				"fechaPublicacion": "2026-12-07 18:30"
			},
			{
				"idOferta": 1002,
				"nombreCargo": "Python Oferta Antigua",
				"urlLogo": "",
				"nombreEmpresa": "Old Corp",
				"descripcionOferta": "Vieja",
				"publicadoHace": "Hace 3 días",
				"ubicacion": "Santiago",
				"nombreJornada": "Jornada Completa",
				"fechaPublicacion": "2026-12-05 10:00"
			},
			{
				"idOferta": 1003,
				"nombreCargo": "Python Oferta Ya Conocida",
				"urlLogo": "",
				"nombreEmpresa": "Known Corp",
				"descripcionOferta": "Conocida",
				"publicadoHace": "Publicada hoy",
				"ubicacion": "Santiago",
				"nombreJornada": "Jornada Completa",
				"fechaPublicacion": "2026-12-07 19:00"
			},
			{
				"idOferta": 1004,
				"nombreCargo": "Asistente Servicio al Cliente",
				"urlLogo": "",
				"nombreEmpresa": "Retail Corp",
				"descripcionOferta": "Esta oportunidad es para ti con Python",
				"publicadoHace": "Publicada hoy",
				"ubicacion": "Santiago",
				"nombreJornada": "Jornada Completa",
				"fechaPublicacion": "2026-12-07 19:15"
			}
		]
	}`

	detailBody := `{
		"idOferta": 1001,
		"slug": "1001-backend-python-developer",
		"nombreCargo": "Backend Python Developer",
		"nombreEmpresaFantasia": "Acme Tech",
		"descripcionOferta": "<p>Construye servicios en Python.</p><p>Trabajo remoto.</p>",
		"requisitosMinimos": "<ul><li>Go o Python</li><li>SQL</li></ul>",
		"nombreJornada": "Teletrabajo",
		"urlLogo": "https://staticcdn.trabajando.cl/company/1/logo.png",
		"ubicacion": {
			"nombreRegion": "Metropolitana de Santiago",
			"nombreComuna": "Providencia"
		}
	}`

	searchKey := trabajandoSearchURL + "|python|p=1|r=1|j="
	fetcher.on(searchKey, trabajandoStubResponse{body: searchBody})
	fetcher.on(trabajandoDetailURLPrefix+"1001", trabajandoStubResponse{body: detailBody})

	scraper := NewTrabajandoScraper(TrabajandoOptions{
		Fetcher:    fetcher,
		Clock:      func() time.Time { return now },
		CacheClock: func() time.Time { return now },
		Sleep:      noSleep,
		Random:     func() float64 { return 0.5 },
		Location:   loc,
	})

	jobs, err := scraper.FetchJobs(
		context.Background(),
		[]string{"python"},
		"Región Metropolitana de Santiago, Chile",
		4,
		map[string]struct{}{"1003": {}},
	)
	if err != nil {
		t.Fatalf("FetchJobs() error = %v", err)
	}
	if len(jobs) != 1 {
		t.Fatalf("len(jobs) = %d, want 1 (%+v)", len(jobs), jobs)
	}

	got := jobs[0]
	if got.ID != "1001" {
		t.Errorf("ID = %q, want 1001", got.ID)
	}
	if got.URL != "https://www.trabajando.cl/trabajo/1001-backend-python-developer" {
		t.Errorf("URL = %q", got.URL)
	}
	if got.Company != "Acme Tech" {
		t.Errorf("Company = %q, want Acme Tech", got.Company)
	}
	if got.Location != "Providencia, Metropolitana de Santiago (Remoto)" {
		t.Errorf("Location = %q", got.Location)
	}
	if got.Source != TrabajandoSource {
		t.Errorf("Source = %q, want %q", got.Source, TrabajandoSource)
	}
	if !strings.Contains(got.Description, "Construye servicios en Python.") ||
		!strings.Contains(got.Description, "Go o Python") {
		t.Errorf("Description = %q", got.Description)
	}
	if got.PublishedAtDatetime == nil || !got.PublishedAtDatetime.Equal(time.Date(2026, 12, 7, 18, 30, 0, 0, loc).UTC()) {
		t.Errorf("PublishedAtDatetime = %v", got.PublishedAtDatetime)
	}
	if got.PublishedAt != "7 dic 2026, 18:30" {
		t.Errorf("PublishedAt = %q", got.PublishedAt)
	}

	// Second call within TTL must hit both search cache and detail cache (zero extra HTTP calls).
	callsBefore := len(fetcher.calls)
	second, err := scraper.FetchJobs(
		context.Background(),
		[]string{"python"},
		"Región Metropolitana de Santiago, Chile",
		4,
		map[string]struct{}{"1003": {}},
	)
	if err != nil {
		t.Fatalf("second FetchJobs() error = %v", err)
	}
	if len(second) != 1 || second[0].ID != "1001" {
		t.Fatalf("unexpected cached result: %+v", second)
	}
	if len(fetcher.calls) != callsBefore {
		t.Errorf("expected cache hit with no new HTTP calls; got %d new calls", len(fetcher.calls)-callsBefore)
	}
}

func TestTrabajandoRemoteFilterAndDeferredRetry(t *testing.T) {
	loc := time.FixedZone("America/Santiago", -3*3600)
	now := time.Date(2026, 12, 7, 19, 30, 0, 0, loc)
	fetcher := newTrabajandoStubFetcher()

	searchBody := `{
		"cantidadRegistros": 2,
		"cantidadPaginas": 1,
		"paginaActual": 1,
		"ofertas": [
			{
				"idOferta": 2001,
				"nombreCargo": "Desarrollador Golang Remoto",
				"nombreEmpresa": "RemoteCo",
				"ubicacion": "Santiago",
				"nombreJornada": "Teletrabajo",
				"fechaPublicacion": "2026-12-07 19:10"
			},
			{
				"idOferta": 2002,
				"nombreCargo": "Golang Oferta Expirada",
				"nombreEmpresa": "GoneCo",
				"ubicacion": "Santiago",
				"nombreJornada": "Teletrabajo",
				"fechaPublicacion": "2026-12-07 19:05"
			}
		]
	}`
	searchKey := trabajandoSearchURL + "|golang|p=1|r=|j=9"
	fetcher.on(searchKey, trabajandoStubResponse{body: searchBody})
	// First cycle: 2001 fails transiently (deferred), 2002 returns 404 (expired).
	fetcher.on(trabajandoDetailURLPrefix+"2001",
		trabajandoStubResponse{status: http.StatusBadGateway},
		trabajandoStubResponse{body: `{"idOferta":2001,"slug":"2001-dev-remoto","nombreCargo":"Dev Remoto","descripcionOferta":"<p>Full remoto</p>"}`},
	)
	fetcher.on(trabajandoDetailURLPrefix+"2002", trabajandoStubResponse{status: http.StatusNotFound})

	scraper := NewTrabajandoScraper(TrabajandoOptions{
		Fetcher:    fetcher,
		Clock:      func() time.Time { return now },
		CacheClock: func() time.Time { return now },
		Sleep:      noSleep,
		Random:     func() float64 { return 0 },
		Location:   loc,
	})

	first, err := scraper.FetchJobs(context.Background(), []string{"golang"}, "Remoto, Chile", 24, nil)
	if err != nil {
		t.Fatalf("first FetchJobs() error = %v", err)
	}
	if len(first) != 0 {
		t.Fatalf("expected 0 jobs on first cycle (1 deferred, 1 expired), got %d", len(first))
	}

	// Second cycle (still within search cache): 2001 is retried from deferred queue and succeeds.
	// 2002 is still in cached search results so mock 404 again.
	fetcher.on(trabajandoDetailURLPrefix+"2002", trabajandoStubResponse{status: http.StatusNotFound})
	second, err := scraper.FetchJobs(context.Background(), []string{"golang"}, "Remoto, Chile", 24, nil)
	if err != nil {
		t.Fatalf("second FetchJobs() error = %v", err)
	}
	if len(second) != 1 || second[0].ID != "2001" ||
		second[0].URL != "https://www.trabajando.cl/trabajo/2001-dev-remoto" {
		t.Fatalf("unexpected retry result: %+v", second)
	}
}

func TestTrabajandoMatchesTitleKeywordsAndAliases(t *testing.T) {
	scraper := NewTrabajandoScraper(TrabajandoOptions{})
	tests := []struct {
		title    string
		terms    []string
		expected bool
	}{
		{"Ingeniero de Desarrollo TI", []string{"ti"}, true},
		{"Asistente Servicio al Cliente y Ventas", []string{"ti"}, false},
		{"Desarrollador Full-Stack Senior", []string{"fullstack"}, true},
		{"Software Engineer Remote", []string{"ingeniero de software"}, true},
		{"Ingeniero de Minas", []string{"ingeniero de software"}, false},
		{"Analista de Planificación", []string{"python"}, false},
	}
	for _, tt := range tests {
		if got := scraper.matchesTitleKeywords(tt.title, tt.terms); got != tt.expected {
			t.Errorf("matchesTitleKeywords(%q, %v) = %v, want %v", tt.title, tt.terms, got, tt.expected)
		}
	}
}

func TestTrabajandoSecuritySanitization(t *testing.T) {
	for _, rawLogo := range []string{
		"",
		"   ",
		"javascript:alert(1)",
		"data:image/png;base64,AAAA",
		"file:///etc/passwd",
		"https://",
		"://bad-url",
	} {
		if got := cleanTrabajandoLogo(rawLogo); got != "" {
			t.Errorf("cleanTrabajandoLogo(%q) = %q, want empty", rawLogo, got)
		}
	}
	if got := cleanTrabajandoLogo("/company/1/logo.png"); got != "https://www.trabajando.cl/company/1/logo.png" {
		t.Errorf("relative logo = %q", got)
	}

	card := job.Job{
		ID:    "555",
		Title: "Backend Developer",
		URL:   "https://www.trabajando.cl/trabajo/555",
	}
	for _, badSlug := range []string{
		"../admin",
		"foo/bar",
		"555?redirect=https://evil.com",
		"555#frag",
		"555@evil.com",
		"555 bad slug",
		`555\evil`,
	} {
		body := fmt.Sprintf(`{"idOferta":555,"slug":%q,"nombreCargo":"Backend Developer","descripcionOferta":"<script>alert(1)</script><style>body{display:none}</style><p>Oferta real</p>","requisitosMinimos":"<noscript>hidden</noscript><ul><li>Go</li></ul>","urlLogo":"javascript:alert(1)"}`, badSlug)
		got, ok := parseTrabajandoDetail([]byte(body), card)
		if !ok {
			t.Fatalf("parseTrabajandoDetail failed for slug %q", badSlug)
		}
		if got.URL != card.URL {
			t.Errorf("unsafe slug %q produced URL %q, want fallback %q", badSlug, got.URL, card.URL)
		}
		if got.CompanyLogoURL != "" {
			t.Errorf("unsafe logo was not stripped: %q", got.CompanyLogoURL)
		}
		if strings.Contains(got.Description, "alert(1)") || strings.Contains(got.Description, "display:none") || strings.Contains(got.Description, "hidden") {
			t.Errorf("script/style/noscript leaked into description: %q", got.Description)
		}
		if !strings.Contains(got.Description, "Oferta real") || !strings.Contains(got.Description, "Go") {
			t.Errorf("expected real text in description, got: %q", got.Description)
		}
	}
}

func TestTrabajandoResilienceErrorsAndCircuitBreaker(t *testing.T) {
	loc := time.FixedZone("America/Santiago", -3*3600)
	now := time.Date(2026, 12, 7, 19, 30, 0, 0, loc)

	t.Run("canceled context and invalid maxAge", func(t *testing.T) {
		scraper := NewTrabajandoScraper(TrabajandoOptions{Fetcher: newTrabajandoStubFetcher()})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := scraper.FetchJobs(ctx, []string{"python"}, "Chile", 24, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled err = %v, want context.Canceled", err)
		}
		if _, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", math.NaN(), nil); err == nil {
			t.Fatal("expected error for NaN maxAgeHours")
		}
		if _, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", math.Inf(1), nil); err == nil {
			t.Fatal("expected error for +Inf maxAgeHours")
		}
	})

	t.Run("malformed search JSON is not cached", func(t *testing.T) {
		fetcher := newTrabajandoStubFetcher()
		searchKey := trabajandoSearchURL + "|python|p=1|r=|j="
		goodSearch := `{"cantidadRegistros":1,"cantidadPaginas":1,"paginaActual":1,"ofertas":[{"idOferta":3001,"nombreCargo":"Python Dev","nombreEmpresa":"Acme","ubicacion":"Santiago","fechaPublicacion":"2026-12-07 19:00"}]}`
		fetcher.on(searchKey,
			trabajandoStubResponse{body: "{broken-json"},
			trabajandoStubResponse{body: goodSearch},
		)
		fetcher.on(trabajandoDetailURLPrefix+"3001", trabajandoStubResponse{body: "{broken-detail"})

		scraper := NewTrabajandoScraper(TrabajandoOptions{
			Fetcher:    fetcher,
			Clock:      func() time.Time { return now },
			CacheClock: func() time.Time { return now },
			Sleep:      noSleep,
			Random:     func() float64 { return 0.5 },
			Location:   loc,
		})

		first, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil)
		if err != nil {
			t.Fatalf("first FetchJobs() error = %v", err)
		}
		if len(first) != 0 {
			t.Fatalf("expected 0 jobs on malformed search JSON, got %d", len(first))
		}

		// Second call must retry search (not cached) and safely fall back to card on malformed detail JSON.
		second, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil)
		if err != nil {
			t.Fatalf("second FetchJobs() error = %v", err)
		}
		if len(second) != 1 || second[0].ID != "3001" || second[0].URL != "https://www.trabajando.cl/trabajo/3001" {
			t.Fatalf("unexpected fallback card: %+v", second)
		}
	})

	t.Run("circuit open mid-detail defers remaining jobs", func(t *testing.T) {
		fetcher := newTrabajandoStubFetcher()
		searchKey := trabajandoSearchURL + "|python|p=1|r=|j="
		searchBody := `{"cantidadRegistros":2,"cantidadPaginas":1,"paginaActual":1,"ofertas":[
			{"idOferta":4001,"nombreCargo":"Python One","nombreEmpresa":"Acme","fechaPublicacion":"2026-12-07 19:00"},
			{"idOferta":4002,"nombreCargo":"Python Two","nombreEmpresa":"Acme","fechaPublicacion":"2026-12-07 18:50"}
		]}`
		fetcher.on(searchKey, trabajandoStubResponse{body: searchBody})
		fetcher.on(trabajandoDetailURLPrefix+"4001", trabajandoStubResponse{err: httpclient.ErrCircuitOpen})

		scraper := NewTrabajandoScraper(TrabajandoOptions{
			Fetcher:    fetcher,
			Clock:      func() time.Time { return now },
			CacheClock: func() time.Time { return now },
			Sleep:      noSleep,
			Random:     func() float64 { return 0.5 },
			Location:   loc,
		})

		got, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil)
		if err != nil {
			t.Fatalf("FetchJobs() error = %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("expected 0 jobs when circuit opens, got %d", len(got))
		}
		// 4002 must not have been requested because circuit opened on 4001.
		for _, call := range fetcher.calls {
			if call.URL == trabajandoDetailURLPrefix+"4002" {
				t.Fatal("detail 4002 must not be fetched once circuit is open")
			}
		}
	})
}

type blockingTrabajandoFetcher struct {
	searchCalls atomic.Int32
	gate        chan struct{}
	searchBody  []byte
	detailBody  []byte
}

func (f *blockingTrabajandoFetcher) BeginCycle()       {}
func (f *blockingTrabajandoFetcher) CircuitOpen() bool { return false }
func (f *blockingTrabajandoFetcher) Fetch(_ context.Context, req httpclient.Request) (*httpclient.Response, error) {
	if req.URL == trabajandoSearchURL {
		f.searchCalls.Add(1)
		<-f.gate
		return &httpclient.Response{StatusCode: http.StatusOK, Body: f.searchBody, FinalURL: req.URL}, nil
	}
	return &httpclient.Response{StatusCode: http.StatusOK, Body: f.detailBody, FinalURL: req.URL}, nil
}

func TestTrabajandoConcurrentInFlightSearchDeduplication(t *testing.T) {
	loc := time.FixedZone("America/Santiago", -3*3600)
	now := time.Date(2026, 12, 7, 19, 30, 0, 0, loc)

	fetcher := &blockingTrabajandoFetcher{
		gate:       make(chan struct{}),
		searchBody: []byte(`{"cantidadRegistros":1,"cantidadPaginas":1,"paginaActual":1,"ofertas":[{"idOferta":5001,"nombreCargo":"Python Concurrent","nombreEmpresa":"Acme","fechaPublicacion":"2026-12-07 19:00"}]}`),
		detailBody: []byte(`{"idOferta":5001,"slug":"5001-python-concurrent","nombreCargo":"Python Concurrent","descripcionOferta":"<p>Ok</p>"}`),
	}

	scraper := NewTrabajandoScraper(TrabajandoOptions{
		Fetcher:    fetcher,
		Clock:      func() time.Time { return now },
		CacheClock: func() time.Time { return now },
		Sleep:      noSleep,
		Random:     func() float64 { return 0.5 },
		Location:   loc,
	})

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	counts := make(chan int, workers)

	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			jobs, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil)
			if err != nil {
				errs <- err
				return
			}
			counts <- len(jobs)
		}()
	}

	// Wait until the first goroutine reaches the blocked search, then release all.
	for fetcher.searchCalls.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	close(fetcher.gate)
	wg.Wait()
	close(errs)
	close(counts)

	for err := range errs {
		t.Fatalf("concurrent FetchJobs() error = %v", err)
	}
	for count := range counts {
		if count != 1 {
			t.Fatalf("concurrent caller received %d jobs, want 1", count)
		}
	}
	if calls := fetcher.searchCalls.Load(); calls != 1 {
		t.Fatalf("searchCalls = %d, want 1 (in-flight deduplication)", calls)
	}
}

func TestTrabajandoMaxDetailsCapDefersExcess(t *testing.T) {
	loc := time.FixedZone("America/Santiago", -3*3600)
	now := time.Date(2026, 12, 7, 19, 30, 0, 0, loc)
	fetcher := newTrabajandoStubFetcher()

	// Build 2 pages (15 + 15 = 30 recent Python offers) to exceed trabajandoMaxDetails (25).
	buildPage := func(startID int) string {
		offers := make([]trabajandoSearchOffer, 0, trabajandoPageSize)
		for i := range trabajandoPageSize {
			id := int64(startID + i)
			offers = append(offers, trabajandoSearchOffer{
				IDOferta:         id,
				NombreCargo:      fmt.Sprintf("Python Engineer %d", id),
				NombreEmpresa:    "Acme",
				Ubicacion:        "Santiago",
				FechaPublicacion: "2026-12-07 19:00",
			})
			detailJSON := fmt.Sprintf(`{"idOferta":%d,"slug":"%d-python-engineer","nombreCargo":"Python Engineer %d","descripcionOferta":"<p>Desc</p>"}`, id, id, id)
			fetcher.on(fmt.Sprintf("%s%d", trabajandoDetailURLPrefix, id), trabajandoStubResponse{body: detailJSON})
		}
		raw, _ := json.Marshal(trabajandoSearchResponse{
			CantidadRegistros: 30,
			CantidadPaginas:   2,
			PaginaActual:      1,
			Ofertas:           offers,
		})
		return string(raw)
	}

	fetcher.on(trabajandoSearchURL+"|python|p=1|r=|j=", trabajandoStubResponse{body: buildPage(6000)})
	fetcher.on(trabajandoSearchURL+"|python|p=2|r=|j=", trabajandoStubResponse{body: buildPage(6015)})

	scraper := NewTrabajandoScraper(TrabajandoOptions{
		Fetcher:    fetcher,
		Clock:      func() time.Time { return now },
		CacheClock: func() time.Time { return now },
		Sleep:      noSleep,
		Random:     func() float64 { return 0.5 },
		Location:   loc,
	})

	first, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil)
	if err != nil {
		t.Fatalf("first FetchJobs() error = %v", err)
	}
	if len(first) != trabajandoMaxDetails {
		t.Fatalf("first cycle returned %d jobs, want cap %d", len(first), trabajandoMaxDetails)
	}

	// Mark the first 25 as known; second cycle must drain the 5 deferred jobs cleanly.
	known := make(map[string]struct{}, len(first))
	for _, j := range first {
		known[j.ID] = struct{}{}
	}
	second, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, known)
	if err != nil {
		t.Fatalf("second FetchJobs() error = %v", err)
	}
	if len(second) != 5 {
		t.Fatalf("second cycle returned %d deferred jobs, want 5", len(second))
	}
}
