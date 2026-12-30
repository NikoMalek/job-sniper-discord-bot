package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestChainFallbackOnRateLimit(t *testing.T) {
	captureLogs(t)
	start := baseTestTime(t)
	clock := newFakeClock(start)

	var primaryHits, secondaryHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		openAIResponder(http.StatusTooManyRequests, "rate limited, slow down", nil)(w, r)
	}))
	defer primary.Close()
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		secondaryHits.Add(1)
		_, _ = w.Write([]byte(openAIResponseJSON("hello from secondary")))
	}))
	defer secondary.Close()

	chain := newTestChain(t, clock,
		testProvider("PRIMARY", KindOpenAICompat, primary.URL, "claude-3-5-sonnet", "sk-primary", false),
		testProvider("SECONDARY", KindOpenAICompat, secondary.URL, "claude-3-5-sonnet", "sk-secondary", false),
	)

	response, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	requireCompleteSuccess(t, err)
	if response.Text != "hello from secondary" {
		t.Errorf("Text = %q, want secondary response", response.Text)
	}
	if response.Provider != "SECONDARY" {
		t.Errorf("Provider = %q, want SECONDARY", response.Provider)
	}
	if response.Model != "claude-3-5-sonnet" {
		t.Errorf("Model = %q", response.Model)
	}
	if primaryHits.Load() != 1 || secondaryHits.Load() != 1 {
		t.Errorf("hits primary=%d secondary=%d, want 1/1", primaryHits.Load(), secondaryHits.Load())
	}
}

func TestChainBreakerCooldownAndLadder(t *testing.T) {
	captureLogs(t)
	start := baseTestTime(t)
	clock := newFakeClock(start)

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()

	chain := newTestChain(t, clock,
		testProvider("FLAKY", KindOpenAICompat, server.URL, "claude-3-5-sonnet", "sk-flaky", false),
	)

	// Attempt 1: fails, breaker not open yet (limit is 2).
	if _, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"}); !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("first Complete error = %v, want ErrAllProvidersFailed", err)
	}
	// Attempt 2: fails again -> circuit opens with the 1 minute ladder step.
	if _, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"}); !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("second Complete error = %v, want ErrAllProvidersFailed", err)
	}
	if chain.Available() {
		t.Fatal("Available() = true while the breaker is open")
	}

	// Attempt 3 (still inside the 1 min cooldown): the server is not touched.
	if _, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"}); !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("third Complete error = %v, want ErrAllProvidersFailed", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("server hits = %d, want 2 (breaker must skip the provider)", hits.Load())
	}

	// 30 seconds later the cooldown is still active.
	clock.Advance(30 * time.Second)
	_, _ = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if hits.Load() != 2 {
		t.Fatalf("server hits = %d, want 2 (cooldown still active)", hits.Load())
	}

	// Past the 1 minute cooldown the provider is retried; failing again opens
	// the 5 minute step.
	clock.Advance(31 * time.Second)
	if _, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"}); !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("Complete after cooldown error = %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("server hits = %d, want 3 (retry after cooldown)", hits.Load())
	}
	if chain.Available() {
		t.Fatal("Available() = true while the second cooldown is open")
	}

	clock.Advance(5*time.Minute - time.Second)
	_, _ = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if hits.Load() != 3 {
		t.Fatalf("server hits = %d, want 3 (5 min cooldown still active)", hits.Load())
	}

	clock.Advance(2 * time.Second)
	_, _ = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if hits.Load() != 4 {
		t.Fatalf("server hits = %d, want 4 (retry after 5 min cooldown)", hits.Load())
	}
	// The provider just failed again, so the 15 min ladder step is open.
	if chain.Available() {
		t.Fatal("Available() = true while the 15 min cooldown is open")
	}
}

func TestChainRetryAfterCooldown(t *testing.T) {
	captureLogs(t)
	clock := newFakeClock(baseTestTime(t))

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("slow down"))
	}))
	defer server.Close()

	chain := newTestChain(t, clock,
		testProvider("RATE_LIMITED", KindOpenAICompat, server.URL, "claude-3-5-sonnet", "sk-rl", false),
	)

	// Two failures open the breaker; Retry-After (120 s) wins over the 60 s ladder.
	_, _ = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	_, _ = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if hits.Load() != 2 {
		t.Fatalf("server hits = %d, want 2", hits.Load())
	}

	clock.Advance(61 * time.Second)
	_, _ = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if hits.Load() != 2 {
		t.Fatalf("server hits = %d, want 2 (Retry-After of 120 s must be honored)", hits.Load())
	}

	clock.Advance(60 * time.Second)
	_, _ = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if hits.Load() != 3 {
		t.Fatalf("server hits = %d, want 3 (retry after Retry-After window)", hits.Load())
	}
}

func TestChainDailyQuotaLockAndUTCReset(t *testing.T) {
	captureLogs(t)
	start := baseTestTime(t) // 2026-12-26T15:04:05Z
	clock := newFakeClock(start)

	var hits atomic.Int32
	quotaBody := `{"error":{"message":"You exceeded your current quota","status":"RESOURCE_EXHAUSTED"}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(quotaBody))
	}))
	defer server.Close()

	chain := newTestChain(t, clock,
		testProvider("QUOTA", KindGemini, server.URL, "gemini-1.5-pro", "gem-key", false),
	)

	// First call hits the provider and gets locked until the next UTC midnight.
	_, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if !errors.Is(err, ErrDailyQuotaExhausted) {
		t.Fatalf("first Complete error = %v, want ErrDailyQuotaExhausted", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("server hits = %d, want 1", hits.Load())
	}
	if chain.Available() {
		t.Fatal("Available() = true while daily quota is locked")
	}

	// Second call: the provider is locked, the server is not touched.
	_, err = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if !errors.Is(err, ErrDailyQuotaExhausted) {
		t.Fatalf("second Complete error = %v, want ErrDailyQuotaExhausted", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("server hits = %d, want 1 (locked provider must be skipped)", hits.Load())
	}

	// Still the same UTC day: remains locked.
	clock.advanceTo(t, time.Date(2026, 12, 26, 23, 59, 59, 0, time.UTC))
	_, err = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if !errors.Is(err, ErrDailyQuotaExhausted) {
		t.Fatalf("late-day Complete error = %v, want ErrDailyQuotaExhausted", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("server hits = %d, want 1 (still the same UTC day)", hits.Load())
	}

	// New UTC day: the lock is released and the provider is tried again.
	clock.advanceTo(t, time.Date(2026, 12, 27, 0, 0, 1, 0, time.UTC))
	_, err = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if !errors.Is(err, ErrDailyQuotaExhausted) {
		t.Fatalf("new-day Complete error = %v, want ErrDailyQuotaExhausted (server still locked)", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("server hits = %d, want 2 (daily lock must reset on the new UTC day)", hits.Load())
	}
}

func TestChainDailyQuotaFallsBackToNextProvider(t *testing.T) {
	captureLogs(t)
	clock := newFakeClock(baseTestTime(t))

	var quotaHits, healthyHits atomic.Int32
	quotaServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		quotaHits.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"quota exceeded","status":"RESOURCE_EXHAUSTED"}}`))
	}))
	defer quotaServer.Close()
	healthyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		healthyHits.Add(1)
		_, _ = w.Write([]byte(openAIResponseJSON("ok")))
	}))
	defer healthyServer.Close()

	chain := newTestChain(t, clock,
		testProvider("QUOTA", KindOpenAICompat, quotaServer.URL, "m1", "sk-q", false),
		testProvider("HEALTHY", KindOpenAICompat, healthyServer.URL, "m2", "sk-h", false),
	)

	response, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	requireCompleteSuccess(t, err)
	if response.Provider != "HEALTHY" {
		t.Errorf("Provider = %q, want HEALTHY", response.Provider)
	}
	if quotaHits.Load() != 1 || healthyHits.Load() != 1 {
		t.Errorf("hits quota=%d healthy=%d, want 1/1", quotaHits.Load(), healthyHits.Load())
	}

	// Subsequent calls skip the locked provider entirely.
	for range 3 {
		if _, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"}); err != nil {
			t.Fatalf("Complete: %v", err)
		}
	}
	if quotaHits.Load() != 1 {
		t.Errorf("quota hits = %d, want 1 (locked provider must be skipped)", quotaHits.Load())
	}
	if healthyHits.Load() != 4 {
		t.Errorf("healthy hits = %d, want 4", healthyHits.Load())
	}
}

func TestChainRequirePDFFiltersProviders(t *testing.T) {
	captureLogs(t)
	clock := newFakeClock(baseTestTime(t))

	var noPDFHits, pdfHits atomic.Int32
	noPDFServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		noPDFHits.Add(1)
		_, _ = w.Write([]byte(openAIResponseJSON("text only")))
	}))
	defer noPDFServer.Close()
	pdfServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		pdfHits.Add(1)
		_, _ = w.Write([]byte(openAIResponseJSON("pdf answer")))
	}))
	defer pdfServer.Close()

	chain := newTestChain(t, clock,
		testProvider("NO_PDF", KindOpenAICompat, noPDFServer.URL, "m1", "sk-1", false),
		testProvider("WITH_PDF", KindOpenAICompat, pdfServer.URL, "m2", "sk-2", true),
	)

	response, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	requireCompleteSuccess(t, err)
	if response.Provider != "NO_PDF" {
		t.Errorf("Provider = %q, want NO_PDF (no PDF requirement)", response.Provider)
	}

	response, err = chain.Complete(context.Background(), Request{UserPrompt: "hi", RequirePDF: true})
	requireCompleteSuccess(t, err)
	if response.Provider != "WITH_PDF" {
		t.Errorf("Provider = %q, want WITH_PDF when RequirePDF is set", response.Provider)
	}
	if noPDFHits.Load() != 1 {
		t.Errorf("noPDF hits = %d, want 1 (must be filtered by RequirePDF)", noPDFHits.Load())
	}
}

func TestChainRequirePDFWithoutCapableProvider(t *testing.T) {
	captureLogs(t)
	clock := newFakeClock(baseTestTime(t))

	server := httptest.NewServer(openAIResponder(http.StatusOK, openAIResponseJSON("x"), nil))
	defer server.Close()

	chain := newTestChain(t, clock,
		testProvider("NO_PDF", KindOpenAICompat, server.URL, "m1", "sk-1", false),
	)
	_, err := chain.Complete(context.Background(), Request{UserPrompt: "hi", RequirePDF: true})
	if !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("Complete error = %v, want ErrAllProvidersFailed", err)
	}
}

func TestChainEmptyChainIsDisabled(t *testing.T) {
	captureLogs(t)
	chain := newTestChain(t, newFakeClock(baseTestTime(t)))
	if chain.Enabled() {
		t.Fatal("Enabled() = true for an empty chain")
	}
	if chain.Available() {
		t.Fatal("Available() = true for an empty chain")
	}
	if _, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"}); !errors.Is(err, ErrNoProviders) {
		t.Fatalf("Complete error = %v, want ErrNoProviders", err)
	}
}

func TestChainAllProvidersFail(t *testing.T) {
	captureLogs(t)
	clock := newFakeClock(baseTestTime(t))

	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "first down", http.StatusBadGateway)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "second down", http.StatusServiceUnavailable)
	}))
	defer second.Close()

	chain := newTestChain(t, clock,
		testProvider("FIRST", KindOpenAICompat, first.URL, "m1", "sk-1", false),
		testProvider("SECOND", KindOpenAICompat, second.URL, "m2", "sk-2", false),
	)
	_, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("Complete error = %v, want ErrAllProvidersFailed", err)
	}
}

func TestChainInvalidResponse(t *testing.T) {
	captureLogs(t)
	clock := newFakeClock(baseTestTime(t))

	server := httptest.NewServer(openAIResponder(http.StatusOK, `{"choices":"not-an-array"}`, nil))
	defer server.Close()

	chain := newTestChain(t, clock,
		testProvider("GARBAGE", KindOpenAICompat, server.URL, "m1", "sk-1", false),
	)
	_, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if !errors.Is(err, ErrInvalidResponse) || !errors.Is(err, ErrAllProvidersFailed) {
		t.Fatalf("Complete error = %v, want ErrInvalidResponse within ErrAllProvidersFailed", err)
	}
}

func TestChainCanceledContext(t *testing.T) {
	captureLogs(t)
	clock := newFakeClock(baseTestTime(t))

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(openAIResponseJSON("x")))
	}))
	defer server.Close()

	chain := newTestChain(t, clock,
		testProvider("A", KindOpenAICompat, server.URL, "m1", "sk-1", false),
	)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := chain.Complete(ctx, Request{UserPrompt: "hi"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Complete error = %v, want context.Canceled", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("server hits = %d, want 0 for a canceled context", hits.Load())
	}
}

func TestChainRequestTimeout(t *testing.T) {
	captureLogs(t)
	clock := newFakeClock(baseTestTime(t))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte(openAIResponseJSON("too late")))
	}))
	defer server.Close()

	chain, err := NewChain([]ProviderConfig{
		testProvider("SLOW", KindOpenAICompat, server.URL, "m1", "sk-1", false),
	}, Options{Clock: clock, RequestTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}
	_, err = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Complete error = %v, want context.DeadlineExceeded", err)
	}
}

func TestChainNonRetryableErrorDoesNotOpenBreaker(t *testing.T) {
	captureLogs(t)
	clock := newFakeClock(baseTestTime(t))

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, `{"error":{"message":"invalid api key"}}`, http.StatusUnauthorized)
	}))
	defer server.Close()

	chain := newTestChain(t, clock,
		testProvider("AUTH", KindOpenAICompat, server.URL, "m1", "sk-bad", false),
	)
	for range 3 {
		_, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"})
		if !errors.Is(err, ErrAllProvidersFailed) {
			t.Fatalf("Complete error = %v, want ErrAllProvidersFailed", err)
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("server hits = %d, want 3 (401 must not trip the breaker)", hits.Load())
	}
	if !chain.Available() {
		t.Fatal("Available() = false after non-retryable errors")
	}
}

func TestChainSuccessResetsBreakerState(t *testing.T) {
	captureLogs(t)
	start := baseTestTime(t)
	clock := newFakeClock(start)

	var failNext atomic.Bool
	failNext.Store(true)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if failNext.Load() {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(openAIResponseJSON("recovered")))
	}))
	defer server.Close()

	chain := newTestChain(t, clock,
		testProvider("RECOVER", KindOpenAICompat, server.URL, "m1", "sk-1", false),
	)
	_, _ = chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	_, _ = chain.Complete(context.Background(), Request{UserPrompt: "hi"}) // breaker opens
	if chain.Available() {
		t.Fatal("Available() = true while breaker is open")
	}

	failNext.Store(false)
	clock.Advance(61 * time.Second)
	response, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	requireCompleteSuccess(t, err)
	if response.Text != "recovered" {
		t.Fatalf("Text = %q, want recovered", response.Text)
	}
	if !chain.Available() {
		t.Fatal("Available() = false after a successful call")
	}
	if hits.Load() != 3 {
		t.Fatalf("server hits = %d, want 3", hits.Load())
	}
}

func TestNextUTCMidnight(t *testing.T) {
	cases := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{
			name: "mid-day",
			now:  time.Date(2026, 12, 26, 15, 4, 5, 0, time.UTC),
			want: time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC),
		},
		{
			name: "just before midnight",
			now:  time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC),
			want: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		},
		{
			name: "exactly at midnight",
			now:  time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
			want: time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC),
		},
		{
			name: "non-UTC input is normalized",
			now:  time.Date(2026, 12, 26, 23, 0, 0, 0, time.FixedZone("UTC+3", 3*3600)),
			want: time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := nextUTCMidnight(testCase.now)
			if !got.Equal(testCase.want) {
				t.Fatalf("nextUTCMidnight(%s) = %s, want %s",
					testCase.now.Format(time.RFC3339), got.Format(time.RFC3339), testCase.want.Format(time.RFC3339))
			}
		})
	}
}

func TestChainErrorMessagesNeverContainAPIKeys(t *testing.T) {
	const secretKey = "sk-live-DO-NOT-LEAK-9f8e7d"
	logs := captureLogs(t)
	clock := newFakeClock(baseTestTime(t))

	openAIServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream exploded", http.StatusInternalServerError)
	}))
	defer openAIServer.Close()
	geminiServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Errorf("gemini request leaked parameters in the URL: %s", r.URL.String())
		}
		if r.Header.Get("x-goog-api-key") != secretKey {
			t.Errorf("gemini request missing x-goog-api-key header")
		}
		http.Error(w, `{"error":{"message":"boom"}}`, http.StatusInternalServerError)
	}))
	defer geminiServer.Close()

	chain := newTestChain(t, clock,
		testProvider("OPENAI_KEY", KindOpenAICompat, openAIServer.URL, "m1", secretKey, false),
		testProvider("GEMINI_KEY", KindGemini, geminiServer.URL, "gemini-1.5-pro", secretKey, false),
	)
	_, err := chain.Complete(context.Background(), Request{UserPrompt: "hi"})
	if err == nil {
		t.Fatal("Complete returned nil error, want failure")
	}

	if strings.Contains(err.Error(), secretKey) {
		t.Fatalf("error message leaked the API key: %v", err)
	}
	if logs.Len() == 0 {
		t.Fatal("expected failure logs from the chain")
	}
	if strings.Contains(logs.String(), secretKey) {
		t.Fatalf("logs leaked the API key: %s", logs.String())
	}
}
