package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestAnthropic(t *testing.T, handler http.HandlerFunc, mutate func(*AnthropicConfig)) *AnthropicProvider {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg := AnthropicConfig{
		Name:        "test_anthropic",
		BaseURL:     server.URL,
		Model:       "claude-haiku-5-5",
		APIKey:      testAPIKey,
		SupportsPDF: true,
		Timeout:     2 * time.Second,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	provider, err := NewAnthropic(cfg)
	if err != nil {
		t.Fatalf("NewAnthropic() unexpected error: %v", err)
	}
	return provider
}

func TestAnthropicSuccess(t *testing.T) {
	var gotVersion, gotKey string
	var gotBody map[string]any
	provider := newTestAnthropic(t, func(w http.ResponseWriter, r *http.Request) {
		gotVersion = r.Header.Get("anthropic-version")
		gotKey = r.Header.Get("x-api-key")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "claude-haiku-5-5",
			"content": []map[string]any{
				{"type": "text", "text": `[{"i":1,"s":5}]`},
			},
			"usage": map[string]int{
				"input_tokens":            150,
				"cache_read_input_tokens": 20,
				"output_tokens":           12,
			},
			"stop_reason": "end_turn",
		})
	}, nil)

	response, err := provider.Complete(context.Background(), CompleteRequest{
		System: "sys", User: "user", MaxOutTokens: 42, JSONMode: true,
	})
	if err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	if response.Text != `[{"i":1,"s":5}]` {
		t.Errorf("Text = %q", response.Text)
	}
	if response.TokensIn != 150 || response.TokensCachedIn != 20 || response.TokensOut != 12 {
		t.Errorf("usage = %v", response)
	}
	if gotVersion != AnthropicVersion {
		t.Errorf("anthropic-version = %q", gotVersion)
	}
	if gotKey != testAPIKey {
		t.Errorf("x-api-key = %q", gotKey)
	}
	if gotBody["model"] != "claude-haiku-5-5" {
		t.Errorf("model = %v", gotBody["model"])
	}
	if gotBody["max_tokens"].(float64) != 42 {
		t.Errorf("max_tokens = %v", gotBody["max_tokens"])
	}
	if gotBody["system"] != "sys" {
		t.Errorf("system = %v", gotBody["system"])
	}
	if _, hasThinking := gotBody["thinking"]; hasThinking {
		t.Errorf("thinking must never be sent, got %v", gotBody["thinking"])
	}
}

func TestAnthropicPDFDocumentBlock(t *testing.T) {
	var gotBody map[string]any
	provider := newTestAnthropic(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]any{{"type": "text", "text": "ok"}},
		})
	}, nil)

	pdf := []byte("%PDF-1.4 cv")
	if _, err := provider.Complete(context.Background(), CompleteRequest{User: "lee", PDF: pdf}); err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	messages := gotBody["messages"].([]any)
	content := messages[0].(map[string]any)["content"].([]any)
	document := content[0].(map[string]any)
	if document["type"] != "document" {
		t.Errorf("first block type = %v, want document", document["type"])
	}
	source := document["source"].(map[string]any)
	if source["type"] != "base64" || source["media_type"] != "application/pdf" {
		t.Errorf("source = %v", source)
	}
	if source["data"] != base64.StdEncoding.EncodeToString(pdf) {
		t.Errorf("pdf data mismatch")
	}
	if content[1].(map[string]any)["text"] != "lee" {
		t.Errorf("text block = %v", content[1])
	}
}

func TestAnthropicTypedErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   error
	}{
		{"401", http.StatusUnauthorized, ErrAuth},
		{"403", http.StatusForbidden, ErrAuth},
		{"402", http.StatusPaymentRequired, ErrNoCredit},
		{"429", http.StatusTooManyRequests, ErrRateLimit},
		{"529 overloaded", 529, ErrServer},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := newTestAnthropic(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
			}, nil)
			_, err := provider.Complete(context.Background(), CompleteRequest{User: "u"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("Complete() error = %v, want %v", err, tc.want)
			}
			var providerErr *ProviderError
			if !errors.As(err, &providerErr) || providerErr.RetryAfter != 3*time.Second {
				t.Errorf("RetryAfter = %v, want 3s", providerErr)
			}
		})
	}
}

func TestAnthropicTimeoutAndBadOutput(t *testing.T) {
	timeoutProvider := newTestAnthropic(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	}, func(cfg *AnthropicConfig) {
		cfg.Timeout = 100 * time.Millisecond
	})
	if _, err := timeoutProvider.Complete(context.Background(), CompleteRequest{User: "u"}); !errors.Is(err, ErrTimeout) {
		t.Fatalf("timeout error = %v, want ErrTimeout", err)
	}

	badProvider := newTestAnthropic(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"content":[]}`))
	}, nil)
	if _, err := badProvider.Complete(context.Background(), CompleteRequest{User: "u"}); !errors.Is(err, ErrBadOutput) {
		t.Fatalf("bad output error = %v, want ErrBadOutput", err)
	}
}

func TestAnthropicKeyNeverInErrors(t *testing.T) {
	provider := newTestAnthropic(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid x-api-key ` + testAPIKey + `"}}`))
	}, nil)
	_, err := provider.Complete(context.Background(), CompleteRequest{User: "u"})
	if err == nil {
		t.Fatal("Complete() expected error")
	}
	if strings.Contains(err.Error(), testAPIKey) {
		t.Fatalf("error leaks API key: %v", err)
	}
}
