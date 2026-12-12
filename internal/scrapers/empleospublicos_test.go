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
	"github.com/NikoMalek/job-sniper-discord-bot/internal/locations"
)

type epStubFetcher struct {
	mu          sync.Mutex
	calls       []httpclient.Request
	circuitOpen bool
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

func (f *epStubFetcher) BeginCycle() {}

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
	current := now
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	fetcher := &epStubFetcher{
		handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			body, _ := json.Marshal(epSearchPage{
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
			return &httpclient.Response{StatusCode: http.StatusOK, Body: body}, nil
		},
	}

	loc := time.FixedZone("America/Santiago", -3*60*60)
	scraper := NewEmpleosPublicosScraper(EmpleosPublicosOptions{
		Fetcher:    fetcher,
		Clock:      func() time.Time { return current },
		CacheClock: func() time.Time { return current },
		Sleep:      epNoopSleep,
		Random:     func() float64 { return 0.5 },
		Location:   loc,
	})

	var wg sync.WaitGroup
	wg.Add(2)
	errs := make([]error, 2)
	counts := make([]int, 2)
	go func() {
		defer wg.Done()
		jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
		errs[0], counts[0] = err, len(jobs)
	}()
	<-started
	go func() {
		defer wg.Done()
		jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
		errs[1], counts[1] = err, len(jobs)
	}()
	time.Sleep(10 * time.Millisecond)
	close(release)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil || counts[0] != 1 || counts[1] != 1 || calls.Load() != 1 {
		t.Fatalf("singleflight failed: errs=%v counts=%v calls=%d", errs, counts, calls.Load())
	}

	// Cache hit within TTL.
	jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
	if err != nil || len(jobs) != 1 || calls.Load() != 1 {
		t.Fatalf("expected cache hit: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
	}

	// Cache expires after TTL.
	current = current.Add(epSearchTTL + time.Second)
	jobs, err = scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
	if err != nil || len(jobs) != 1 || calls.Load() != 2 {
		t.Fatalf("expected cache miss after TTL: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
	}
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

	t.Run("non-200 and invalid JSON do not cache", func(t *testing.T) {
		attempt := 0
		fetcher := &epStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				attempt++
				if attempt == 1 {
					return &httpclient.Response{StatusCode: http.StatusServiceUnavailable}, nil
				}
				return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{invalid`)}, nil
			},
		}
		scraper := newTestEPScraper(fetcher, now)
		if jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil); err != nil || len(jobs) != 0 {
			t.Fatalf("first call: jobs=%d err=%v", len(jobs), err)
		}
		if jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil); err != nil || len(jobs) != 0 || attempt != 2 {
			t.Fatalf("second call should retry: jobs=%d err=%v attempt=%d", len(jobs), err, attempt)
		}
	})

	t.Run("circuit open stops immediately", func(t *testing.T) {
		fetcher := &epStubFetcher{circuitOpen: true}
		scraper := newTestEPScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"datos"}, "Chile", 24, nil)
		if err != nil || len(jobs) != 0 || fetcher.callCount() != 0 {
			t.Fatalf("circuit open: jobs=%d err=%v calls=%d", len(jobs), err, fetcher.callCount())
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
}
