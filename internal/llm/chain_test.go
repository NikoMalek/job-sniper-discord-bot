package llm

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

// fakeProvider is a controllable Provider for chain tests.
type fakeProvider struct {
	name string
	pdf  bool
	// respond receives the 1-based call count and returns the outcome.
	respond func(calls int) (CompleteResponse, error)

	mu       sync.Mutex
	calls    int
	lastReq  CompleteRequest
	lastAuth string
}

func (f *fakeProvider) Name() string      { return f.name }
func (f *fakeProvider) Kind() string      { return "fake" }
func (f *fakeProvider) SupportsPDF() bool { return f.pdf }

func (f *fakeProvider) Complete(ctx context.Context, req CompleteRequest) (CompleteResponse, error) {
	f.mu.Lock()
	f.calls++
	calls := f.calls
	f.lastReq = req
	f.mu.Unlock()
	return f.respond(calls)
}

func (f *fakeProvider) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func okFake(name string, text string) *fakeProvider {
	return &fakeProvider{name: name, pdf: true, respond: func(int) (CompleteResponse, error) {
		return CompleteResponse{Text: text, TokensIn: 100, TokensCachedIn: 50, TokensOut: 200, Model: name + "-model"}, nil
	}}
}

func statusFake(name string, status int, retryAfter string) *fakeProvider {
	return &fakeProvider{name: name, pdf: true, respond: func(int) (CompleteResponse, error) {
		return CompleteResponse{}, &ProviderError{
			Provider:   name,
			StatusCode: status,
			RetryAfter: parseRetryAfter(retryAfter, time.Now()),
			Snippet:    "boom",
			Err:        causeForStatus(status),
		}
	}}
}

// newChainStore opens a throwaway SQLite store.
func newChainStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "chain.db"))
	if err != nil {
		t.Fatalf("store.Open() unexpected error: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// newTestChain wires a chain over fake providers with fixed prices and an
// injectable clock.
func newTestChain(t *testing.T, st *store.Store, now func() time.Time, onAlert func(AlertEvent), providers ...Provider) *LLMChainProvider {
	t.Helper()
	cfg := &ChainsConfig{
		Settings:  map[string]ProviderSettings{},
		Providers: map[string]Provider{},
	}
	aliases := make([]string, 0, len(providers))
	for _, provider := range providers {
		cfg.Providers[provider.Name()] = provider
		cfg.Settings[provider.Name()] = ProviderSettings{
			Alias: provider.Name(), APIKey: testAPIKey,
			PriceIn: 0.10, PriceCached: 0.01, PriceOut: 0.50,
		}
		aliases = append(aliases, provider.Name())
	}
	return NewLLMChainProvider(cfg, aliases, st, ChainOptions{
		UsageKind: "test", Now: now, OnAlert: onAlert,
	})
}

func TestChainFallsOverToNextProvider(t *testing.T) {
	st := newChainStore(t)
	broken := statusFake("a", http.StatusInternalServerError, "")
	healthy := okFake("b", `[{"i":1,"s":4}]`)
	chain := newTestChain(t, st, time.Now, nil, broken, healthy)

	response, err := chain.Complete(context.Background(), CompleteRequest{User: "u"})
	if err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	if response.Text != `[{"i":1,"s":4}]` {
		t.Errorf("Text = %q", response.Text)
	}
	if broken.callCount() != 1 || healthy.callCount() != 1 {
		t.Errorf("calls a=%d b=%d, want 1/1", broken.callCount(), healthy.callCount())
	}

	// Provider a persisted a 2-minute cooldown (first 5xx failure).
	state, err := st.GetProviderState(context.Background(), "a")
	if err != nil || state == nil {
		t.Fatalf("GetProviderState(a) = %v, %v", state, err)
	}
	if state.CooldownUntil == nil {
		t.Fatal("cooldown not persisted for provider a")
	}
	if until := time.Until(*state.CooldownUntil); until <= 0 || until > 2*time.Minute {
		t.Errorf("cooldown until = %v, want ~2m", until)
	}
	if state.FailCount != 1 {
		t.Errorf("FailCount = %d, want 1", state.FailCount)
	}

	// usage_log has one failed row (a) and one ok row (b).
	summary, err := st.MonthlyUsage(context.Background(), nil, time.Now().Format("2006-01"))
	if err != nil {
		t.Fatalf("MonthlyUsage() unexpected error: %v", err)
	}
	if summary.Calls != 2 {
		t.Errorf("usage calls = %d, want 2", summary.Calls)
	}
}

func TestChainSkipsCooldownAfterRestart(t *testing.T) {
	st := newChainStore(t)
	broken := statusFake("a", http.StatusInternalServerError, "")
	healthy := okFake("b", "ok")
	clock := time.Now
	first := newTestChain(t, st, clock, nil, broken, healthy)
	if _, err := first.Complete(context.Background(), CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("first Complete() unexpected error: %v", err)
	}

	// A brand-new chain (fresh in-memory state, same DB) must skip a.
	second := newTestChain(t, st, clock, nil, broken, healthy)
	if _, err := second.Complete(context.Background(), CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("second Complete() unexpected error: %v", err)
	}
	if broken.callCount() != 1 {
		t.Errorf("provider a calls = %d, want 1 (cooldown skip)", broken.callCount())
	}
	if healthy.callCount() != 2 {
		t.Errorf("provider b calls = %d, want 2", healthy.callCount())
	}
}

func TestChainInvalidKeyNotRetriedBefore24h(t *testing.T) {
	st := newChainStore(t)
	t0 := time.Now()
	current := t0
	clock := func() time.Time { return current }

	broken := statusFake("a", http.StatusUnauthorized, "")
	healthy := okFake("b", "ok")

	var alerts []AlertEvent
	chain := newTestChain(t, st, clock, func(e AlertEvent) { alerts = append(alerts, e) }, broken, healthy)
	if _, err := chain.Complete(context.Background(), CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	if len(alerts) != 1 || alerts[0].Kind != "auth" {
		t.Fatalf("alerts = %+v, want one auth alert", alerts)
	}

	// The 24h cooldown is persisted right away.
	state, err := st.GetProviderState(context.Background(), "a")
	if err != nil || state == nil || state.CooldownUntil == nil {
		t.Fatalf("GetProviderState(a) = %v, %v", state, err)
	}
	// Timestamps are stored with second precision, so allow ±1s.
	if got := state.CooldownUntil.Sub(t0); got < 24*time.Hour-time.Second || got > 24*time.Hour+time.Second {
		t.Fatalf("persisted cooldown = %v, want ~24h", got)
	}

	// +23h59m: still inside the 24h cooldown.
	current = t0.Add(23*time.Hour + 59*time.Minute)
	afterAuth := newTestChain(t, st, clock, nil, broken, healthy)
	if _, err := afterAuth.Complete(context.Background(), CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("Complete() after 23h59m: %v", err)
	}
	if broken.callCount() != 1 {
		t.Errorf("invalid key retried after %s: calls = %d", current.Sub(t0), broken.callCount())
	}

	// +24h1m: the cooldown expired and the provider is tried again.
	current = t0.Add(24*time.Hour + time.Minute)
	afterExpiry := newTestChain(t, st, clock, nil, broken, healthy)
	if _, err := afterExpiry.Complete(context.Background(), CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("Complete() after 24h1m: %v", err)
	}
	if broken.callCount() != 2 {
		t.Errorf("provider a calls = %d, want 2 after cooldown expiry", broken.callCount())
	}
}

func TestChainRespectsRetryAfterHeader(t *testing.T) {
	st := newChainStore(t)
	broken := statusFake("a", http.StatusTooManyRequests, "90")
	healthy := okFake("b", "ok")
	chain := newTestChain(t, st, time.Now, nil, broken, healthy)
	if _, err := chain.Complete(context.Background(), CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	state, err := st.GetProviderState(context.Background(), "a")
	if err != nil || state == nil || state.CooldownUntil == nil {
		t.Fatalf("GetProviderState(a) = %v, %v", state, err)
	}
	until := time.Until(*state.CooldownUntil)
	if until <= 80*time.Second || until > 91*time.Second {
		t.Errorf("cooldown = %v, want ~90s from Retry-After", until)
	}
}

func TestChainRateLimitBackoffAndCaps(t *testing.T) {
	st := newChainStore(t)
	// Seed two prior failures: the next 429 must back off to 60s * 2^2 = 240s.
	ctx := context.Background()
	base := time.Now().Add(-time.Hour)
	for i := 1; i <= 2; i++ {
		if err := st.RecordProviderFailure(ctx, "a", base.Add(time.Duration(i)*time.Minute), "prev"); err != nil {
			t.Fatalf("RecordProviderFailure() unexpected error: %v", err)
		}
	}
	broken := statusFake("a", http.StatusTooManyRequests, "")
	healthy := okFake("b", "ok")
	chain := newTestChain(t, st, time.Now, nil, broken, healthy)
	if _, err := chain.Complete(ctx, CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	state, err := st.GetProviderState(ctx, "a")
	if err != nil || state == nil || state.CooldownUntil == nil {
		t.Fatalf("GetProviderState(a) = %v, %v", state, err)
	}
	until := time.Until(*state.CooldownUntil)
	if until < 230*time.Second || until > 241*time.Second {
		t.Errorf("backoff cooldown = %v, want ~240s", until)
	}

	// 5xx backoff caps at 30 minutes.
	for i := 0; i < 10; i++ {
		if err := st.RecordProviderFailure(ctx, "b", time.Now(), "flood"); err != nil {
			t.Fatalf("RecordProviderFailure() unexpected error: %v", err)
		}
	}
	flooding := statusFake("b", http.StatusInternalServerError, "")
	next := okFake("c", "ok")
	chain2 := newTestChain(t, st, time.Now, nil, flooding, next)
	if _, err := chain2.Complete(ctx, CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	state, err = st.GetProviderState(ctx, "b")
	if err != nil || state == nil || state.CooldownUntil == nil {
		t.Fatalf("GetProviderState(b) = %v, %v", state, err)
	}
	until = time.Until(*state.CooldownUntil)
	if until <= 29*time.Minute || until > 30*time.Minute+2*time.Second {
		t.Errorf("server backoff = %v, want capped ~30m", until)
	}
}

func TestChainBadOutputMovesOnWithoutCooldown(t *testing.T) {
	st := newChainStore(t)
	bad := &fakeProvider{name: "a", pdf: true, respond: func(int) (CompleteResponse, error) {
		return CompleteResponse{Text: "not json {", TokensIn: 10, TokensOut: 5, Model: "m"}, nil
	}}
	healthy := okFake("b", `{"ok":true}`)
	chain := newTestChain(t, st, time.Now, nil, bad, healthy)

	response, err := chain.Complete(context.Background(), CompleteRequest{User: "u", JSONMode: true})
	if err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	if response.Text != `{"ok":true}` || bad.callCount() != 1 {
		t.Fatalf("failover after bad output failed: %q, a=%d", response.Text, bad.callCount())
	}
	// Bad output does not open a cooldown: the provider stays usable.
	state, err := st.GetProviderState(context.Background(), "a")
	if err != nil {
		t.Fatalf("GetProviderState(a) unexpected error: %v", err)
	}
	if state != nil && state.CooldownUntil != nil {
		t.Errorf("bad output must not persist a cooldown, got %v", state.CooldownUntil)
	}
}

func TestChainToleratesCodeFence(t *testing.T) {
	st := newChainStore(t)
	fenced := &fakeProvider{name: "a", pdf: true, respond: func(int) (CompleteResponse, error) {
		return CompleteResponse{Text: "```json\n[{\"i\":1,\"s\":3}]\n```"}, nil
	}}
	chain := newTestChain(t, st, time.Now, nil, fenced)
	if _, err := chain.Complete(context.Background(), CompleteRequest{User: "u", JSONMode: true}); err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	if fenced.callCount() != 1 {
		t.Errorf("fenced JSON must be accepted, calls = %d", fenced.callCount())
	}
}

func TestChainRecordsCostFromSettings(t *testing.T) {
	st := newChainStore(t)
	good := okFake("paid", "respuesta")
	chain := newTestChain(t, st, time.Now, nil, good)

	if _, err := chain.Complete(context.Background(), CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	summary, err := st.MonthlyUsage(context.Background(), nil, time.Now().Format("2006-01"))
	if err != nil {
		t.Fatalf("MonthlyUsage() unexpected error: %v", err)
	}
	// prices 0.10 / 0.01 / 0.50 per 1M with 100/50/200 tokens.
	want := (100*0.10 + 50*0.01 + 200*0.50) / 1_000_000
	if diff := summary.CostUSD - want; diff < -1e-12 || diff > 1e-12 {
		t.Errorf("CostUSD = %v, want %v", summary.CostUSD, want)
	}
	if summary.TokensIn != 100 || summary.TokensCachedIn != 50 || summary.TokensOut != 200 {
		t.Errorf("tokens = %+v", summary)
	}
}

func TestChainAPIKeyNeverInLogs(t *testing.T) {
	st := newChainStore(t)
	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buffer, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	echoing := &fakeProvider{name: "a", pdf: true, respond: func(int) (CompleteResponse, error) {
		return CompleteResponse{}, &ProviderError{
			Provider: "a",
			Snippet:  "invalid key " + testAPIKey,
			Err:      ErrAuth,
		}
	}}
	healthy := okFake("b", "ok")
	chain := newTestChain(t, st, time.Now, nil, echoing, healthy)
	if _, err := chain.Complete(context.Background(), CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}

	logs := buffer.String()
	if logs == "" {
		t.Fatal("expected log output")
	}
	if strings.Contains(logs, testAPIKey) {
		t.Fatalf("logs leak the API key: %s", logs)
	}
	// The provider_state row must be sanitized too.
	state, err := st.GetProviderState(context.Background(), "a")
	if err != nil || state == nil {
		t.Fatalf("GetProviderState(a) = %v, %v", state, err)
	}
	if strings.Contains(state.LastError, testAPIKey) {
		t.Fatalf("provider_state leaks the API key: %s", state.LastError)
	}
}

func TestChainEmptyReturnsErrNoProvider(t *testing.T) {
	st := newChainStore(t)
	cfg := &ChainsConfig{Settings: map[string]ProviderSettings{}, Providers: map[string]Provider{}}
	chain := NewLLMChainProvider(cfg, nil, st, ChainOptions{})
	if _, err := chain.Complete(context.Background(), CompleteRequest{User: "u"}); !errors.Is(err, ErrNoProvider) {
		t.Fatalf("Complete() error = %v, want ErrNoProvider", err)
	}
	if chain.SupportsPDF() {
		t.Errorf("empty chain must not claim PDF support")
	}
}

func TestChainCallerCancelAborts(t *testing.T) {
	st := newChainStore(t)
	slow := &fakeProvider{name: "a", pdf: true, respond: func(int) (CompleteResponse, error) {
		time.Sleep(300 * time.Millisecond)
		return CompleteResponse{Text: "late"}, nil
	}}
	next := okFake("b", "ok")
	chain := newTestChain(t, st, time.Now, nil, slow, next)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := chain.Complete(ctx, CompleteRequest{User: "u"})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Complete() error = %v, want caller deadline", err)
	}
	if next.callCount() != 0 {
		t.Errorf("chain kept dialing providers after caller cancel: b=%d", next.callCount())
	}
}

func TestChainSkipsProviderWithoutPDFSupport(t *testing.T) {
	st := newChainStore(t)
	textOnly := &fakeProvider{name: "text", pdf: false, respond: func(int) (CompleteResponse, error) {
		t.Error("text-only provider must not receive a PDF request")
		return CompleteResponse{Text: "no"}, nil
	}}
	vision := okFake("vision", "ok")
	chain := newTestChain(t, st, time.Now, nil, textOnly, vision)
	response, err := chain.Complete(context.Background(), CompleteRequest{
		User: "lee el cv", PDF: []byte("%PDF-1.4"),
	})
	if err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	if response.Text != "ok" {
		t.Errorf("Text = %q", response.Text)
	}
}
