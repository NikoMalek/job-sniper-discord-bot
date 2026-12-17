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

type bneStubFetcher struct {
	mu          sync.Mutex
	calls       []httpclient.Request
	circuitOpen bool
	handler     func(call int, req httpclient.Request) (*httpclient.Response, error)
}

func (f *bneStubFetcher) Fetch(_ context.Context, req httpclient.Request) (*httpclient.Response, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	call := len(f.calls)
	handler := f.handler
	f.mu.Unlock()
	if handler == nil {
		return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"content":[],"last":true}`)}, nil
	}
	return handler(call, req)
}

func (f *bneStubFetcher) BeginCycle() {}

func (f *bneStubFetcher) CircuitOpen() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.circuitOpen
}

func (f *bneStubFetcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *bneStubFetcher) callAt(index int) httpclient.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[index]
}

func bneNoopSleep(_ context.Context, _ time.Duration) error { return nil }

func newTestBNEScraper(fetcher httpclient.Fetcher, now time.Time) *BNEScraper {
	loc := time.FixedZone("America/Santiago", -3*60*60)
	return NewBNEScraper(BNEOptions{
		Fetcher:    fetcher,
		Clock:      func() time.Time { return now },
		CacheClock: func() time.Time { return now },
		Sleep:      bneNoopSleep,
		Random:     func() float64 { return 0.5 },
		Location:   loc,
	})
}

func TestBNEScraperPlan(t *testing.T) {
	scraper := newTestBNEScraper(&bneStubFetcher{}, time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC))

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
			wantNoteSubstr: "solo puede buscar ofertas en Chile",
		},
		{
			name:           "remote global",
			input:          "Remoto",
			wantSupported:  true,
			wantLocation:   "Chile",
			wantNoteSubstr: "solo puede buscar ofertas en Chile",
		},
		{
			name:           "remote chile",
			input:          "Remoto, Chile",
			wantSupported:  true,
			wantLocation:   "Chile",
			wantNoteSubstr: "BNE no tiene filtro remoto",
		},
		{
			name:           "country chile",
			input:          "Chile",
			wantSupported:  true,
			wantLocation:   "Chile",
			wantNoteSubstr: "fecha de publicación (sin hora)",
		},
		{
			name:           "city mapped to region",
			input:          "Santiago, Chile",
			wantSupported:  true,
			wantLocation:   "Región Metropolitana de Santiago, Chile",
			wantNoteSubstr: "BNE filtra por región",
		},
		{
			name:           "commune alias mapped to valparaiso",
			input:          "Viña del Mar, Chile",
			wantSupported:  true,
			wantLocation:   "Valparaíso, Chile",
			wantNoteSubstr: "BNE filtra por región",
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

func TestBNEScraperFetchJobsParsesFiltersAndNormalizes(t *testing.T) {
	// 2026-12-10 15:00 America/Santiago (-03:00) == 2026-12-10 18:00 UTC.
	// With maxAgeHours=24, cutoffDate is 2026-12-09.
	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
	payload := `{
		"content": [
			{
				"id": 1608119,
				"codigoOferta": "2026-171001",
				"nombrePuesto": "  Desarrollador   Go  ",
				"descripcion": "Buscamos backend Go.\r\nExperiencia en APIs.",
				"fechaPublicacion": "2026-12-10",
				"empresario": {
					"nombreComercial": "  Acme Chile SpA ",
					"logotipo": "/9j/4AAQSkZJRgABAQAAAQABAAD/base64noturl"
				},
				"region": {"id": 378, "nombre": "Metropolitana"},
				"comuna": {"id": 13101, "nombre": "Providencia"}
			},
			{
				"id": 1608120,
				"nombrePuesto": "Ingeniero de Datos",
				"descripcion": "Pipeline y SQL.",
				"fechaPublicacion": "2026-12-09",
				"empresario": {
					"nombreComercial": "",
					"logotipo": "https://cdn.example.cl/logo.png"
				},
				"region": {"id": 385, "nombre": "Aysén"},
				"comuna": {"id": 1338, "nombre": "Aysén"}
			},
			{
				"id": 1608121,
				"nombrePuesto": "Oferta Antigua",
				"descripcion": "No debe pasar el filtro de fecha.",
				"fechaPublicacion": "2026-12-08",
				"empresario": {"nombreComercial": "Old Corp"},
				"region": {"id": 378, "nombre": "Metropolitana"},
				"comuna": {"id": 13101, "nombre": "Santiago"}
			},
			{
				"id": 1608122,
				"nombrePuesto": "Ya Notificada",
				"descripcion": "Debe omitirse por knownJobIDs.",
				"fechaPublicacion": "2026-12-10",
				"empresario": {"nombreComercial": "Known Corp"}
			},
			{
				"id": 0,
				"nombrePuesto": "Sin ID"
			}
		],
		"totalElements": 5,
		"totalPages": 1,
		"last": true
	}`

	fetcher := &bneStubFetcher{
		handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
			return &httpclient.Response{
				StatusCode: http.StatusOK,
				Body:       []byte(payload),
			}, nil
		},
	}
	scraper := newTestBNEScraper(fetcher, now)

	jobs, err := scraper.FetchJobs(
		context.Background(),
		[]string{"golang"},
		"Región Metropolitana de Santiago, Chile",
		24,
		map[string]struct{}{"1608122": {}},
	)
	if err != nil {
		t.Fatalf("FetchJobs() unexpected error: %v", err)
	}
	if fetcher.callCount() != 1 {
		t.Fatalf("HTTP calls = %d, want 1", fetcher.callCount())
	}

	req := fetcher.callAt(0)
	if req.Method != http.MethodPost {
		t.Errorf("request Method = %q, want POST", req.Method)
	}
	if req.URL != bneSearchURL {
		t.Errorf("request URL = %q, want %q", req.URL, bneSearchURL)
	}
	if req.Params["page"] != "0" || req.Params["size"] != "20" {
		t.Errorf("request Params = %v, want page=0 size=20", req.Params)
	}
	if req.Headers["Content-Type"] != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", req.Headers["Content-Type"])
	}
	var body bneSearchRequest
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatalf("unmarshal request body: %v", err)
	}
	if body.TextoBusqueda != "golang" {
		t.Errorf("body.TextoBusqueda = %q, want golang", body.TextoBusqueda)
	}
	if len(body.IDsRegion) != 1 || body.IDsRegion[0] != 378 {
		t.Errorf("body.IDsRegion = %v, want [378]", body.IDsRegion)
	}
	if body.FechaPublicacion != "2026-12-09" {
		t.Errorf("body.FechaPublicacion = %q, want 2026-12-09", body.FechaPublicacion)
	}

	if len(jobs) != 2 {
		t.Fatalf("len(jobs) = %d, want 2: %+v", len(jobs), jobs)
	}

	first := jobs[0]
	if first.ID != "1608119" || first.Title != "Desarrollador Go" || first.Company != "Acme Chile SpA" {
		t.Errorf("unexpected first job: %+v", first)
	}
	if first.Location != "Providencia, Metropolitana" {
		t.Errorf("first.Location = %q, want Providencia, Metropolitana", first.Location)
	}
	if first.URL != "https://www.bne.cl/ofertas/1608119" {
		t.Errorf("first.URL = %q", first.URL)
	}
	if first.Source != BNESource {
		t.Errorf("first.Source = %q, want %q", first.Source, BNESource)
	}
	if first.PublishedAt != "10 dic 2026" || first.PublishedAtDatetime != nil {
		t.Errorf("first published = (%q, %v), want (10 dic 2026, nil)", first.PublishedAt, first.PublishedAtDatetime)
	}
	if first.CompanyLogoURL != "" {
		t.Errorf("base64 logo should be ignored, got %q", first.CompanyLogoURL)
	}
	if first.Description != "Buscamos backend Go.\nExperiencia en APIs." {
		t.Errorf("first.Description = %q", first.Description)
	}

	second := jobs[1]
	if second.Company != "No especificada" {
		t.Errorf("second.Company = %q, want No especificada", second.Company)
	}
	if second.Location != "Aysén" {
		t.Errorf("duplicate comuna/region should collapse: got %q, want Aysén", second.Location)
	}
	if second.CompanyLogoURL != "https://cdn.example.cl/logo.png" {
		t.Errorf("second.CompanyLogoURL = %q, want https URL", second.CompanyLogoURL)
	}
	if second.PublishedAt != "9 dic 2026" {
		t.Errorf("second.PublishedAt = %q, want 9 dic 2026", second.PublishedAt)
	}
}

func TestBNEScraperPaginationAndMaxPages(t *testing.T) {
	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
	fetcher := &bneStubFetcher{
		handler: func(call int, _ httpclient.Request) (*httpclient.Response, error) {
			items := make([]bneOfferItem, 0, bnePageSize)
			for i := 0; i < bnePageSize; i++ {
				items = append(items, bneOfferItem{
					ID:               int64(call*100 + i + 1),
					NombrePuesto:     "Desarrollador Backend",
					FechaPublicacion: "2026-12-10",
				})
			}
			raw, _ := json.Marshal(bneSearchPage{
				Content:       items,
				TotalElements: 200,
				TotalPages:    10,
				Last:          false,
			})
			return &httpclient.Response{StatusCode: http.StatusOK, Body: raw}, nil
		},
	}

	scraper := newTestBNEScraper(fetcher, now)
	jobs, err := scraper.FetchJobs(context.Background(), []string{"backend"}, "Chile", 24, nil)
	if err != nil {
		t.Fatalf("FetchJobs() unexpected error: %v", err)
	}
	if fetcher.callCount() != bneMaxPages {
		t.Fatalf("HTTP calls = %d, want %d (bneMaxPages)", fetcher.callCount(), bneMaxPages)
	}
	if len(jobs) != bneMaxPages*bnePageSize {
		t.Fatalf("len(jobs) = %d, want %d", len(jobs), bneMaxPages*bnePageSize)
	}
	// Verify "Chile" omits idsRegion from JSON body.
	var body map[string]any
	if err := json.Unmarshal(fetcher.callAt(0).Body, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if _, exists := body["idsRegion"]; exists {
		t.Errorf("Chile search should omit idsRegion, got %v", body["idsRegion"])
	}
}

func TestBNEScraperCachingAndSingleflight(t *testing.T) {
	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
	current := now
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	fetcher := &bneStubFetcher{
		handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			return &httpclient.Response{
				StatusCode: http.StatusOK,
				Body:       []byte(`{"content":[{"id":999,"nombrePuesto":"DevOps","fechaPublicacion":"2026-12-10"}],"last":true}`),
			}, nil
		},
	}

	scraper := NewBNEScraper(BNEOptions{
		Fetcher:    fetcher,
		Clock:      func() time.Time { return current },
		CacheClock: func() time.Time { return current },
		Sleep:      bneNoopSleep,
		Random:     func() float64 { return 0.5 },
	})

	var wg sync.WaitGroup
	wg.Add(2)
	errs := make([]error, 2)
	counts := make([]int, 2)

	go func() {
		defer wg.Done()
		jobs, err := scraper.FetchJobs(context.Background(), []string{"devops"}, "Santiago, Chile", 24, nil)
		errs[0], counts[0] = err, len(jobs)
	}()
	<-started
	go func() {
		defer wg.Done()
		jobs, err := scraper.FetchJobs(context.Background(), []string{"devops"}, "Santiago, Chile", 24, nil)
		errs[1], counts[1] = err, len(jobs)
	}()
	time.Sleep(10 * time.Millisecond)
	close(release)
	wg.Wait()

	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if counts[0] != 1 || counts[1] != 1 {
		t.Fatalf("unexpected counts: %v", counts)
	}
	if calls.Load() != 1 {
		t.Fatalf("singleflight calls = %d, want 1", calls.Load())
	}

	// Cache hit within TTL.
	jobs, err := scraper.FetchJobs(context.Background(), []string{"devops"}, "Santiago, Chile", 24, nil)
	if err != nil || len(jobs) != 1 || calls.Load() != 1 {
		t.Fatalf("expected cache hit: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
	}

	// Cache expires after TTL.
	current = current.Add(bneSearchTTL + time.Second)
	jobs, err = scraper.FetchJobs(context.Background(), []string{"devops"}, "Santiago, Chile", 24, nil)
	if err != nil || len(jobs) != 1 || calls.Load() != 2 {
		t.Fatalf("expected cache miss after TTL: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
	}
}

func TestBNEScraperErrorPaths(t *testing.T) {
	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		scraper := newTestBNEScraper(&bneStubFetcher{}, now)
		if _, err := scraper.FetchJobs(ctx, []string{"python"}, "Chile", 24, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("canceled context mid-fetch propagates error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		fetcher := &bneStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				cancel()
				return nil, context.Canceled
			},
		}
		scraper := newTestBNEScraper(fetcher, now)
		if _, err := scraper.FetchJobs(ctx, []string{"python"}, "Chile", 24, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("mid-fetch cancel err = %v, want context.Canceled", err)
		}
	})

	t.Run("invalid maxAgeHours", func(t *testing.T) {
		scraper := newTestBNEScraper(&bneStubFetcher{}, now)
		for _, bad := range []float64{0, -1, math.NaN(), math.Inf(1)} {
			if _, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", bad, nil); err == nil {
				t.Errorf("FetchJobs(maxAge=%v) = nil error, want error", bad)
			}
		}
	})

	t.Run("empty keywords returns empty", func(t *testing.T) {
		fetcher := &bneStubFetcher{}
		scraper := newTestBNEScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"  ", ""}, "Chile", 24, nil)
		if err != nil || len(jobs) != 0 || fetcher.callCount() != 0 {
			t.Fatalf("jobs=%d err=%v calls=%d", len(jobs), err, fetcher.callCount())
		}
	})

	t.Run("non-200 status and malformed JSON do not cache", func(t *testing.T) {
		attempt := 0
		fetcher := &bneStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				attempt++
				if attempt == 1 {
					return &httpclient.Response{StatusCode: http.StatusServiceUnavailable}, nil
				}
				return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{invalid`)}, nil
			},
		}
		scraper := newTestBNEScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil)
		if err != nil || len(jobs) != 0 {
			t.Fatalf("first call: jobs=%d err=%v", len(jobs), err)
		}
		jobs, err = scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil)
		if err != nil || len(jobs) != 0 || attempt != 2 {
			t.Fatalf("second call should retry uncached: jobs=%d err=%v attempt=%d", len(jobs), err, attempt)
		}
	})

	t.Run("circuit open stops immediately", func(t *testing.T) {
		fetcher := &bneStubFetcher{circuitOpen: true}
		scraper := newTestBNEScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil)
		if err != nil || len(jobs) != 0 || fetcher.callCount() != 0 {
			t.Fatalf("circuit open: jobs=%d err=%v calls=%d", len(jobs), err, fetcher.callCount())
		}
	})
}

func TestBNEScraperSecondKeywordPaginatesOnGlobalOverlap(t *testing.T) {
	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)

	sharedItems := make([]bneOfferItem, bnePageSize)
	for i := 0; i < bnePageSize; i++ {
		sharedItems[i] = bneOfferItem{
			ID:               int64(1000 + i),
			NombrePuesto:     "Shared Role",
			Empresario:       &bneEmpresario{NombreComercial: "Acme"},
			FechaPublicacion: "2026-12-10",
		}
	}
	page1Shared, _ := json.Marshal(bneSearchPage{
		Content:       sharedItems,
		TotalElements: bnePageSize,
		TotalPages:    1,
		Last:          true,
	})
	page1Overlap, _ := json.Marshal(bneSearchPage{
		Content:       sharedItems,
		TotalElements: bnePageSize + 1,
		TotalPages:    2,
		Last:          false,
	})
	page2Unique, _ := json.Marshal(bneSearchPage{
		Content: []bneOfferItem{{
			ID:               9999,
			NombrePuesto:     "Backend Only Page 2",
			Empresario:       &bneEmpresario{NombreComercial: "Beta"},
			FechaPublicacion: "2026-12-10",
		}},
		TotalElements: bnePageSize + 1,
		TotalPages:    2,
		Last:          true,
	})

	fetcher := &bneStubFetcher{
		handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
			var body bneSearchRequest
			_ = json.Unmarshal(req.Body, &body)
			switch {
			case body.TextoBusqueda == "python":
				return &httpclient.Response{StatusCode: http.StatusOK, Body: page1Shared}, nil
			case body.TextoBusqueda == "backend" && req.Params["page"] == "0":
				return &httpclient.Response{StatusCode: http.StatusOK, Body: page1Overlap}, nil
			case body.TextoBusqueda == "backend" && req.Params["page"] == "1":
				return &httpclient.Response{StatusCode: http.StatusOK, Body: page2Unique}, nil
			default:
				return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"content":[],"last":true}`)}, nil
			}
		},
	}

	scraper := newTestBNEScraper(fetcher, now)
	jobs, err := scraper.FetchJobs(context.Background(), []string{"python", "backend"}, "Chile", 24, nil)
	if err != nil {
		t.Fatalf("FetchJobs() error = %v", err)
	}
	if fetcher.callCount() != 3 {
		t.Fatalf("HTTP calls = %d, want 3 (python p0, backend p0, backend p1)", fetcher.callCount())
	}
	if len(jobs) != bnePageSize+1 {
		t.Fatalf("len(jobs) = %d, want %d", len(jobs), bnePageSize+1)
	}
	foundUnique := false
	for _, j := range jobs {
		if j.ID == "9999" {
			foundUnique = true
			break
		}
	}
	if !foundUnique {
		t.Fatal("expected unique job 9999 from second keyword page 2")
	}
}
