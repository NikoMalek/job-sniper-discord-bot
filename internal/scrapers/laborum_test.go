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

type laborumStubFetcher struct {
	mu          sync.Mutex
	calls       []httpclient.Request
	circuitOpen bool
	beginCycles int
	handler     func(call int, req httpclient.Request) (*httpclient.Response, error)
}

func (f *laborumStubFetcher) Fetch(_ context.Context, req httpclient.Request) (*httpclient.Response, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	call := len(f.calls)
	handler := f.handler
	f.mu.Unlock()
	if handler == nil {
		return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"content":[],"total":0}`)}, nil
	}
	return handler(call, req)
}

func (f *laborumStubFetcher) BeginCycle() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.beginCycles++
	f.circuitOpen = false
}

func (f *laborumStubFetcher) CircuitOpen() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.circuitOpen
}

func (f *laborumStubFetcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *laborumStubFetcher) callAt(index int) httpclient.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[index]
}

func laborumNoopSleep(_ context.Context, _ time.Duration) error { return nil }

func newTestLaborumScraper(fetcher httpclient.Fetcher, now time.Time) *LaborumScraper {
	loc := time.FixedZone("America/Santiago", -3*60*60)
	return NewLaborumScraper(LaborumOptions{
		Fetcher:    fetcher,
		Clock:      func() time.Time { return now },
		CacheClock: func() time.Time { return now },
		Sleep:      laborumNoopSleep,
		Random:     func() float64 { return 0.5 },
		Location:   loc,
	})
}

func TestLaborumScraperPlan(t *testing.T) {
	scraper := newTestLaborumScraper(&laborumStubFetcher{}, time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC))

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
			wantLocation:   "Remoto, Chile",
			wantNoteSubstr: "ofertas remotas en Chile",
		},
		{
			name:          "remote chile",
			input:         "Remoto, Chile",
			wantSupported: true,
			wantLocation:  "Remoto, Chile",
		},
		{
			name:          "country chile",
			input:         "Chile",
			wantSupported: true,
			wantLocation:  "Chile",
		},
		{
			name:           "city mapped to region",
			input:          "Santiago, Chile",
			wantSupported:  true,
			wantLocation:   "Región Metropolitana de Santiago, Chile",
			wantNoteSubstr: "Laborum filtra por región",
		},
		{
			name:           "commune alias mapped to valparaiso",
			input:          "Viña del Mar, Chile",
			wantSupported:  true,
			wantLocation:   "Valparaíso, Chile",
			wantNoteSubstr: "Laborum filtra por región",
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

func TestLaborumScraperFetchJobsParsesFiltersAndNormalizes(t *testing.T) {
	// 2026-12-12 12:00 America/Santiago (-03:00) == 2026-12-12 15:00 UTC.
	// With maxAgeHours=24, cutoff is 2026-12-11 12:00 Chile time.
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	payload := `{
		"number": 0,
		"size": 20,
		"total": 4,
		"content": [
			{
				"id": 1118697331,
				"titulo": "  Desarrollador(a)  Python  ",
				"detalle": "Buscamos backend Python &amp; Go.<br/>Remoto Chile.",
				"empresa": "  KIBERNUM S.A. ",
				"confidencial": false,
				"logoURL": "https://imgbum.jobscdn.com/portal/logo.jpg",
				"fechaHoraPublicacion": "12-12-2026 10:30:00",
				"fechaPublicacion": "12-12-2026",
				"localizacion": "Providencia, Región Metropolitana",
				"modalidadTrabajo": "Remoto"
			},
			{
				"id": 1118697332,
				"titulo": "Ingeniero DevOps",
				"detalle": "AWS y Terraform.",
				"empresa": "",
				"confidencial": true,
				"logoURL": "",
				"fechaHoraPublicacion": "11-12-2026 15:00:00",
				"fechaPublicacion": "11-12-2026",
				"localizacion": "Las Condes, Región Metropolitana",
				"modalidadTrabajo": "Híbrido"
			},
			{
				"id": 1118697333,
				"titulo": "Oferta Antigua",
				"detalle": "Fuera de rango.",
				"empresa": "Old Corp",
				"fechaHoraPublicacion": "11-12-2026 09:00:00",
				"fechaPublicacion": "11-12-2026",
				"localizacion": "Santiago",
				"modalidadTrabajo": "Presencial"
			},
			{
				"id": 1118697334,
				"titulo": "Ya Notificada",
				"detalle": "Debe omitirse por knownJobIDs.",
				"empresa": "Known Corp",
				"fechaHoraPublicacion": "12-12-2026 11:00:00",
				"fechaPublicacion": "12-12-2026",
				"localizacion": "Santiago"
			}
		]
	}`

	fetcher := &laborumStubFetcher{
		handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
			return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(payload)}, nil
		},
	}
	scraper := newTestLaborumScraper(fetcher, now)

	jobs, err := scraper.FetchJobs(
		context.Background(),
		[]string{"python"},
		"Región Metropolitana de Santiago, Chile",
		24,
		map[string]struct{}{"1118697334": {}},
	)
	if err != nil {
		t.Fatalf("FetchJobs() unexpected error: %v", err)
	}
	if fetcher.callCount() != 1 {
		t.Fatalf("HTTP calls = %d, want 1", fetcher.callCount())
	}

	req := fetcher.callAt(0)
	if req.Method != http.MethodPost {
		t.Errorf("Method = %q, want POST", req.Method)
	}
	if req.URL != laborumSearchURL {
		t.Errorf("URL = %q, want %q", req.URL, laborumSearchURL)
	}
	if req.Headers["x-site-id"] != laborumSiteID {
		t.Errorf("x-site-id = %q, want %q", req.Headers["x-site-id"], laborumSiteID)
	}
	if req.Headers["x-pre-session-token"] == "" {
		t.Error("expected non-empty x-pre-session-token header")
	}
	if req.Params["sort"] != "RECIENTES" || req.Params["page"] != "0" || req.Params["pageSize"] != "20" {
		t.Errorf("unexpected params: %v", req.Params)
	}

	var body laborumSearchRequest
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if body.Query != "python" {
		t.Errorf("body.Query = %q, want python", body.Query)
	}
	hasDate, hasRegion := false, false
	for _, f := range body.Filtros {
		if f.ID == "dias_fecha_publicacion" && f.Value == "publicacion-menor-a-2-dias" {
			hasDate = true
		}
		if f.ID == "provincia" && f.Value == "chile|region-metropolitana" {
			hasRegion = true
		}
	}
	if !hasDate || !hasRegion {
		t.Errorf("unexpected filters: %+v", body.Filtros)
	}

	if len(jobs) != 2 {
		t.Fatalf("len(jobs) = %d, want 2: %+v", len(jobs), jobs)
	}

	first := jobs[0]
	if first.ID != "1118697331" || first.Title != "Desarrollador(a) Python" || first.Company != "KIBERNUM S.A." {
		t.Errorf("unexpected first job: %+v", first)
	}
	if first.Location != "Providencia, Región Metropolitana (Remoto)" {
		t.Errorf("first.Location = %q", first.Location)
	}
	if first.URL != "https://www.laborum.cl/empleos/desarrollador-a-python-1118697331.html" {
		t.Errorf("first.URL = %q", first.URL)
	}
	if first.Source != LaborumSource {
		t.Errorf("first.Source = %q, want %q", first.Source, LaborumSource)
	}
	if first.PublishedAt != "12 dic 2026, 10:30" || first.PublishedAtDatetime == nil {
		t.Errorf("first published = (%q, %v)", first.PublishedAt, first.PublishedAtDatetime)
	}
	if first.CompanyLogoURL != "https://imgbum.jobscdn.com/portal/logo.jpg" {
		t.Errorf("first.CompanyLogoURL = %q", first.CompanyLogoURL)
	}
	if first.Description != "Buscamos backend Python & Go.\nRemoto Chile." {
		t.Errorf("first.Description = %q, want separated lines", first.Description)
	}

	second := jobs[1]
	if second.Company != "Confidencial" {
		t.Errorf("second.Company = %q, want Confidencial", second.Company)
	}
	if second.Location != "Las Condes, Región Metropolitana" {
		t.Errorf("second.Location = %q", second.Location)
	}
}

func TestLaborumScraperRemoteFilterAndPaginationLimit(t *testing.T) {
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	fetcher := &laborumStubFetcher{
		handler: func(call int, _ httpclient.Request) (*httpclient.Response, error) {
			items := make([]laborumOfferItem, 0, laborumPageSize)
			for i := 0; i < laborumPageSize; i++ {
				items = append(items, laborumOfferItem{
					ID:                   int64(call*100 + i + 1),
					Titulo:               "Backend Go",
					Detalle:              "Remoto",
					Empresa:              "Acme",
					FechaHoraPublicacion: "12-12-2026 11:00:00",
					Localizacion:         "Santiago",
					ModalidadTrabajo:     "Remoto",
				})
			}
			raw, _ := json.Marshal(laborumSearchPage{
				Number:  call - 1,
				Size:    laborumPageSize,
				Total:   200,
				Content: items,
			})
			return &httpclient.Response{StatusCode: http.StatusOK, Body: raw}, nil
		},
	}

	scraper := newTestLaborumScraper(fetcher, now)
	jobs, err := scraper.FetchJobs(context.Background(), []string{"golang"}, "Remoto, Chile", 24, nil)
	if err != nil {
		t.Fatalf("FetchJobs() unexpected error: %v", err)
	}
	if fetcher.callCount() != laborumMaxPages {
		t.Fatalf("HTTP calls = %d, want %d", fetcher.callCount(), laborumMaxPages)
	}
	if len(jobs) != laborumMaxPages*laborumPageSize {
		t.Fatalf("len(jobs) = %d, want %d", len(jobs), laborumMaxPages*laborumPageSize)
	}

	var body laborumSearchRequest
	if err := json.Unmarshal(fetcher.callAt(0).Body, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	foundRemote := false
	for _, f := range body.Filtros {
		if f.ID == "modalidad_trabajo" && f.Value == "remoto" {
			foundRemote = true
		}
		if f.ID == "provincia" {
			t.Errorf("Remoto, Chile should not send provincia filter, got %+v", f)
		}
	}
	if !foundRemote {
		t.Errorf("expected modalidad_trabajo=remoto in filters: %+v", body.Filtros)
	}
}

func TestLaborumScraperCachingAndSingleflight(t *testing.T) {
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	loc := time.FixedZone("America/Santiago", -3*60*60)

	t.Run("singleflight deduplicates concurrent callers", func(t *testing.T) {
		started := make(chan struct{})
		waiting := make(chan struct{})
		release := make(chan struct{})
		firstDone := make(chan struct{})
		var calls atomic.Int32
		var waitOnce sync.Once

		fetcher := &laborumStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				if calls.Add(1) == 1 {
					close(started)
					<-release
				}
				return &httpclient.Response{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"total":1,"content":[{"id":999,"titulo":"DevOps","fechaHoraPublicacion":"12-12-2026 11:00:00"}]}`),
				}, nil
			},
		}

		scraper := NewLaborumScraper(LaborumOptions{
			Fetcher:    fetcher,
			Clock:      func() time.Time { return now },
			CacheClock: func() time.Time { return now },
			Sleep:      laborumNoopSleep,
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
			jobs, err := scraper.FetchJobs(context.Background(), []string{"devops"}, "Santiago, Chile", 24, nil)
			errs[0], counts[0] = err, len(jobs)
		}()

		select {
		case <-started:
		case <-firstDone:
			t.Fatalf("first FetchJobs returned before invoking fetcher (err=%v)", errs[0])
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first FetchJobs to reach fetcher")
		}

		go func() {
			defer wg.Done()
			jobs, err := scraper.FetchJobs(context.Background(), []string{"devops"}, "Santiago, Chile", 24, nil)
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

		fetcher := &laborumStubFetcher{
			handler: func(call int, _ httpclient.Request) (*httpclient.Response, error) {
				calls.Add(1)
				if call == 1 {
					close(started)
					<-ctxA.Done()
					return nil, ctxA.Err()
				}
				return &httpclient.Response{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"total":1,"content":[{"id":1001,"titulo":"SRE","fechaHoraPublicacion":"12-12-2026 11:00:00"}]}`),
				}, nil
			},
		}

		scraper := NewLaborumScraper(LaborumOptions{
			Fetcher:    fetcher,
			Clock:      func() time.Time { return now },
			CacheClock: func() time.Time { return now },
			Sleep:      laborumNoopSleep,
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
			_, errA = scraper.FetchJobs(ctxA, []string{"sre"}, "Santiago, Chile", 24, nil)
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
			jobs, err := scraper.FetchJobs(context.Background(), []string{"sre"}, "Santiago, Chile", 24, nil)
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
		fetcher := &laborumStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				calls.Add(1)
				return &httpclient.Response{
					StatusCode: http.StatusOK,
					Body:       []byte(`{"total":1,"content":[{"id":999,"titulo":"DevOps","fechaHoraPublicacion":"12-12-2026 11:00:00"}]}`),
				}, nil
			},
		}
		scraper := NewLaborumScraper(LaborumOptions{
			Fetcher:    fetcher,
			Clock:      func() time.Time { return current },
			CacheClock: func() time.Time { return current },
			Sleep:      laborumNoopSleep,
			Random:     func() float64 { return 0.5 },
			Location:   loc,
		})

		jobs, err := scraper.FetchJobs(context.Background(), []string{"devops"}, "Santiago, Chile", 24, nil)
		if err != nil || len(jobs) != 1 || calls.Load() != 1 {
			t.Fatalf("initial fetch: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
		}
		jobs, err = scraper.FetchJobs(context.Background(), []string{"devops"}, "Santiago, Chile", 24, nil)
		if err != nil || len(jobs) != 1 || calls.Load() != 1 {
			t.Fatalf("expected cache hit: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
		}
		current = current.Add(laborumSearchTTL + time.Second)
		jobs, err = scraper.FetchJobs(context.Background(), []string{"devops"}, "Santiago, Chile", 24, nil)
		if err != nil || len(jobs) != 1 || calls.Load() != 2 {
			t.Fatalf("expected cache miss after TTL: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
		}
	})
}

func TestLaborumScraperErrorPaths(t *testing.T) {
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		scraper := newTestLaborumScraper(&laborumStubFetcher{}, now)
		if _, err := scraper.FetchJobs(ctx, []string{"python"}, "Chile", 24, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("invalid maxAgeHours", func(t *testing.T) {
		scraper := newTestLaborumScraper(&laborumStubFetcher{}, now)
		for _, bad := range []float64{0, -1, math.NaN(), math.Inf(1)} {
			if _, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", bad, nil); err == nil {
				t.Errorf("FetchJobs(maxAge=%v) = nil error, want error", bad)
			}
		}
	})

	t.Run("empty keywords returns empty", func(t *testing.T) {
		fetcher := &laborumStubFetcher{}
		scraper := newTestLaborumScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"  ", ""}, "Chile", 24, nil)
		if err != nil || len(jobs) != 0 || fetcher.callCount() != 0 {
			t.Fatalf("jobs=%d err=%v calls=%d", len(jobs), err, fetcher.callCount())
		}
	})

	t.Run("non-200, invalid JSON and missing content return error and do not cache", func(t *testing.T) {
		attempt := 0
		fetcher := &laborumStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				attempt++
				switch attempt {
				case 1:
					return &httpclient.Response{StatusCode: http.StatusForbidden}, nil
				case 2:
					return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{invalid`)}, nil
				case 3:
					return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{}`)}, nil
				default:
					return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"content":[],"total":0}`)}, nil
				}
			},
		}
		scraper := newTestLaborumScraper(fetcher, now)
		for step := 1; step <= 3; step++ {
			if _, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil); err == nil {
				t.Fatalf("attempt %d: expected error when no valid page was fetched", step)
			}
		}
		// Valid empty search succeeds and caches.
		if jobs, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil); err != nil || len(jobs) != 0 {
			t.Fatalf("attempt 4 (valid empty): jobs=%d err=%v", len(jobs), err)
		}
		if attempt != 4 {
			t.Fatalf("attempt = %d, want 4", attempt)
		}
		// Fifth call hits cache from valid empty search.
		if jobs, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil); err != nil || len(jobs) != 0 || attempt != 4 {
			t.Fatalf("attempt 5 (cached empty): jobs=%d err=%v attempt=%d", len(jobs), err, attempt)
		}
	})

	t.Run("partial delivery succeeds when page 0 succeeds and page 1 fails", func(t *testing.T) {
		items := make([]laborumOfferItem, 0, laborumPageSize)
		for i := 0; i < laborumPageSize; i++ {
			items = append(items, laborumOfferItem{
				ID:                   int64(500 + i),
				Titulo:               "Backend Go",
				FechaHoraPublicacion: "12-12-2026 11:00:00",
			})
		}
		page0, _ := json.Marshal(laborumSearchPage{Size: laborumPageSize, Total: 40, Content: items})

		fetcher := &laborumStubFetcher{
			handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
				if req.Params["page"] == "0" {
					return &httpclient.Response{StatusCode: http.StatusOK, Body: page0}, nil
				}
				return &httpclient.Response{StatusCode: http.StatusServiceUnavailable}, nil
			},
		}
		scraper := newTestLaborumScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"golang"}, "Chile", 24, nil)
		if err != nil || len(jobs) != laborumPageSize {
			t.Fatalf("partial delivery: jobs=%d err=%v, want %d and nil", len(jobs), err, laborumPageSize)
		}
	})

	t.Run("circuit open stops immediately without BeginCycle reset", func(t *testing.T) {
		fetcher := &laborumStubFetcher{circuitOpen: true}
		scraper := newTestLaborumScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"python"}, "Chile", 24, nil)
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

	t.Run("mid-fetch context cancellation propagates error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		fetcher := &laborumStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				cancel()
				return nil, context.Canceled
			},
		}
		scraper := newTestLaborumScraper(fetcher, now)
		if _, err := scraper.FetchJobs(ctx, []string{"python"}, "Chile", 24, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestLaborumScraperMultiKeywordOverlappingPagination(t *testing.T) {
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	makePage := func(startID, total int) []byte {
		items := make([]laborumOfferItem, 0, laborumPageSize)
		for i := 0; i < laborumPageSize; i++ {
			items = append(items, laborumOfferItem{
				ID:                   int64(startID + i),
				Titulo:               "Backend Developer",
				Detalle:              "Python y Go",
				Empresa:              "Acme",
				FechaHoraPublicacion: "12-12-2026 11:00:00",
				Localizacion:         "Santiago",
			})
		}
		raw, _ := json.Marshal(laborumSearchPage{Size: laborumPageSize, Total: total, Content: items})
		return raw
	}

	fetcher := &laborumStubFetcher{
		handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
			var body laborumSearchRequest
			_ = json.Unmarshal(req.Body, &body)
			page := req.Params["page"]
			switch {
			case body.Query == "python" && page == "0":
				return &httpclient.Response{StatusCode: http.StatusOK, Body: makePage(1, 20)}, nil
			case body.Query == "backend" && page == "0":
				// Overlaps 100% with python's page 0, but total=40 means page 1 has fresh jobs.
				return &httpclient.Response{StatusCode: http.StatusOK, Body: makePage(1, 40)}, nil
			case body.Query == "backend" && page == "1":
				return &httpclient.Response{StatusCode: http.StatusOK, Body: makePage(101, 40)}, nil
			default:
				return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"total":40,"content":[]}`)}, nil
			}
		},
	}

	scraper := newTestLaborumScraper(fetcher, now)
	jobs, err := scraper.FetchJobs(context.Background(), []string{"python", "backend"}, "Chile", 24, nil)
	if err != nil {
		t.Fatalf("FetchJobs() unexpected error: %v", err)
	}
	if len(jobs) != 40 {
		t.Fatalf("len(jobs) = %d, want 40 (page 1 of second keyword must not be skipped)", len(jobs))
	}
}

func TestLaborumScraperCacheSharedAcrossDifferentMaxAgeHours(t *testing.T) {
	// now = 2026-12-12 12:00 Chile time (15:00 UTC).
	// Page 0 jobs are 3 hours old (09:00); page 1 jobs are 6 hours old (06:00).
	// Both maxAgeHours=1 and maxAgeHours=24 share DateFilter="publicacion-menor-a-2-dias".
	now := time.Date(2026, 12, 12, 15, 0, 0, 0, time.UTC)
	makePage := func(startID int, ts string) []byte {
		items := make([]laborumOfferItem, 0, laborumPageSize)
		for i := 0; i < laborumPageSize; i++ {
			items = append(items, laborumOfferItem{
				ID:                   int64(startID + i),
				Titulo:               "Go Engineer",
				Detalle:              "Microservicios",
				Empresa:              "Acme",
				FechaHoraPublicacion: ts,
				Localizacion:         "Santiago",
			})
		}
		raw, _ := json.Marshal(laborumSearchPage{Size: laborumPageSize, Total: 40, Content: items})
		return raw
	}

	fetcher := &laborumStubFetcher{
		handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
			if req.Params["page"] == "0" {
				return &httpclient.Response{StatusCode: http.StatusOK, Body: makePage(1, "12-12-2026 09:00:00")}, nil
			}
			return &httpclient.Response{StatusCode: http.StatusOK, Body: makePage(101, "12-12-2026 06:00:00")}, nil
		},
	}

	scraper := newTestLaborumScraper(fetcher, now)
	// First caller has strict 1h window -> gets 0 jobs, but cache must retain full pages for 24h caller.
	shortJobs, err := scraper.FetchJobs(context.Background(), []string{"golang"}, "Chile", 1, nil)
	if err != nil {
		t.Fatalf("1h FetchJobs() error: %v", err)
	}
	if len(shortJobs) != 0 {
		t.Fatalf("1h len(jobs) = %d, want 0", len(shortJobs))
	}

	// Second caller within TTL has 24h window -> hits cache and gets all 40 jobs across both pages.
	callsBefore := fetcher.callCount()
	wideJobs, err := scraper.FetchJobs(context.Background(), []string{"golang"}, "Chile", 24, nil)
	if err != nil {
		t.Fatalf("24h FetchJobs() error: %v", err)
	}
	if fetcher.callCount() != callsBefore {
		t.Fatalf("expected cache hit for 24h caller, calls went from %d to %d", callsBefore, fetcher.callCount())
	}
	if len(wideJobs) != 40 {
		t.Fatalf("24h len(jobs) = %d, want 40", len(wideJobs))
	}
}

func TestLaborumCleanDescriptionAndDateOnlyFormat(t *testing.T) {
	got := laborumCleanDescription("<ul><li>Python</li><li>Go</li></ul><p>Soporta List&lt;String&gt;<br/>Remoto</p><script>alert(1)</script>")
	want := "Python\nGo\nSoporta List<String>\nRemoto"
	if got != want {
		t.Errorf("laborumCleanDescription() = %q, want %q", got, want)
	}

	loc := time.FixedZone("America/Santiago", -3*60*60)
	record, ok := laborumJobFromItem(laborumOfferItem{
		ID:               12345,
		Titulo:           "QA Automation",
		FechaPublicacion: "12-12-2026",
	}, loc)
	if !ok {
		t.Fatal("expected date-only item to parse")
	}
	if record.PublishedAt != "12 dic 2026" {
		t.Errorf("PublishedAt = %q, want %q", record.PublishedAt, "12 dic 2026")
	}
}
