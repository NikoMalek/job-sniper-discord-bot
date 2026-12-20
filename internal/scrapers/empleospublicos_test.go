package scrapers

import (
	"context"
	"encoding/json"
	"errors"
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

type epStubFetcher struct {
	mu          sync.Mutex
	calls       []httpclient.Request
	circuitOpen bool
	beginCycles int
	handler     func(call int, req httpclient.Request) (*httpclient.Response, error)
}

func (f *epStubFetcher) Fetch(_ context.Context, req httpclient.Request) (*httpclient.Response, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	call := len(f.calls)
	handler := f.handler
	f.mu.Unlock()
	if handler == nil {
		return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"total":0,"data":[]}`)}, nil
	}
	return handler(call, req)
}

func (f *epStubFetcher) BeginCycle() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.beginCycles++
	f.circuitOpen = false
}

func (f *epStubFetcher) CircuitOpen() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.circuitOpen
}

func (f *epStubFetcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *epStubFetcher) callAt(index int) httpclient.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[index]
}

func epNoopSleep(_ context.Context, _ time.Duration) error { return nil }

func newTestEPScraper(fetcher httpclient.Fetcher, now time.Time) *EmpleosPublicosScraper {
	loc := time.FixedZone("America/Santiago", -3*60*60)
	return NewEmpleosPublicosScraper(EmpleosPublicosOptions{
		Fetcher:    fetcher,
		Clock:      func() time.Time { return now },
		CacheClock: func() time.Time { return now },
		Sleep:      epNoopSleep,
		Random:     func() float64 { return 0.5 },
		Location:   loc,
	})
}

func TestEmpleosPublicosScraperPlan(t *testing.T) {
	scraper := newTestEPScraper(&epStubFetcher{}, time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC))

	tests := []struct {
		name           string
		input          string
		wantSupported  bool
		wantLocation   string
		wantNoteSubstr string
	}{
		{
			name:           "worldwide",
			input:          "Worldwide",
			wantSupported:  true,
			wantLocation:   "Chile",
			wantNoteSubstr: "solo puede buscar convocatorias en Chile",
		},
		{
			name:           "remote chile",
			input:          "Remoto, Chile",
			wantSupported:  true,
			wantLocation:   "Chile",
			wantNoteSubstr: "Empleos Públicos no tiene filtro remoto",
		},
		{
			name:           "country chile",
			input:          "Chile",
			wantSupported:  true,
			wantLocation:   "Chile",
			wantNoteSubstr: "fecha de inicio (sin hora)",
		},
		{
			name:           "city mapped to region",
			input:          "Santiago, Chile",
			wantSupported:  true,
			wantLocation:   "Región Metropolitana de Santiago, Chile",
			wantNoteSubstr: "Empleos Públicos filtra por región",
		},
		{
			name:           "commune alias mapped to valparaiso",
			input:          "Viña del Mar, Chile",
			wantSupported:  true,
			wantLocation:   "Valparaíso, Chile",
			wantNoteSubstr: "Empleos Públicos filtra por región",
		},
		{
			name:           "unknown chilean city falls back to Chile",
			input:          "Pueblito Inventado, Chile",
			wantSupported:  true,
			wantLocation:   "Chile",
			wantNoteSubstr: "no reconoció «Pueblito Inventado»",
		},
		{
			name:          "unsupported country pauses portal",
			input:         "España",
			wantSupported: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			intent, err := locations.Parse(tt.input)
			if err != nil {
				t.Fatalf("locations.Parse(%q): %v", tt.input, err)
			}
			plan := scraper.Plan(&intent)
			if plan.Supported != tt.wantSupported {
				t.Fatalf("Plan(%q).Supported = %v, want %v (reason=%q)", tt.input, plan.Supported, tt.wantSupported, plan.Reason)
			}
			if plan.SearchLocation != tt.wantLocation {
				t.Errorf("Plan(%q).SearchLocation = %q, want %q", tt.input, plan.SearchLocation, tt.wantLocation)
			}
			if tt.wantNoteSubstr != "" && !strings.Contains(plan.Note, tt.wantNoteSubstr) {
				t.Errorf("Plan(%q).Note = %q, want substring %q", tt.input, plan.Note, tt.wantNoteSubstr)
			}
			if !tt.wantSupported && plan.Reason == "" {
				t.Errorf("Plan(%q) unsupported without Reason", tt.input)
			}
		})
	}
}

func TestEmpleosPublicosFetchJobsParsesEnrichesAndFilters(t *testing.T) {
	// 2026-12-12 12:00 Chile time (-03:00) == 2026-12-12 15:00 UTC.
	// With maxAgeHours=24, cutoffDate is 2026-12-11.
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	searchPayload := "\xef\xbb\xbf" + `{
		"total": 4,
		"data": [
			{
				"Ministerio": "Ministerio de Minería",
				"Institución / Entidad": "Servicio Nacional de Geología y Minería /  ",
				"Cargo": "  Ingeniero(a) de Sistemas  ",
				"Área de Trabajo": "Tecnologías de Información",
				"Región": "Región Metropolitana de Santiago",
				"Ciudad": "Santiago",
				"Tipo de Vacante": "Contrata",
				"Renta Bruta": "2489629,00",
				"Fecha Inicio": "12/12/2026 0:00:00",
				"Fecha Cierre Convocatoria": "24/12/2026 14:00:00",
				"url": "https://www.empleospublicos.cl/pub/convocatorias/convpostularavisoTrabajo.aspx?i=145567&c=0&j=0&tipo=convpostularavisoTrabajo",
				"Cargo Profesional": "Profesionales"
			},
			{
				"Ministerio": "Ministerio de Educación",
				"Institución / Entidad": "JUNJI / Dirección Regional",
				"Cargo": "Analista TI Externo",
				"Región": "Región del Biobío",
				"Ciudad": "Concepción",
				"Fecha Inicio": "11/12/2026 0:00:00",
				"url": "https://junji.myfront.cl/oferta-de-empleo/20025/analista-ti/"
			},
			{
				"Ministerio": "Ministerio de Salud",
				"Institución / Entidad": "Hospital Demo",
				"Cargo": "Convocatoria Antigua",
				"Región": "Región Metropolitana de Santiago",
				"Ciudad": "Santiago",
				"Fecha Inicio": "09/12/2026 0:00:00",
				"url": "https://www.empleospublicos.cl/pub/convocatorias/convpostularavisoTrabajo.aspx?i=145100&c=0&j=0&tipo=convpostularavisoTrabajo"
			},
			{
				"Ministerio": "Ministerio de Salud",
				"Institución / Entidad": "Hospital Demo",
				"Cargo": "Ya Notificada",
				"Región": "Región Metropolitana de Santiago",
				"Ciudad": "Santiago",
				"Fecha Inicio": "12/12/2026 0:00:00",
				"url": "https://www.empleospublicos.cl/pub/convocatorias/convpostularavisoTrabajo.aspx?i=145599&c=0&j=0&tipo=convpostularavisoTrabajo"
			}
		]
	}`
	detailHTML := `<html><body><div class="detail-template__subsection"><h3>Objetivo del cargo</h3><p>Liderar el desarrollo y soporte de sistemas internos.</p></div></body></html>`

	fetcher := &epStubFetcher{
		handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
			if req.URL == epSearchURL {
				return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(searchPayload)}, nil
			}
			return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(detailHTML)}, nil
		},
	}
	scraper := newTestEPScraper(fetcher, now)

	jobs, err := scraper.FetchJobs(
		context.Background(),
		[]string{"sistemas"},
		"Región Metropolitana de Santiago, Chile",
		24,
		map[string]struct{}{"145599": {}},
	)
	if err != nil {
		t.Fatalf("FetchJobs() unexpected error: %v", err)
	}
	// 1 search call + 1 detail call (only for 145567; external JUNJI URL is never fetched, 145100 is too old, 145599 is known).
	if fetcher.callCount() != 2 {
		t.Fatalf("HTTP calls = %d, want 2", fetcher.callCount())
	}

	searchReq := fetcher.callAt(0)
	if searchReq.Params["q"] != "sistemas" || searchReq.Params["status"] != "Abierta" || searchReq.Params["sort"] != "recent" {
		t.Errorf("unexpected search params: %v", searchReq.Params)
	}
	if searchReq.Params["region"] != "Región Metropolitana de Santiago" {
		t.Errorf("region param = %q", searchReq.Params["region"])
	}

	if len(jobs) != 2 {
		t.Fatalf("len(jobs) = %d, want 2: %+v", len(jobs), jobs)
	}

	first := jobs[0]
	if first.ID != "145567" || first.Title != "Ingeniero(a) de Sistemas" {
		t.Errorf("unexpected first job: %+v", first)
	}
	if first.Company != "Servicio Nacional de Geología y Minería" {
		t.Errorf("first.Company = %q", first.Company)
	}
	if first.Location != "Santiago, Región Metropolitana de Santiago" {
		t.Errorf("first.Location = %q", first.Location)
	}
	if first.Source != EmpleosPublicosSource {
		t.Errorf("first.Source = %q, want %q", first.Source, EmpleosPublicosSource)
	}
	if first.CompanyLogoURL != epDefaultLogoURL {
		t.Errorf("first.CompanyLogoURL = %q, want %q", first.CompanyLogoURL, epDefaultLogoURL)
	}
	if first.PublishedAt != "12 dic 2026" || first.PublishedAtDatetime != nil {
		t.Errorf("first published = (%q, %v)", first.PublishedAt, first.PublishedAtDatetime)
	}
	if !strings.Contains(first.Description, "Liderar el desarrollo y soporte") ||
		!strings.Contains(first.Description, "Renta bruta: $2.489.629") {
		t.Errorf("first.Description = %q", first.Description)
	}

	second := jobs[1]
	if !strings.HasPrefix(second.ID, "ext-") {
		t.Errorf("external job ID = %q, want ext- prefix", second.ID)
	}
	if second.Company != "JUNJI / Dirección Regional" {
		t.Errorf("second.Company = %q", second.Company)
	}
	if second.PublishedAt != "11 dic 2026" {
		t.Errorf("second.PublishedAt = %q, want 11 dic 2026", second.PublishedAt)
	}
}

func TestEmpleosPublicosPaginationAndCaching(t *testing.T) {
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	loc := time.FixedZone("America/Santiago", -3*60*60)

	singleItemBody, _ := json.Marshal(epSearchPage{
		Total: 1,
		Data: []map[string]any{{
			"Cargo":        "Analista de Datos",
			"Ministerio":   "Ministerio de Hacienda",
			"Región":       "Región Metropolitana de Santiago",
			"Ciudad":       "Santiago",
			"Fecha Inicio": "12/12/2026 0:00:00",
			"url":          "https://adp.serviciocivil.cl/concursos-spl/opencms/convocatoria/ADP-1",
			"concurso":     "ADP-1",
		}},
	})

	t.Run("singleflight deduplicates concurrent callers", func(t *testing.T) {
		started := make(chan struct{})
		waiting := make(chan struct{})
		release := make(chan struct{})
		firstDone := make(chan struct{})
		var calls atomic.Int32
		var waitOnce sync.Once

		fetcher := &epStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				if calls.Add(1) == 1 {
					close(started)
					<-release
				}
				return &httpclient.Response{StatusCode: http.StatusOK, Body: singleItemBody}, nil
			},
		}

		scraper := NewEmpleosPublicosScraper(EmpleosPublicosOptions{
			Fetcher:    fetcher,
			Clock:      func() time.Time { return now },
			CacheClock: func() time.Time { return now },
			Sleep:      epNoopSleep,
			Random:     func() float64 { return 0.5 },
			Location:   loc,
		})
		scraper.onSingleflightWait = func() {
			waitOnce.Do(func() { close(waiting) })
		}

		var wg sync.WaitGroup
		wg.Add(2)
		errs := make([]error, 2)
		counts := make([]int, 2)
		go func() {
			defer wg.Done()
			defer close(firstDone)
			jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
			errs[0], counts[0] = err, len(jobs)
		}()

		select {
		case <-started:
		case <-firstDone:
			t.Fatalf("first FetchJobs returned before reaching fetcher (err=%v)", errs[0])
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first FetchJobs to reach fetcher")
		}

		go func() {
			defer wg.Done()
			jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
			errs[1], counts[1] = err, len(jobs)
		}()

		select {
		case <-waiting:
		case <-time.After(2 * time.Second):
			close(release)
			t.Fatal("timed out waiting for second FetchJobs to join singleflight")
		}
		close(release)
		wg.Wait()

		if errs[0] != nil || errs[1] != nil || counts[0] != 1 || counts[1] != 1 || calls.Load() != 1 {
			t.Fatalf("singleflight failed: errs=%v counts=%v calls=%d", errs, counts, calls.Load())
		}
	})

	t.Run("singleflight retries when leader context cancels", func(t *testing.T) {
		started := make(chan struct{})
		waiting := make(chan struct{})
		firstDone := make(chan struct{})
		var calls atomic.Int32
		var waitOnce sync.Once

		ctxA, cancelA := context.WithCancel(context.Background())
		defer cancelA()

		fetcher := &epStubFetcher{
			handler: func(call int, _ httpclient.Request) (*httpclient.Response, error) {
				calls.Add(1)
				if call == 1 {
					close(started)
					<-ctxA.Done()
					return nil, ctxA.Err()
				}
				return &httpclient.Response{StatusCode: http.StatusOK, Body: singleItemBody}, nil
			},
		}

		scraper := NewEmpleosPublicosScraper(EmpleosPublicosOptions{
			Fetcher:    fetcher,
			Clock:      func() time.Time { return now },
			CacheClock: func() time.Time { return now },
			Sleep:      epNoopSleep,
			Random:     func() float64 { return 0.5 },
			Location:   loc,
		})
		scraper.onSingleflightWait = func() {
			waitOnce.Do(func() { close(waiting) })
		}

		var errA, errB error
		var jobsBCount int
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer close(firstDone)
			_, errA = scraper.FetchJobs(ctxA, []string{"datos"}, "Chile", 24, nil)
		}()

		select {
		case <-started:
		case <-firstDone:
			t.Fatalf("caller A finished before reaching fetcher (err=%v)", errA)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for caller A")
		}

		go func() {
			defer wg.Done()
			jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
			errB, jobsBCount = err, len(jobs)
		}()

		select {
		case <-waiting:
		case <-time.After(2 * time.Second):
			cancelA()
			t.Fatal("timed out waiting for caller B to join singleflight")
		}
		cancelA()
		wg.Wait()

		if !errors.Is(errA, context.Canceled) {
			t.Fatalf("caller A err = %v, want context.Canceled", errA)
		}
		if errB != nil || jobsBCount != 1 || calls.Load() != 2 {
			t.Fatalf("caller B should retry and succeed: err=%v jobs=%d calls=%d", errB, jobsBCount, calls.Load())
		}
	})

	t.Run("cache hit within TTL and refresh after expiration", func(t *testing.T) {
		current := now
		var calls atomic.Int32
		fetcher := &epStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				calls.Add(1)
				return &httpclient.Response{StatusCode: http.StatusOK, Body: singleItemBody}, nil
			},
		}
		scraper := NewEmpleosPublicosScraper(EmpleosPublicosOptions{
			Fetcher:    fetcher,
			Clock:      func() time.Time { return current },
			CacheClock: func() time.Time { return current },
			Sleep:      epNoopSleep,
			Random:     func() float64 { return 0.5 },
			Location:   loc,
		})

		jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
		if err != nil || len(jobs) != 1 || calls.Load() != 1 {
			t.Fatalf("initial fetch: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
		}
		jobs, err = scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
		if err != nil || len(jobs) != 1 || calls.Load() != 1 {
			t.Fatalf("expected cache hit: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
		}
		current = current.Add(epSearchTTL + time.Second)
		jobs, err = scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
		if err != nil || len(jobs) != 1 || calls.Load() != 2 {
			t.Fatalf("expected cache miss after TTL: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
		}
	})

	t.Run("multi-keyword overlapping page 1 continues to page 2", func(t *testing.T) {
		makePage := func(startID, total int) []byte {
			items := make([]map[string]any, 0, epPageSize)
			for i := 0; i < epPageSize; i++ {
				id := startID + i
				items = append(items, map[string]any{
					"Cargo":        "Ingeniero de Sistemas",
					"Ministerio":   "Ministerio de Hacienda",
					"Región":       "Región Metropolitana de Santiago",
					"Ciudad":       "Santiago",
					"Fecha Inicio": "12/12/2026 0:00:00",
					"url":          "https://adp.serviciocivil.cl/concursos-spl/opencms/convocatoria/ADP-" + string(rune('A'+i)) + "-" + time.Duration(id).String(),
					"concurso":     "ADP-" + time.Duration(id).String(),
				})
			}
			raw, _ := json.Marshal(epSearchPage{Total: total, Data: items})
			return raw
		}

		fetcher := &epStubFetcher{
			handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
				switch {
				case req.Params["q"] == "ingeniero" && req.Params["page"] == "1":
					return &httpclient.Response{StatusCode: http.StatusOK, Body: makePage(1, 20)}, nil
				case req.Params["q"] == "sistemas" && req.Params["page"] == "1":
					return &httpclient.Response{StatusCode: http.StatusOK, Body: makePage(1, 40)}, nil
				case req.Params["q"] == "sistemas" && req.Params["page"] == "2":
					return &httpclient.Response{StatusCode: http.StatusOK, Body: makePage(101, 40)}, nil
				default:
					return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"total":40,"data":[]}`)}, nil
				}
			},
		}
		scraper := newTestEPScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"ingeniero", "sistemas"}, "Chile", 24, nil)
		if err != nil {
			t.Fatalf("FetchJobs() unexpected error: %v", err)
		}
		if len(jobs) != 40 {
			t.Fatalf("len(jobs) = %d, want 40 (page 2 of second keyword must not be skipped)", len(jobs))
		}
	})
}

func TestEmpleosPublicosErrorPaths(t *testing.T) {
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		scraper := newTestEPScraper(&epStubFetcher{}, now)
		if _, err := scraper.FetchJobs(ctx, []string{"datos"}, "Chile", 24, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("invalid maxAgeHours", func(t *testing.T) {
		scraper := newTestEPScraper(&epStubFetcher{}, now)
		for _, bad := range []float64{0, -1, math.NaN(), math.Inf(1)} {
			if _, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", bad, nil); err == nil {
				t.Errorf("FetchJobs(maxAge=%v) = nil error, want error", bad)
			}
		}
	})

	t.Run("empty keywords returns empty", func(t *testing.T) {
		fetcher := &epStubFetcher{}
		scraper := newTestEPScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"  ", ""}, "Chile", 24, nil)
		if err != nil || len(jobs) != 0 || fetcher.callCount() != 0 {
			t.Fatalf("jobs=%d err=%v calls=%d", len(jobs), err, fetcher.callCount())
		}
	})

	t.Run("non-200, invalid JSON and missing data return error and do not cache", func(t *testing.T) {
		attempt := 0
		fetcher := &epStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				attempt++
				switch attempt {
				case 1:
					return &httpclient.Response{StatusCode: http.StatusServiceUnavailable}, nil
				case 2:
					return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{invalid`)}, nil
				case 3:
					return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{}`)}, nil
				default:
					return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"total":0,"data":[]}`)}, nil
				}
			},
		}
		scraper := newTestEPScraper(fetcher, now)
		for step := 1; step <= 3; step++ {
			if _, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil); err == nil {
				t.Fatalf("attempt %d: expected error when no valid page was fetched", step)
			}
		}
		if jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil); err != nil || len(jobs) != 0 {
			t.Fatalf("attempt 4 (valid empty): jobs=%d err=%v", len(jobs), err)
		}
		if attempt != 4 {
			t.Fatalf("attempt = %d, want 4", attempt)
		}
		if jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil); err != nil || len(jobs) != 0 || attempt != 4 {
			t.Fatalf("attempt 5 (cached empty): jobs=%d err=%v attempt=%d", len(jobs), err, attempt)
		}
	})

	t.Run("partial delivery succeeds when page 1 succeeds and page 2 fails", func(t *testing.T) {
		items := make([]map[string]any, 0, epPageSize)
		for i := 0; i < epPageSize; i++ {
			items = append(items, map[string]any{
				"Cargo":        "Analista TI",
				"Ministerio":   "Ministerio de Hacienda",
				"Fecha Inicio": "12/12/2026 0:00:00",
				"url":          "https://adp.serviciocivil.cl/concursos-spl/opencms/convocatoria/P1-" + time.Duration(i).String(),
				"concurso":     "P1-" + time.Duration(i).String(),
			})
		}
		page1, _ := json.Marshal(epSearchPage{Total: 40, Data: items})

		fetcher := &epStubFetcher{
			handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
				if req.Params["page"] == "1" {
					return &httpclient.Response{StatusCode: http.StatusOK, Body: page1}, nil
				}
				return &httpclient.Response{StatusCode: http.StatusServiceUnavailable}, nil
			},
		}
		scraper := newTestEPScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
		if err != nil || len(jobs) != epPageSize {
			t.Fatalf("partial delivery: jobs=%d err=%v, want %d and nil", len(jobs), err, epPageSize)
		}
	})

	t.Run("circuit open stops immediately without BeginCycle reset", func(t *testing.T) {
		fetcher := &epStubFetcher{circuitOpen: true}
		scraper := newTestEPScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
		if err != nil || len(jobs) != 0 || fetcher.callCount() != 0 {
			t.Fatalf("circuit open: jobs=%d err=%v calls=%d", len(jobs), err, fetcher.callCount())
		}
		if !fetcher.CircuitOpen() || fetcher.beginCycles != 0 {
			t.Fatalf("FetchJobs must not reset circuit breaker: circuitOpen=%v beginCycles=%d", fetcher.CircuitOpen(), fetcher.beginCycles)
		}
		scraper.BeginCycle()
		if fetcher.CircuitOpen() || fetcher.beginCycles != 1 {
			t.Fatalf("BeginCycle must delegate to fetcher: circuitOpen=%v beginCycles=%d", fetcher.CircuitOpen(), fetcher.beginCycles)
		}
	})

	t.Run("mid-fetch cancellation propagates in search and detail fetch", func(t *testing.T) {
		ctxSearch, cancelSearch := context.WithCancel(context.Background())
		searchFetcher := &epStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				cancelSearch()
				return nil, context.Canceled
			},
		}
		if _, err := newTestEPScraper(searchFetcher, now).FetchJobs(ctxSearch, []string{"datos"}, "Chile", 24, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("search cancel err = %v, want context.Canceled", err)
		}

		ctxDetail, cancelDetail := context.WithCancel(context.Background())
		searchBody, _ := json.Marshal(epSearchPage{
			Total: 1,
			Data: []map[string]any{{
				"Cargo":        "Ingeniero TI",
				"Ministerio":   "Ministerio de Hacienda",
				"Fecha Inicio": "12/12/2026 0:00:00",
				"url":          "https://www.empleospublicos.cl/pub/convocatorias/convpostularavisoTrabajo.aspx?i=99901",
			}},
		})
		detailFetcher := &epStubFetcher{
			handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
				if req.URL == epSearchURL {
					return &httpclient.Response{StatusCode: http.StatusOK, Body: searchBody}, nil
				}
				cancelDetail()
				return nil, context.Canceled
			},
		}
		if _, err := newTestEPScraper(detailFetcher, now).FetchJobs(ctxDetail, []string{"datos"}, "Chile", 24, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("detail cancel err = %v, want context.Canceled", err)
		}
	})
}

func TestEmpleosPublicosExternalIDsAndOverlongTitle(t *testing.T) {
	first, ok1 := epRecordFromItem(map[string]any{
		"Cargo":                 "Auxiliar de Enfermería Centro Médico",
		"Institución / Entidad": "Carabineros de Chile",
		"Fecha Inicio":          "11/12/2026 0:00:00",
		"url":                   "https://postulaciones.carabineros.cl/",
	})
	second, ok2 := epRecordFromItem(map[string]any{
		"Cargo":                 "Operador de Calderas Servicios Generales",
		"Institución / Entidad": "Carabineros de Chile",
		"Fecha Inicio":          "11/12/2026 0:00:00",
		"url":                   "https://postulaciones.carabineros.cl/",
	})
	if !ok1 || !ok2 {
		t.Fatalf("expected both external records to parse: ok1=%v ok2=%v", ok1, ok2)
	}
	if first.Job.ID == second.Job.ID {
		t.Fatalf("distinct DIFUSION jobs sharing one landing URL collided on ID %q", first.Job.ID)
	}

	longCargo := "La misión del cargo es conducir y garantizar los procesos educativos de la primera infancia desde un liderazgo que promueve la construcción conjunta con el equipo educativo y las familias, impulsando la colaboración en el diseño, implementación y evaluación de experiencias pedagógicas pertinentes."
	overlong, ok3 := epRecordFromItem(map[string]any{
		"Cargo":                 longCargo,
		"Ministerio":            "Ministerio de Educación",
		"Institución / Entidad": "JUNJI",
		"Fecha Inicio":          "11/12/2026 0:00:00",
		"url":                   "https://junji.myfront.cl/oferta-de-empleo/20025/educadora/",
	})
	if !ok3 {
		t.Fatal("expected overlong JUNJI record to parse")
	}
	if !strings.HasSuffix(overlong.Job.Title, "…") || len([]rune(overlong.Job.Title)) > 185 {
		t.Errorf("unexpected trimmed title (len=%d): %q", len([]rune(overlong.Job.Title)), overlong.Job.Title)
	}
	if !strings.Contains(overlong.Job.Description, longCargo) || !strings.Contains(overlong.Job.Description, "Ministerio de Educación") {
		t.Errorf("expected full cargo text + summary in description, got: %q", overlong.Job.Description)
	}

	// External URL with ?i= must not collide with native Empleos Públicos IDs,
	// and specific external URLs keep a stable ID even if the title changes.
	extWithI, ok4 := epRecordFromItem(map[string]any{
		"Cargo":        "Analista Externo",
		"Fecha Inicio": "11/12/2026 0:00:00",
		"url":          "https://externo.gob.cl/aviso?i=145567",
	})
	extRenamed, ok5 := epRecordFromItem(map[string]any{
		"Cargo":        "Analista de Datos",
		"Fecha Inicio": "11/12/2026 0:00:00",
		"url":          "https://externo.gob.cl/aviso?i=145567",
	})
	if !ok4 || !ok5 || !strings.HasPrefix(extWithI.Job.ID, "ext-") {
		t.Errorf("external ?i= URL should use ext- hash ID, got ok4=%v ok5=%v id=%q", ok4, ok5, extWithI.Job.ID)
	}
	if extWithI.Job.ID != extRenamed.Job.ID {
		t.Errorf("specific external URL ID changed on title rename: %q != %q", extWithI.Job.ID, extRenamed.Job.ID)
	}

	// Shared listing URLs do not identify a notice by themselves: distinct
	// notices must get distinct IDs while repeating one notice stays stable.
	sharedURL := "https://postulaciones.ejemplo.gob.cl/concursos"
	sharedFirst, ok6 := epRecordFromItem(map[string]any{
		"Cargo":                 "Analista de Sistemas",
		"Institución / Entidad": "Ministerio X",
		"Fecha Inicio":          "11/12/2026 0:00:00",
		"url":                   sharedURL,
	})
	sharedSecond, ok7 := epRecordFromItem(map[string]any{
		"Cargo":                 "Encargado de Finanzas",
		"Institución / Entidad": "Ministerio X",
		"Fecha Inicio":          "11/12/2026 0:00:00",
		"url":                   sharedURL,
	})
	sharedRepeat, ok8 := epRecordFromItem(map[string]any{
		"Cargo":                 "Analista de Sistemas",
		"Institución / Entidad": "Ministerio X",
		"Fecha Inicio":          "11/12/2026 0:00:00",
		"url":                   sharedURL,
	})
	if !ok6 || !ok7 || !ok8 {
		t.Fatalf("expected shared listing records to parse: ok6=%v ok7=%v ok8=%v", ok6, ok7, ok8)
	}
	if sharedFirst.Job.ID == sharedSecond.Job.ID {
		t.Errorf("distinct notices on shared listing URL collided on ID %q", sharedFirst.Job.ID)
	}
	if sharedFirst.Job.ID != sharedRepeat.Job.ID {
		t.Errorf("same notice on shared listing URL changed ID: %q != %q", sharedFirst.Job.ID, sharedRepeat.Job.ID)
	}

	// The convocatoria identifier wins over the shared URL when present.
	withConcurso, ok9 := epRecordFromItem(map[string]any{
		"Cargo":        "Profesional",
		"Fecha Inicio": "11/12/2026 0:00:00",
		"url":          sharedURL,
		"concurso":     "ADP-42",
	})
	if !ok9 || withConcurso.Job.ID != "adp-ADP-42" {
		t.Errorf("concurso ID = %q (ok=%v), want adp-ADP-42", withConcurso.Job.ID, ok9)
	}
}

func TestEmpleosPublicosSharedListingURLKeepsDistinctNotices(t *testing.T) {
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	body, _ := json.Marshal(epSearchPage{
		Total: 2,
		Data: []map[string]any{
			{
				"Cargo":                 "Analista de Sistemas",
				"Institución / Entidad": "Ministerio X",
				"Fecha Inicio":          "12/12/2026 0:00:00",
				"url":                   "https://postulaciones.ejemplo.gob.cl/concursos",
			},
			{
				"Cargo":                 "Encargado de Finanzas",
				"Institución / Entidad": "Ministerio X",
				"Fecha Inicio":          "12/12/2026 0:00:00",
				"url":                   "https://postulaciones.ejemplo.gob.cl/concursos",
			},
		},
	})
	fetcher := &epStubFetcher{handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
		if req.URL != epSearchURL {
			t.Fatalf("unexpected fetch URL %q", req.URL)
		}
		return &httpclient.Response{StatusCode: http.StatusOK, Body: body}, nil
	}}
	jobs, err := newTestEPScraper(fetcher, now).FetchJobs(
		context.Background(), []string{"analista"}, "Chile", 24, nil,
	)
	if err != nil {
		t.Fatalf("FetchJobs() error: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("len(jobs) = %d, want 2 (shared URL notices must not collapse): %+v", len(jobs), jobs)
	}
	if jobs[0].ID == jobs[1].ID {
		t.Fatalf("shared listing URL produced duplicate IDs: %q", jobs[0].ID)
	}
}

func TestEmpleosPublicosCandidateSetDisambiguatesCollidingIDs(t *testing.T) {
	set := newEPCandidateSet()
	first := epRecord{
		Job:           job.Job{ID: "same", Title: "Analista", Company: "Ministerio X", URL: "https://x.gob.cl/concursos"},
		PublishedDate: "2026-12-12",
	}
	second := epRecord{
		Job:           job.Job{ID: "same", Title: "Encargado", Company: "Ministerio X", URL: "https://x.gob.cl/concursos"},
		PublishedDate: "2026-12-12",
	}
	firstID := set.add(first)
	secondID := set.add(second)
	if firstID != "same" {
		t.Fatalf("first ID = %q, want same", firstID)
	}
	if secondID == firstID {
		t.Fatalf("colliding notices kept the same ID %q", secondID)
	}
	if repeated := set.add(second); repeated != secondID {
		t.Fatalf("repeat ID = %q, want %q", repeated, secondID)
	}
	if len(set.Records) != 2 || len(set.Order) != 2 {
		t.Fatalf("records=%d order=%d, want 2 and 2", len(set.Records), len(set.Order))
	}
}

func TestEmpleosPublicosSharedDetailBudgetAndCircuitError(t *testing.T) {
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)

	t.Run("detail budget is shared across locations within a single cycle", func(t *testing.T) {
		makeSearch := func(prefix int) []byte {
			items := make([]map[string]any, 0, epPageSize)
			for i := 0; i < epPageSize; i++ {
				id := prefix*100 + i + 1
				items = append(items, map[string]any{
					"Cargo":        "Profesional TI",
					"Ministerio":   "Ministerio de Hacienda",
					"Fecha Inicio": "12/12/2026 0:00:00",
					"url":          "https://www.empleospublicos.cl/pub/convocatorias/convpostularavisoTrabajo.aspx?i=" + time.Duration(id).String(),
				})
			}
			raw, _ := json.Marshal(epSearchPage{Total: epPageSize, Data: items})
			return raw
		}

		var detailCalls atomic.Int32
		fetcher := &epStubFetcher{
			handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
				if req.URL == epSearchURL {
					switch {
					case req.Params["q"] == "redes":
						return &httpclient.Response{StatusCode: http.StatusOK, Body: makeSearch(3)}, nil
					case req.Params["region"] == "Región de Valparaíso":
						return &httpclient.Response{StatusCode: http.StatusOK, Body: makeSearch(2)}, nil
					default:
						return &httpclient.Response{StatusCode: http.StatusOK, Body: makeSearch(1)}, nil
					}
				}
				detailCalls.Add(1)
				return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`<html><body><div class="detail-template__subsection"><h3>Objetivo</h3><p>Texto.</p></div></body></html>`)}, nil
			},
		}
		scraper := newTestEPScraper(fetcher, now)
		scraper.BeginCycle()

		jobs1, err1 := scraper.FetchJobs(context.Background(), []string{"ti"}, "Santiago, Chile", 24, nil)
		jobs2, err2 := scraper.FetchJobs(context.Background(), []string{"ti"}, "Valparaíso, Chile", 24, nil)
		if err1 != nil || err2 != nil {
			t.Fatalf("FetchJobs errors: err1=%v err2=%v", err1, err2)
		}
		if len(jobs1) != epPageSize || len(jobs2) != epPageSize {
			t.Fatalf("expected all notices returned even after budget exhausted: got %d and %d", len(jobs1), len(jobs2))
		}
		if got := int(detailCalls.Load()); got != epMaxDetails {
			t.Fatalf("detail calls across cycle = %d, want %d", got, epMaxDetails)
		}

		// BeginCycle resets the detail budget for the next cycle.
		scraper.BeginCycle()
		if _, err := scraper.FetchJobs(context.Background(), []string{"redes"}, "Chile", 24, nil); err != nil {
			t.Fatalf("next cycle FetchJobs error: %v", err)
		}
		if got := int(detailCalls.Load()); got <= epMaxDetails {
			t.Fatalf("expected BeginCycle to reset detail budget, total detail calls = %d", got)
		}
	})

	t.Run("circuit opened mid-search propagates firstErr when no pages succeeded", func(t *testing.T) {
		fetcher := &epStubFetcher{}
		fetcher.handler = func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
			fetcher.mu.Lock()
			fetcher.circuitOpen = true
			fetcher.mu.Unlock()
			return nil, errors.New("connection refused")
		}
		scraper := newTestEPScraper(fetcher, now)
		if _, err := scraper.FetchJobs(context.Background(), []string{"python", "golang"}, "Chile", 24, nil); err == nil {
			t.Fatal("expected firstErr when circuit opens after first keyword fails with 0 valid pages")
		}
	})
}

func TestEmpleosPublicosDetailDescriptionSeparatesBlocksAndStripsScripts(t *testing.T) {
	raw := `<div class="detail-template__subsection"><h3>Objetivo del cargo</h3><ul><li>Gestionar proyectos</li><li>Coordinar equipos</li></ul><p>Soporte<br/>Continuo</p><script>alert(1)</script><style>.x{}</style></div>`
	got := epParseDetailDescription(raw)
	want := "Gestionar proyectos\nCoordinar equipos\nSoporte\nContinuo"
	if got != want {
		t.Errorf("epParseDetailDescription() = %q, want %q", got, want)
	}
}
