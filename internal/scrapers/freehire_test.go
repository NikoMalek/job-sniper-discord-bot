package scrapers

import (
	"context"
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

type freehireStubFetcher struct {
	mu          sync.Mutex
	calls       []httpclient.Request
	circuitOpen bool
	handler     func(call int, req httpclient.Request) (*httpclient.Response, error)
}

func (f *freehireStubFetcher) Fetch(_ context.Context, req httpclient.Request) (*httpclient.Response, error) {
	f.mu.Lock()
	index := len(f.calls)
	f.calls = append(f.calls, req)
	handler := f.handler
	f.mu.Unlock()
	if handler == nil {
		return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{"data":[],"meta":{"total":0}}`)}, nil
	}
	return handler(index, req)
}

func (f *freehireStubFetcher) BeginCycle()               {}
func (f *freehireStubFetcher) CircuitOpen() bool         { return f.circuitOpen }
func (f *freehireStubFetcher) DescribeTransport() string { return "proxy fallback" }

func (f *freehireStubFetcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *freehireStubFetcher) callAt(i int) httpclient.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[i]
}

func newTestFreehireScraper(fetcher httpclient.Fetcher, now time.Time) *FreehireScraper {
	return NewFreehireScraper(FreehireOptions{
		Fetcher:    fetcher,
		Clock:      func() time.Time { return now },
		CacheClock: func() time.Time { return now },
		Sleep:      func(context.Context, time.Duration) error { return nil },
		Random:     func() float64 { return 0.5 },
	})
}

func TestFreehirePlan(t *testing.T) {
	scraper := newTestFreehireScraper(&freehireStubFetcher{}, time.Now())

	tests := []struct {
		input          string
		wantLocation   string
		wantNoteSubstr string
	}{
		{"Worldwide", "Worldwide", "sin filtro geográfico"},
		{"Remoto", "Remoto", "work_mode=remote"},
		{"Remoto, Chile", "Remoto, Chile", "Chile"},
		{"Chile", "Chile", "presenciales"},
		{"Santiago, Chile", "Santiago, Chile", "localmente"},
		{"España", "España", "España"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			intent, err := locations.Parse(tt.input)
			if err != nil {
				t.Fatalf("locations.Parse(%q): %v", tt.input, err)
			}
			plan := scraper.Plan(&intent)
			if !plan.Supported {
				t.Fatalf("Plan(%q).Supported = false, want true", tt.input)
			}
			if plan.SearchLocation != tt.wantLocation {
				t.Errorf("Plan(%q).SearchLocation = %q, want %q", tt.input, plan.SearchLocation, tt.wantLocation)
			}
			if !strings.Contains(plan.Note, tt.wantNoteSubstr) {
				t.Errorf("Plan(%q).Note = %q, want substring %q", tt.input, plan.Note, tt.wantNoteSubstr)
			}
		})
	}
}

func TestFreehireFetchJobsFiltersNormalizesAndCompacts(t *testing.T) {
	now := time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)
	payload := `{
		"data": [
			{
				"public_slug": "backend-go-acme-abc123",
				"source": "greenhouse",
				"source_type": "ats",
				"title": "  Backend Go Engineer  ",
				"company": "Acme Corp",
				"location": "Argentina, Bolivia, Brazil, Chile, Colombia, Ecuador, Peru, Uruguay",
				"description": "<h3>Role</h3><p>Build distributed <strong>Go</strong> services.</p>",
				"countries": ["ar", "bo", "br", "cl", "co", "ec", "pe", "uy"],
				"cities": [],
				"work_mode": "remote",
				"remote": true,
				"posted_at": "2026-12-12T13:00:00Z",
				"closed_at": null,
				"enrichment": {"summary": "Backend Go Engineer building distributed microservices."},
				"reality": {"fake_freshness": false}
			},
			{
				"public_slug": "santiago-python-dev-def456",
				"source": "whatjobs-cl",
				"source_type": "aggregator",
				"title": "Python Developer",
				"company": "Local Tech",
				"location": "Santiago, Chile",
				"description": "<p>Python APIs in Santiago.</p>",
				"countries": ["cl"],
				"cities": ["Santiago"],
				"work_mode": "onsite",
				"remote": false,
				"posted_at": "2026-12-12T10:00:00Z",
				"closed_at": null,
				"reality": {"fake_freshness": false}
			},
			{
				"public_slug": "valparaiso-onsite-ghi789",
				"source": "lever",
				"title": "Python Developer Valpo",
				"company": "Valpo Corp",
				"location": "Valparaíso, Chile",
				"description": "<p>Onsite only in Valparaiso.</p>",
				"countries": ["cl"],
				"cities": ["Valparaíso"],
				"work_mode": "onsite",
				"remote": false,
				"posted_at": "2026-12-12T09:00:00Z",
				"closed_at": null,
				"reality": {"fake_freshness": false}
			},
			{
				"public_slug": "ghost-repost-jkl000",
				"source": "comeet",
				"title": "Stale Reposted Job",
				"company": "Ghost Co",
				"location": "Santiago, Chile",
				"description": "<p>Reposted.</p>",
				"countries": ["cl"],
				"cities": ["Santiago"],
				"work_mode": "remote",
				"remote": true,
				"posted_at": "2026-12-12T08:00:00Z",
				"closed_at": null,
				"reality": {"fake_freshness": true}
			},
			{
				"public_slug": "already-known-mno111",
				"source": "ashby",
				"title": "Already Notified",
				"company": "Known Co",
				"location": "Santiago, Chile",
				"description": "<p>Known.</p>",
				"countries": ["cl"],
				"cities": ["Santiago"],
				"work_mode": "remote",
				"remote": true,
				"posted_at": "2026-12-12T07:00:00Z",
				"closed_at": null,
				"reality": {"fake_freshness": false}
			},
			{
				"public_slug": "too-old-pqr222",
				"source": "ashby",
				"title": "Old Job",
				"company": "Old Co",
				"location": "Santiago, Chile",
				"description": "<p>Old.</p>",
				"countries": ["cl"],
				"cities": ["Santiago"],
				"work_mode": "remote",
				"remote": true,
				"posted_at": "2026-12-10T01:00:00Z",
				"closed_at": null,
				"reality": {"fake_freshness": false}
			}
		],
		"meta": {"total": 200, "limit": 50, "offset": 0}
	}`

	fetcher := &freehireStubFetcher{
		handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
			return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(payload)}, nil
		},
	}
	scraper := newTestFreehireScraper(fetcher, now)

	jobs, err := scraper.FetchJobs(
		context.Background(),
		[]string{"go"},
		"Santiago, Chile",
		24,
		map[string]struct{}{"already-known-mno111": {}},
	)
	if err != nil {
		t.Fatalf("FetchJobs() unexpected error: %v", err)
	}
	// Early-stops on page 1 because item 6 is older than 24h despite total=200.
	if fetcher.callCount() != 1 {
		t.Fatalf("HTTP calls = %d, want 1", fetcher.callCount())
	}

	req := fetcher.callAt(0)
	if req.Params["q"] != "go" || req.Params["countries"] != "cl" || req.Params["sort"] != "posted_at" {
		t.Errorf("unexpected params: %v", req.Params)
	}
	if req.Params["work_mode"] != "" {
		t.Errorf("work_mode = %q, want empty for city search", req.Params["work_mode"])
	}

	// Expected kept: backend-go-acme-abc123 (remote in CL) + santiago-python-dev-def456 (Santiago onsite).
	// Excluded: Valparaiso onsite (wrong city), ghost-repost (fake_freshness), already-known, too-old.
	if len(jobs) != 2 {
		t.Fatalf("len(jobs) = %d, want 2: %+v", len(jobs), jobs)
	}

	first := jobs[0]
	if first.ID != "backend-go-acme-abc123" || first.Title != "Backend Go Engineer" {
		t.Errorf("unexpected first job: %+v", first)
	}
	if first.URL != "https://freehire.me/jobs/backend-go-acme-abc123" {
		t.Errorf("first.URL = %q", first.URL)
	}
	if first.Source != FreehireSource {
		t.Errorf("first.Source = %q, want %q", first.Source, FreehireSource)
	}
	if first.Origin != "🏢 Greenhouse (ATS)" {
		t.Errorf("first.Origin = %q, want %q", first.Origin, "🏢 Greenhouse (ATS)")
	}
	if first.CompanyLogoURL != "https://logo.freehire.me/Acme%20Corp" {
		t.Errorf("first.CompanyLogoURL = %q", first.CompanyLogoURL)
	}
	if got := freehireCompanyLogoURL("Empresa confidencial"); got != "" {
		t.Errorf("confidential company should not set logo URL, got %q", got)
	}
	if got := freehireFormatOrigin("mts", "company"); got != "💼 Mts (Sitio de empresa)" {
		t.Errorf("company origin = %q", got)
	}
	if got := freehireFormatOrigin("telegram", "social"); got != "💬 Telegram (Social)" {
		t.Errorf("social origin = %q", got)
	}
	if first.Location != "Remoto (Chile y 7 países más)" {
		t.Errorf("first.Location = %q, want compacted remote location", first.Location)
	}
	if first.PublishedAtDatetime == nil || first.PublishedAt != "12 dic 2026" {
		t.Errorf("first published = (%q, %v)", first.PublishedAt, first.PublishedAtDatetime)
	}
	if !strings.HasPrefix(first.Description, "Backend Go Engineer building distributed microservices.") ||
		!strings.Contains(first.Description, "Role Build distributed Go services.") {
		t.Errorf("first.Description = %q", first.Description)
	}

	second := jobs[1]
	if second.ID != "santiago-python-dev-def456" || second.Location != "Santiago, Chile" || second.Origin != "🌐 WhatJobs" {
		t.Errorf("unexpected second job: %+v", second)
	}
}

func TestFreehireRemoteQueryAndCachingSingleflight(t *testing.T) {
	now := time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)
	cacheNow := now
	var calls atomic.Int32
	gate := make(chan struct{})

	payload := `{"data":[{"public_slug":"remote-rust-1","title":"Rust Engineer","company":"Global Co","location":"Remote","description":"<p>Rust</p>","countries":["us","cl"],"work_mode":"remote","remote":true,"posted_at":"2026-12-12T15:00:00Z"}],"meta":{"total":1,"limit":50,"offset":0}}`

	fetcher := &freehireStubFetcher{
		handler: func(_ int, req httpclient.Request) (*httpclient.Response, error) {
			if req.Params["work_mode"] != "remote" {
				t.Errorf("work_mode = %q, want remote", req.Params["work_mode"])
			}
			if calls.Add(1) == 1 {
				<-gate
			}
			return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(payload)}, nil
		},
	}

	scraper := NewFreehireScraper(FreehireOptions{
		Fetcher:    fetcher,
		Clock:      func() time.Time { return now },
		CacheClock: func() time.Time { return cacheNow },
		Sleep:      func(context.Context, time.Duration) error { return nil },
		Random:     func() float64 { return 0 },
	})

	var wg sync.WaitGroup
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			jobs, err := scraper.FetchJobs(context.Background(), []string{"rust"}, "Remoto, Chile", 24, nil)
			if err != nil || len(jobs) != 1 {
				t.Errorf("concurrent FetchJobs: jobs=%d err=%v", len(jobs), err)
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("singleflight calls = %d, want 1", calls.Load())
	}

	// Cache hit within TTL.
	jobs, err := scraper.FetchJobs(context.Background(), []string{"rust"}, "Remoto, Chile", 24, nil)
	if err != nil || len(jobs) != 1 || calls.Load() != 1 {
		t.Fatalf("expected cache hit: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
	}

	// Advance past TTL -> refetches.
	cacheNow = cacheNow.Add(freehireCacheTTL + time.Second)
	jobs, err = scraper.FetchJobs(context.Background(), []string{"rust"}, "Remoto, Chile", 24, nil)
	if err != nil || len(jobs) != 1 || calls.Load() != 2 {
		t.Fatalf("expected cache miss after TTL: jobs=%d err=%v calls=%d", len(jobs), err, calls.Load())
	}
}

func TestFreehireErrorPaths(t *testing.T) {
	now := time.Date(2026, 12, 12, 16, 0, 0, 0, time.UTC)

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		scraper := newTestFreehireScraper(&freehireStubFetcher{}, now)
		if _, err := scraper.FetchJobs(ctx, []string{"go"}, "Chile", 24, nil); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("invalid maxAgeHours", func(t *testing.T) {
		scraper := newTestFreehireScraper(&freehireStubFetcher{}, now)
		for _, bad := range []float64{0, -1, math.NaN(), math.Inf(1)} {
			if _, err := scraper.FetchJobs(context.Background(), []string{"go"}, "Chile", bad, nil); err == nil {
				t.Errorf("FetchJobs(maxAge=%v) = nil error, want error", bad)
			}
		}
	})

	t.Run("empty keywords", func(t *testing.T) {
		fetcher := &freehireStubFetcher{}
		scraper := newTestFreehireScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"  "}, "Chile", 24, nil)
		if err != nil || len(jobs) != 0 || fetcher.callCount() != 0 {
			t.Fatalf("jobs=%d err=%v calls=%d", len(jobs), err, fetcher.callCount())
		}
	})

	t.Run("non-200 and invalid JSON do not cache", func(t *testing.T) {
		attempt := 0
		fetcher := &freehireStubFetcher{
			handler: func(_ int, _ httpclient.Request) (*httpclient.Response, error) {
				attempt++
				if attempt == 1 {
					return &httpclient.Response{StatusCode: http.StatusTooManyRequests}, nil
				}
				return &httpclient.Response{StatusCode: http.StatusOK, Body: []byte(`{bad json`)}, nil
			},
		}
		scraper := newTestFreehireScraper(fetcher, now)
		if jobs, err := scraper.FetchJobs(context.Background(), []string{"go"}, "Chile", 24, nil); err != nil || len(jobs) != 0 {
			t.Fatalf("first call: jobs=%d err=%v", len(jobs), err)
		}
		if jobs, err := scraper.FetchJobs(context.Background(), []string{"go"}, "Chile", 24, nil); err != nil || len(jobs) != 0 || attempt != 2 {
			t.Fatalf("second call should retry: jobs=%d err=%v attempt=%d", len(jobs), err, attempt)
		}
	})

	t.Run("circuit open stops immediately", func(t *testing.T) {
		fetcher := &freehireStubFetcher{circuitOpen: true}
		scraper := newTestFreehireScraper(fetcher, now)
		jobs, err := scraper.FetchJobs(context.Background(), []string{"go"}, "Chile", 24, nil)
		if err != nil || len(jobs) != 0 || fetcher.callCount() != 0 {
			t.Fatalf("circuit open: jobs=%d err=%v calls=%d", len(jobs), err, fetcher.callCount())
		}
	})
}

func TestFreehireCleanTitle(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{name: "plain title", raw: "  Backend Go Engineer  ", want: "Backend Go Engineer"},
		{name: "h1 markdown heading", raw: "# Front-end Software Engineer", want: "Front-end Software Engineer"},
		{name: "h3 markdown heading with spaces", raw: "  ###   Data Engineer (Remote)  ", want: "Data Engineer (Remote)"},
		{name: "preserves C# token", raw: "C# Backend Developer", want: "C# Backend Developer"},
		{name: "preserves hash without space", raw: "#1 Sales Representative", want: "#1 Sales Representative"},
		{name: "unescapes html entities", raw: "## DevOps &amp; SRE", want: "DevOps & SRE"},
		{name: "hash-only heading becomes empty", raw: "###   ", want: ""},
		{name: "empty whitespace", raw: "   \t\n  ", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := freehireCleanTitle(tt.raw); got != tt.want {
				t.Errorf("freehireCleanTitle(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}
