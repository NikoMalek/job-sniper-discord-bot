package llm

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"time"
)

// fakeClock is an injectable Clock for deterministic breaker and daily-reset tests.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// advanceTo moves the clock forward until it reaches target (UTC).
func (c *fakeClock) advanceTo(t *testing.T, target time.Time) {
	t.Helper()
	delta := target.Sub(c.Now())
	if delta < 0 {
		t.Fatalf("fakeClock target %s is before current %s", target.Format(time.RFC3339), c.Now().Format(time.RFC3339))
	}
	c.Advance(delta)
}

const testBaseTime = "2026-12-26T15:04:05Z"

func baseTestTime(t *testing.T) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, testBaseTime)
	if err != nil {
		t.Fatalf("parse base test time: %v", err)
	}
	return parsed
}

// captureLogs redirects the default slog logger to a buffer so tests can assert
// that API keys never reach the logs.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buffer, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buffer
}

func openAIResponder(status int, body string, headers map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for name, value := range headers {
			w.Header().Set(name, value)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func openAIResponseJSON(text string) string {
	return fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":%q}}]}`, text)
}

func geminiResponseJSON(text string) string {
	return fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"text":%q}]}}]}`, text)
}

func testProvider(id string, kind Kind, baseURL, model, apiKey string, supportsPDF bool) ProviderConfig {
	return ProviderConfig{
		ID:          id,
		Kind:        kind,
		BaseURL:     baseURL,
		Model:       model,
		APIKey:      apiKey,
		SupportsPDF: supportsPDF,
	}
}

func newTestChain(t *testing.T, clock Clock, configs ...ProviderConfig) *ChainClient {
	t.Helper()
	chain, err := NewChain(configs, Options{Clock: clock, Name: "TEST_CHAIN"})
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}
	return chain
}

func requireCompleteSuccess(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("Complete returned unexpected error: %v", err)
	}
}
