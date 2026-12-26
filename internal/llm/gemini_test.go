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

func newTestGemini(t *testing.T, handler http.HandlerFunc, mutate func(*GeminiConfig)) *GeminiProvider {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg := GeminiConfig{
		Name:        "test_gemini",
		BaseURL:     server.URL,
		Model:       "gemini-3.1-flash-lite",
		APIKey:      testAPIKey,
		SupportsPDF: true,
		Timeout:     2 * time.Second,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	provider, err := NewGemini(cfg)
	if err != nil {
		t.Fatalf("NewGemini() unexpected error: %v", err)
	}
	return provider
}

func TestGeminiSuccess(t *testing.T) {
	var gotKey string
	var gotPath string
	var gotBody map[string]any
	provider := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-goog-api-key")
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{
				{"content": map[string]any{
					"parts": []map[string]string{{"text": `[{"i":1},{"i":2}]`}},
				}, "finishReason": "STOP"},
			},
			"usageMetadata": map[string]int{
				"promptTokenCount":        200,
				"cachedContentTokenCount": 50,
				"candidatesTokenCount":    25,
			},
		})
	}, nil)

	response, err := provider.Complete(context.Background(), CompleteRequest{
		System: "sys", User: "user", MaxOutTokens: 54, JSONMode: true,
	})
	if err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	if response.Text != `[{"i":1},{"i":2}]` {
		t.Errorf("Text = %q", response.Text)
	}
	if response.TokensIn != 200 || response.TokensCachedIn != 50 || response.TokensOut != 25 {
		t.Errorf("usage = %v", response)
	}
	if gotKey != testAPIKey {
		t.Errorf("x-goog-api-key = %q", gotKey)
	}
	if !strings.HasSuffix(gotPath, "/v1beta/models/gemini-3.1-flash-lite:generateContent") {
		t.Errorf("path = %q", gotPath)
	}
	config := gotBody["generationConfig"].(map[string]any)
	if config["maxOutputTokens"].(float64) != 54 {
		t.Errorf("maxOutputTokens = %v", config["maxOutputTokens"])
	}
	if config["responseMimeType"] != "application/json" {
		t.Errorf("responseMimeType = %v", config["responseMimeType"])
	}
	system := gotBody["systemInstruction"].(map[string]any)
	parts := system["parts"].([]any)
	if parts[0].(map[string]any)["text"] != "sys" {
		t.Errorf("systemInstruction = %v", system)
	}
}

func TestGeminiThinkingConfigDefaults(t *testing.T) {
	// 2.5 family: budget 0.
	var bodies []map[string]any
	provider := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{{"content": map[string]any{
				"parts": []map[string]string{{"text": "x"}},
			}}},
		})
	}, func(cfg *GeminiConfig) {
		cfg.Model = "gemini-2.5-flash-lite"
		cfg.ThinkingBudget = intPtr(0)
	})
	if _, err := provider.Complete(context.Background(), CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	config := bodies[0]["generationConfig"].(map[string]any)
	thinking := config["thinkingConfig"].(map[string]any)
	if thinking["thinkingBudget"].(float64) != 0 {
		t.Errorf("thinkingBudget = %v, want 0", thinking["thinkingBudget"])
	}

	// Gemini 3 family: thinkingLevel minimal (the env loader sets it; here we
	// check the adapter serializes it).
	provider = newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{{"content": map[string]any{
				"parts": []map[string]string{{"text": "x"}},
			}}},
		})
	}, func(cfg *GeminiConfig) {
		cfg.ThinkingLevel = "minimal"
	})
	if _, err := provider.Complete(context.Background(), CompleteRequest{User: "u"}); err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	config = bodies[1]["generationConfig"].(map[string]any)
	thinking = config["thinkingConfig"].(map[string]any)
	if thinking["thinkingLevel"] != "minimal" {
		t.Errorf("thinkingLevel = %v, want minimal", thinking["thinkingLevel"])
	}
}

func TestGeminiFlexTierAndPDF(t *testing.T) {
	var gotBody map[string]any
	provider := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidates": []map[string]any{{"content": map[string]any{
				"parts": []map[string]string{{"text": "ok"}},
			}}},
		})
	}, func(cfg *GeminiConfig) {
		cfg.ServiceTier = "flex"
	})

	pdf := []byte("%PDF-1.4 test")
	if _, err := provider.Complete(context.Background(), CompleteRequest{User: "lee", PDF: pdf}); err != nil {
		t.Fatalf("Complete() unexpected error: %v", err)
	}
	if gotBody["serviceTier"] != "flex" {
		t.Errorf("serviceTier = %v, want flex (TODO(verificar) placement)", gotBody["serviceTier"])
	}
	contents := gotBody["contents"].([]any)
	parts := contents[0].(map[string]any)["parts"].([]any)
	inline := parts[0].(map[string]any)["inlineData"].(map[string]any)
	if inline["mimeType"] != "application/pdf" {
		t.Errorf("mimeType = %v", inline["mimeType"])
	}
	if inline["data"] != base64.StdEncoding.EncodeToString(pdf) {
		t.Errorf("inline data mismatch")
	}
	if parts[1].(map[string]any)["text"] != "lee" {
		t.Errorf("text part = %v", parts[1])
	}
}

func intPtr(v int) *int { return &v }

func TestGeminiTypedErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   error
	}{
		{"401", http.StatusUnauthorized, ErrAuth},
		{"403", http.StatusForbidden, ErrAuth},
		{"402", http.StatusPaymentRequired, ErrNoCredit},
		{"429", http.StatusTooManyRequests, ErrRateLimit},
		{"500", http.StatusInternalServerError, ErrServer},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":{"code":500,"message":"quota exceeded","status":"RESOURCE_EXHAUSTED"}}`))
			}, nil)
			_, err := provider.Complete(context.Background(), CompleteRequest{User: "u"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("Complete() error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestGeminiTimeoutAndBadOutput(t *testing.T) {
	timeoutProvider := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	}, func(cfg *GeminiConfig) {
		cfg.Timeout = 100 * time.Millisecond
	})
	if _, err := timeoutProvider.Complete(context.Background(), CompleteRequest{User: "u"}); !errors.Is(err, ErrTimeout) {
		t.Fatalf("timeout error = %v, want ErrTimeout", err)
	}

	badProvider := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html>no</html>`))
	}, nil)
	if _, err := badProvider.Complete(context.Background(), CompleteRequest{User: "u"}); !errors.Is(err, ErrBadOutput) {
		t.Fatalf("bad output error = %v, want ErrBadOutput", err)
	}
}

func TestGeminiKeyNeverInErrors(t *testing.T) {
	provider := newTestGemini(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`API key ` + testAPIKey + ` not valid`))
	}, nil)
	_, err := provider.Complete(context.Background(), CompleteRequest{User: "u"})
	if err == nil {
		t.Fatal("Complete() expected error")
	}
	if strings.Contains(err.Error(), testAPIKey) {
		t.Fatalf("error leaks API key: %v", err)
	}
}
