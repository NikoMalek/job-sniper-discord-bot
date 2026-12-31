package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestGeminiRequestShape(t *testing.T) {
	captureLogs(t)
	const apiKey = "gemini-secret-shape"
	var captured geminiGenerateRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/v1beta/models/gemini-1.5-pro:generateContent" {
			t.Errorf("path = %s", r.URL.Path)
		}
		// The key must travel in the header, never in the query string.
		if got := r.Header.Get("x-goog-api-key"); got != apiKey {
			t.Errorf("x-goog-api-key = %q, want the configured key", got)
		}
		if r.URL.RawQuery != "" {
			t.Errorf("gemini request leaked query parameters (possible key leak): %s", r.URL.String())
		}
		if strings.Contains(r.URL.String(), apiKey) {
			t.Errorf("API key leaked into the URL: %s", r.URL.String())
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &captured); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, _ = w.Write([]byte(geminiResponseJSON("gemini dice hola")))
	}))
	defer server.Close()

	provider := newGeminiProvider(
		testProvider("GEMINI", KindGemini, server.URL, "gemini-1.5-pro", apiKey, true),
		server.Client(), defaultMaxBodyBytes,
	)
	response, err := provider.Complete(context.Background(), Request{
		SystemPrompt: "responde en español",
		UserPrompt:   "hola",
		JSONMode:     true,
		MaxTokens:    512,
		Temperature:  0.7,
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if response.Text != "gemini dice hola" {
		t.Errorf("Text = %q", response.Text)
	}
	if response.Provider != "GEMINI" || response.Model != "gemini-1.5-pro" {
		t.Errorf("Response = %+v", response)
	}

	if captured.SystemInstruction == nil || len(captured.SystemInstruction.Parts) != 1 ||
		captured.SystemInstruction.Parts[0].Text != "responde en español" {
		t.Errorf("systemInstruction = %+v", captured.SystemInstruction)
	}
	if len(captured.Contents) != 1 || captured.Contents[0].Role != "user" ||
		len(captured.Contents[0].Parts) != 1 || captured.Contents[0].Parts[0].Text != "hola" {
		t.Errorf("contents = %+v", captured.Contents)
	}
	if captured.GenerationConfig == nil {
		t.Fatal("generationConfig = nil, want set")
	}
	if captured.GenerationConfig.ResponseMIMEType != "application/json" {
		t.Errorf("responseMimeType = %q, want application/json (JSONMode)", captured.GenerationConfig.ResponseMIMEType)
	}
	if captured.GenerationConfig.MaxOutputTokens != 512 {
		t.Errorf("maxOutputTokens = %d, want 512", captured.GenerationConfig.MaxOutputTokens)
	}
	if captured.GenerationConfig.Temperature == nil || *captured.GenerationConfig.Temperature != 0.7 {
		t.Errorf("temperature = %v, want 0.7", captured.GenerationConfig.Temperature)
	}
}

func TestGeminiConcatenatesParts(t *testing.T) {
	captureLogs(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"parte1 "},{"text":"parte2"}]}}]}`))
	}))
	defer server.Close()

	provider := newGeminiProvider(
		testProvider("GEMINI", KindGemini, server.URL, "m", "k", false),
		server.Client(), defaultMaxBodyBytes,
	)
	response, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if response.Text != "parte1 parte2" {
		t.Errorf("Text = %q, want concatenated parts", response.Text)
	}
	if response.Usage.Reported {
		t.Errorf("Usage = %+v, want unreported when provider omits token metadata", response.Usage)
	}
}

func TestGeminiParsesReportedTokenUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}],"usageMetadata":{"promptTokenCount":8,"candidatesTokenCount":4,"totalTokenCount":12}}`)
	}))
	defer server.Close()

	provider := newGeminiProvider(
		testProvider("GEMINI", KindGemini, server.URL, "model", "", false),
		server.Client(), defaultMaxBodyBytes,
	)
	response, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	want := (TokenUsage{PromptTokens: 8, CompletionTokens: 4, TotalTokens: 12, Reported: true})
	if response.Usage != want {
		t.Fatalf("Usage = %+v, want %+v", response.Usage, want)
	}
}

func TestGeminiQuotaDetection(t *testing.T) {
	captureLogs(t)
	server := httptest.NewServer(openAIResponder(
		http.StatusTooManyRequests,
		`{"error":{"message":"You exceeded your current quota","status":"RESOURCE_EXHAUSTED"}}`,
		map[string]string{"Retry-After": "90"},
	))
	defer server.Close()

	provider := newGeminiProvider(
		testProvider("QUOTA", KindGemini, server.URL, "m", "k", false),
		server.Client(), defaultMaxBodyBytes,
	)
	_, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"})
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) {
		t.Fatalf("error = %v, want *ProviderError", err)
	}
	if !providerErr.DailyQuota {
		t.Error("DailyQuota = false, want true for RESOURCE_EXHAUSTED")
	}
	if providerErr.RetryAfter.Seconds() != 90 {
		t.Errorf("RetryAfter = %v, want 90s", providerErr.RetryAfter)
	}
}

func TestGeminiPlainRateLimitIsRetryableNotDaily(t *testing.T) {
	captureLogs(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"Resource has been exhausted on a per-minute basis"}}`))
	}))
	defer server.Close()

	provider := newGeminiProvider(
		testProvider("RPM", KindGemini, server.URL, "m", "k", false),
		server.Client(), defaultMaxBodyBytes,
	)
	_, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"})
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) {
		t.Fatalf("error = %v, want *ProviderError", err)
	}
	if !providerErr.Retryable {
		t.Error("Retryable = false, want true")
	}
}

func TestGeminiInvalidResponse(t *testing.T) {
	captureLogs(t)
	cases := []struct {
		name string
		body string
	}{
		{name: "malformed json", body: `{"candidates":`},
		{name: "no candidates", body: `{"promptFeedback":{}}`},
		{name: "empty parts", body: `{"candidates":[{"content":{"parts":[]}}]}`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(openAIResponder(http.StatusOK, testCase.body, nil))
			defer server.Close()
			provider := newGeminiProvider(
				testProvider("BAD", KindGemini, server.URL, "m", "k", false),
				server.Client(), defaultMaxBodyBytes,
			)
			_, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"})
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("error = %v, want ErrInvalidResponse", err)
			}
		})
	}
}
