package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testAPIKey = "sk-test-key-1234567890abcdef"

func newTestOpenAICompat(t *testing.T, handler http.HandlerFunc, mutate func(*OpenAICompatConfig)) *OpenAICompatProvider {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg := OpenAICompatConfig{
		Name:    "test_compat",
		BaseURL: server.URL,
		Model:   "test-model",
		APIKey:  testAPIKey,
		Timeout: 2 * time.Second,
	}
	if mutate != nil {
		mute(&cfg, mutate)
	}
	provider, err := NewOpenAICompat(cfg)
	if err != nil {
		t.Fatalf("NewOpenAICompat() unexpected error: %v", err)
	}
	return provider
}

func mute(cfg *OpenAICompatConfig, mutate func(*OpenAICompatConfig)) { mutate(cfg) }

func TestOpenAICompatSuccess(t *testing.T) {
	var gotAuth string
	var gotBody map[string]any
	provider := newTestOpenAICompat(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "served-model",
			"choices": []map[string]any{
				{"message": map[string]string{"content": `[{"i":1,"s":4}]`}, "finish_reason": "stop"},
			},
			"usage": map[string]any{
				"prompt_tokens":           120,
				"completion_tokens":       30,
				"prompt_cache_hit_tokens": 40,
			},
		})
	}, nil)

	response, err := provider.Complete(context.Background(), CompleteRequest{
		System: "sistema", User: "usuario", MaxOutTokens: 42, JSONMode: true,
	})
	if err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	if response.Text != `[{"i":1,"s":4}]` {
		t.Errorf("Text = %q", response.Text)
	}
	if response.TokensIn != 120 || response.TokensOut != 30 || response.TokensCachedIn != 40 {
		t.Errorf("usage = in %d cached %d out %d", response.TokensIn, response.TokensCachedIn, response.TokensOut)
	}
	if response.Model != "served-model" {
		t.Errorf("Model = %q", response.Model)
	}
	if gotAuth != "Bearer "+testAPIKey {
		t.Errorf("Authorization header = %q", gotAuth)
	}
	if gotBody["stream"] != false {
		t.Errorf("stream = %v, want false", gotBody["stream"])
	}
	if gotBody["max_tokens"].(float64) != 42 {
		t.Errorf("max_tokens = %v", gotBody["max_tokens"])
	}
	format, _ := gotBody["response_format"].(map[string]any)
	if format == nil || format["type"] != "json_object" {
		t.Errorf("response_format = %v, want json_object", gotBody["response_format"])
	}
}

func TestOpenAICompatRequestShape(t *testing.T) {
	var gotBody map[string]any
	provider := newTestOpenAICompat(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(openAISuccess(`{"ok":true}`))
	}, func(cfg *OpenAICompatConfig) {
		cfg.DisableThinking = true
		cfg.ExtraBody = map[string]any{"chat_template_kwargs": map[string]any{"thinking": false}}
	})

	_, err := provider.Complete(context.Background(), CompleteRequest{User: "hola"})
	if err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	thinking, ok := gotBody["thinking"].(map[string]any)
	if !ok || thinking["type"] != "disabled" {
		t.Errorf("thinking = %v, want disabled", gotBody["thinking"])
	}
	if _, ok := gotBody["chat_template_kwargs"]; !ok {
		t.Errorf("extra body not merged: %v", gotBody)
	}
	if _, ok := gotBody["response_format"]; ok {
		t.Errorf("response_format sent without JSONMode: %v", gotBody["response_format"])
	}
}

func openAISuccess(content string) map[string]any {
	return map[string]any{
		"model":   "test-model",
		"choices": []map[string]any{{"message": map[string]string{"content": content}}},
		"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5},
	}
}

func TestOpenAICompatTypedErrors(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		retryAfter string
		want       error
	}{
		{"401", http.StatusUnauthorized, `{"error":"bad key"}`, "", ErrAuth},
		{"403", http.StatusForbidden, `{"error":"forbidden"}`, "", ErrAuth},
		{"402", http.StatusPaymentRequired, `{"error":"no credit"}`, "", ErrNoCredit},
		{"429", http.StatusTooManyRequests, `{"error":"slow down"}`, "7", ErrRateLimit},
		{"500", http.StatusInternalServerError, `{"error":"boom"}`, "", ErrServer},
		{"503", http.StatusServiceUnavailable, `upstream unavailable`, "", ErrServer},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := newTestOpenAICompat(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}, nil)

			_, err := provider.Complete(context.Background(), CompleteRequest{User: "hola"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("Complete() error = %v, want %v", err, tc.want)
			}
			var providerErr *ProviderError
			if !errors.As(err, &providerErr) {
				t.Fatalf("error is not *ProviderError: %T", err)
			}
			if providerErr.StatusCode != tc.status {
				t.Errorf("StatusCode = %d, want %d", providerErr.StatusCode, tc.status)
			}
			if tc.retryAfter != "" && providerErr.RetryAfter != 7*time.Second {
				t.Errorf("RetryAfter = %s, want 7s", providerErr.RetryAfter)
			}
		})
	}
}

func TestOpenAICompatTimeout(t *testing.T) {
	provider := newTestOpenAICompat(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	}, func(cfg *OpenAICompatConfig) {
		cfg.Timeout = 100 * time.Millisecond
	})

	_, err := provider.Complete(context.Background(), CompleteRequest{User: "hola"})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("Complete() error = %v, want ErrTimeout", err)
	}
}

func TestOpenAICompatInvalidJSONBody(t *testing.T) {
	provider := newTestOpenAICompat(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`not json at all`))
	}, nil)

	_, err := provider.Complete(context.Background(), CompleteRequest{User: "hola"})
	if !errors.Is(err, ErrBadOutput) {
		t.Fatalf("Complete() error = %v, want ErrBadOutput", err)
	}
}

func TestOpenAICompatEmptyContentIsBadOutput(t *testing.T) {
	provider := newTestOpenAICompat(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]string{"content": ""}}},
		})
	}, nil)

	_, err := provider.Complete(context.Background(), CompleteRequest{User: "hola"})
	if !errors.Is(err, ErrBadOutput) {
		t.Fatalf("Complete() error = %v, want ErrBadOutput", err)
	}
}

func TestOpenAICompatRejectsPDF(t *testing.T) {
	provider := newTestOpenAICompat(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("server must not be called for PDF requests")
	}, nil)

	_, err := provider.Complete(context.Background(), CompleteRequest{User: "hola", PDF: []byte("%PDF-1.4")})
	if err == nil || strings.Contains(err.Error(), testAPIKey) {
		t.Fatalf("Complete() error = %v, want PDF rejection without key", err)
	}
}

func TestOpenAICompatAPIKeyNeverInErrors(t *testing.T) {
	provider := newTestOpenAICompat(t, func(w http.ResponseWriter, r *http.Request) {
		// Malicious echo of the header in the body: redaction must win.
		_, _ = w.Write([]byte(`{"error":"invalid key ` + testAPIKey + `"}`))
	}, nil)

	_, err := provider.Complete(context.Background(), CompleteRequest{User: "hola"})
	if err == nil {
		t.Fatal("Complete() expected error")
	}
	if strings.Contains(err.Error(), testAPIKey) {
		t.Fatalf("error leaks API key: %v", err)
	}
}
