package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestOpenAICompatRequestShape(t *testing.T) {
	captureLogs(t)
	const apiKey = "sk-openai-shape"
	var captured openAIChatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %s, want /chat/completions", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+apiKey {
			t.Errorf("Authorization = %q, want Bearer header", got)
		}
		if strings.Contains(r.URL.String(), apiKey) {
			t.Errorf("API key leaked into the URL: %s", r.URL.String())
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &captured); err != nil {
			t.Errorf("decode request: %v", err)
		}
		_, _ = w.Write([]byte(openAIResponseJSON("openai says hi")))
	}))
	defer server.Close()

	provider := newOpenAICompatProvider(
		testProvider("OPENAI", KindOpenAICompat, server.URL, "claude-3-5-sonnet", apiKey, true),
		server.Client(), defaultMaxBodyBytes,
	)
	response, err := provider.Complete(context.Background(), Request{
		SystemPrompt: "eres un asistente",
		UserPrompt:   "hola",
		JSONMode:     true,
		MaxTokens:    256,
		Temperature:  0.2,
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if response.Text != "openai says hi" {
		t.Errorf("Text = %q", response.Text)
	}
	if response.Provider != "OPENAI" || response.Model != "claude-3-5-sonnet" {
		t.Errorf("Response = %+v, want OPENAI/claude-3-5-sonnet", response)
	}
	if response.Usage.Reported {
		t.Errorf("Usage = %+v, want unreported when provider omits token metadata", response.Usage)
	}

	if captured.Model != "claude-3-5-sonnet" {
		t.Errorf("model = %q", captured.Model)
	}
	if len(captured.Messages) != 2 {
		t.Fatalf("messages = %+v, want system+user", captured.Messages)
	}
	if captured.Messages[0].Role != "system" || captured.Messages[0].Content != "eres un asistente" {
		t.Errorf("system message = %+v", captured.Messages[0])
	}
	if captured.Messages[1].Role != "user" || captured.Messages[1].Content != "hola" {
		t.Errorf("user message = %+v", captured.Messages[1])
	}
	if captured.MaxTokens != 256 {
		t.Errorf("max_tokens = %d, want 256", captured.MaxTokens)
	}
	if captured.ChatTemplateKwargs != nil {
		t.Errorf("chat_template_kwargs = %+v, want omitted when unset", captured.ChatTemplateKwargs)
	}
	if captured.Temperature == nil || *captured.Temperature != 0.2 {
		t.Errorf("temperature = %v, want 0.2", captured.Temperature)
	}
	if captured.ResponseFormat == nil || captured.ResponseFormat.Type != "json_object" {
		t.Errorf("response_format = %+v, want json_object (JSONMode)", captured.ResponseFormat)
	}
}

func TestOpenAICompatParsesReportedTokenUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":12,"completion_tokens":7,"total_tokens":19}}`)
	}))
	defer server.Close()

	provider := newOpenAICompatProvider(
		testProvider("OPENAI", KindOpenAICompat, server.URL, "model", "", false),
		server.Client(), defaultMaxBodyBytes,
	)
	response, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	want := (TokenUsage{PromptTokens: 12, CompletionTokens: 7, TotalTokens: 19, Reported: true})
	if response.Usage != want {
		t.Fatalf("Usage = %+v, want %+v", response.Usage, want)
	}
}

func TestOpenAICompatThinkingOptionIsOnlySentWhenExplicit(t *testing.T) {
	captureLogs(t)
	for _, enabled := range []bool{false, true} {
		t.Run(strconv.FormatBool(enabled), func(t *testing.T) {
			var captured openAIChatRequest
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(body, &captured); err != nil {
					t.Errorf("decode request: %v", err)
				}
				_, _ = w.Write([]byte(openAIResponseJSON("ok")))
			}))
			defer server.Close()

			config := testProvider("CLAUDE", KindOpenAICompat, server.URL, "claude-3-5-sonnet", "", false)
			config.Thinking = &enabled
			provider := newOpenAICompatProvider(config, server.Client(), defaultMaxBodyBytes)
			if _, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if captured.ChatTemplateKwargs == nil {
				t.Fatal("chat_template_kwargs omitted when thinking was explicitly configured")
			}
			if captured.ChatTemplateKwargs.EnableThinking != enabled {
				t.Errorf("enable_thinking = %t, want %t", captured.ChatTemplateKwargs.EnableThinking, enabled)
			}
		})
	}
}

func TestOpenAICompatOmitsOptionalFieldsAndKey(t *testing.T) {
	captureLogs(t)
	var captured openAIChatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("Authorization header set without an API key")
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &captured)
		_, _ = w.Write([]byte(openAIResponseJSON("ok")))
	}))
	defer server.Close()

	provider := newOpenAICompatProvider(
		testProvider("NOKEY", KindOpenAICompat, server.URL, "local-model", "", false),
		server.Client(), defaultMaxBodyBytes,
	)
	if _, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if len(captured.Messages) != 1 || captured.Messages[0].Role != "user" {
		t.Errorf("messages = %+v, want only the user message", captured.Messages)
	}
	if captured.ResponseFormat != nil {
		t.Errorf("response_format = %+v, want omitted", captured.ResponseFormat)
	}
	if captured.Temperature != nil {
		t.Errorf("temperature = %v, want omitted", captured.Temperature)
	}
	if captured.MaxTokens != 0 {
		t.Errorf("max_tokens = %d, want omitted", captured.MaxTokens)
	}
}

func TestOpenAICompatTrailingSlashBaseURL(t *testing.T) {
	captureLogs(t)
	var path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_, _ = w.Write([]byte(openAIResponseJSON("ok")))
	}))
	defer server.Close()

	provider := newOpenAICompatProvider(
		testProvider("SLASH", KindOpenAICompat, server.URL+"/", "m", "k", false),
		server.Client(), defaultMaxBodyBytes,
	)
	if _, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if path != "/chat/completions" {
		t.Errorf("path = %q, want /chat/completions (no double slash)", path)
	}
}

func TestOpenAICompatQuotaDetection(t *testing.T) {
	captureLogs(t)
	server := httptest.NewServer(openAIResponder(
		http.StatusTooManyRequests,
		`{"error":{"message":"You exceeded your current quota","code":"insufficient_quota"}}`,
		nil,
	))
	defer server.Close()

	provider := newOpenAICompatProvider(
		testProvider("QUOTA", KindOpenAICompat, server.URL, "m", "k", false),
		server.Client(), defaultMaxBodyBytes,
	)
	_, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"})
	var providerErr *ProviderError
	if !errors.As(err, &providerErr) {
		t.Fatalf("error = %v, want *ProviderError", err)
	}
	if !providerErr.DailyQuota || !providerErr.Retryable {
		t.Errorf("flags retryable=%t dailyQuota=%t, want both true", providerErr.Retryable, providerErr.DailyQuota)
	}
	if providerErr.Status != http.StatusTooManyRequests {
		t.Errorf("status = %d", providerErr.Status)
	}
}

func TestOpenAICompatInvalidResponse(t *testing.T) {
	captureLogs(t)
	cases := []struct {
		name string
		body string
	}{
		{name: "malformed json", body: `{"choices":`},
		{name: "no choices", body: `{"id":"x"}`},
		{name: "empty content", body: `{"choices":[{"message":{"content":"   "}}]}`},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			server := httptest.NewServer(openAIResponder(http.StatusOK, testCase.body, nil))
			defer server.Close()
			provider := newOpenAICompatProvider(
				testProvider("BAD", KindOpenAICompat, server.URL, "m", "k", false),
				server.Client(), defaultMaxBodyBytes,
			)
			_, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"})
			if !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("error = %v, want ErrInvalidResponse", err)
			}
		})
	}
}

func TestOpenAICompatBodyLimit(t *testing.T) {
	captureLogs(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
	}))
	defer server.Close()

	provider := newOpenAICompatProvider(
		testProvider("HUGE", KindOpenAICompat, server.URL, "m", "k", false),
		server.Client(), 1024,
	)
	_, err := provider.Complete(context.Background(), Request{UserPrompt: "hola"})
	if err == nil {
		t.Fatal("Complete returned nil error, want body limit error")
	}
	if !strings.Contains(err.Error(), "byte limit") {
		t.Errorf("error = %v, want body limit message", err)
	}
}
