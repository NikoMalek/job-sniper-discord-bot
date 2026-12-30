package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func envMap(values map[string]string) EnvLookup {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestLoadChainEmptyIsNotAnError(t *testing.T) {
	cases := []struct {
		name   string
		values map[string]string
	}{
		{name: "unset", values: map[string]string{}},
		{name: "empty", values: map[string]string{"LLM_CHAIN": ""}},
		{name: "whitespace", values: map[string]string{"LLM_CHAIN": "   "}},
		{name: "only commas", values: map[string]string{"LLM_CHAIN": " , , "}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			configs, err := LoadChain(context.Background(), "LLM_CHAIN", envMap(testCase.values))
			if err != nil {
				t.Fatalf("LoadChain returned error: %v", err)
			}
			if len(configs) != 0 {
				t.Fatalf("LoadChain returned %d configs, want 0", len(configs))
			}
		})
	}
}

func TestLoadChainParsesEntries(t *testing.T) {
	values := map[string]string{
		"LLM_CHAIN":                " primary , secondary ,PRIMARY",
		"LLM_PRIMARY_KIND":         "openai_compat",
		"LLM_PRIMARY_BASE_URL":     "https://api.example.com/v1/",
		"LLM_PRIMARY_MODEL":        "claude-3-5-sonnet",
		"LLM_PRIMARY_API_KEY":      "sk-primary",
		"LLM_PRIMARY_SUPPORTS_PDF": "true",
		"LLM_SECONDARY_KIND":       "gemini",
		"LLM_SECONDARY_MODEL":      "gemini-1.5-pro",
		"LLM_SECONDARY_API_KEY":    "gem-key",
		"LLM_SECONDARY_THINKING":   "  ",
	}
	configs, err := LoadChain(context.Background(), "LLM_CHAIN", envMap(values))
	if err != nil {
		t.Fatalf("LoadChain: %v", err)
	}
	if len(configs) != 2 {
		t.Fatalf("LoadChain returned %d configs, want 2 (duplicates deduped)", len(configs))
	}

	primary := configs[0]
	if primary.ID != "PRIMARY" {
		t.Errorf("primary ID = %q, want PRIMARY", primary.ID)
	}
	if primary.Kind != KindOpenAICompat {
		t.Errorf("primary kind = %q, want openai_compat", primary.Kind)
	}
	if primary.BaseURL != "https://api.example.com/v1/" {
		t.Errorf("primary base URL = %q", primary.BaseURL)
	}
	if primary.Model != "claude-3-5-sonnet" {
		t.Errorf("primary model = %q", primary.Model)
	}
	if primary.APIKey != "sk-primary" {
		t.Errorf("primary API key mismatch")
	}
	if !primary.SupportsPDF {
		t.Error("primary SupportsPDF = false, want true")
	}

	secondary := configs[1]
	if secondary.Kind != KindGemini {
		t.Errorf("secondary kind = %q, want gemini", secondary.Kind)
	}
	if secondary.BaseURL != DefaultGeminiBaseURL {
		t.Errorf("secondary base URL = %q, want gemini default", secondary.BaseURL)
	}
	if secondary.SupportsPDF {
		t.Error("secondary SupportsPDF = true, want false (unset)")
	}
	if secondary.Thinking != nil {
		t.Errorf("secondary Thinking = %v, want nil when unset", *secondary.Thinking)
	}
}

func TestLoadChainParsesOptionalThinking(t *testing.T) {
	for _, testCase := range []struct {
		value string
		want  bool
	}{
		{value: "false", want: false},
		{value: "true", want: true},
	} {
		t.Run(testCase.value, func(t *testing.T) {
			configs, err := LoadChain(context.Background(), "LLM_CHAIN", envMap(map[string]string{
				"LLM_CHAIN":         "QWEN",
				"LLM_QWEN_KIND":     "openai_compat",
				"LLM_QWEN_BASE_URL": "https://api.example.com/v1",
				"LLM_QWEN_MODEL":    "claude-3-5-sonnet",
				"LLM_QWEN_THINKING": testCase.value,
			}))
			if err != nil {
				t.Fatalf("LoadChain: %v", err)
			}
			if len(configs) != 1 || configs[0].Thinking == nil {
				t.Fatalf("Thinking config = %+v, want one explicit value", configs)
			}
			if *configs[0].Thinking != testCase.want {
				t.Errorf("Thinking = %t, want %t", *configs[0].Thinking, testCase.want)
			}
		})
	}
}

func TestLoadChainRejectsInvalidThinkingAndUnsupportedProvider(t *testing.T) {
	cases := []struct {
		name   string
		values map[string]string
	}{
		{
			name: "invalid boolean",
			values: map[string]string{
				"LLM_CHAIN":         "QWEN",
				"LLM_QWEN_KIND":     "openai_compat",
				"LLM_QWEN_BASE_URL": "https://api.example.com/v1",
				"LLM_QWEN_MODEL":    "claude-3-5-sonnet",
				"LLM_QWEN_THINKING": "sometimes",
			},
		},
		{
			name: "unsupported provider kind",
			values: map[string]string{
				"LLM_CHAIN":           "GEMINI",
				"LLM_GEMINI_KIND":     "gemini",
				"LLM_GEMINI_MODEL":    "gemini-1.5-pro",
				"LLM_GEMINI_THINKING": "false",
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := LoadChain(context.Background(), "LLM_CHAIN", envMap(testCase.values)); err == nil {
				t.Fatal("LoadChain returned nil error, want validation error")
			}
		})
	}
}

func TestLoadChainValidationErrors(t *testing.T) {
	const secretKey = "sk-never-leak-me"
	cases := []struct {
		name   string
		values map[string]string
	}{
		{
			name: "unknown kind",
			values: map[string]string{
				"LLM_CHAIN":  "A",
				"LLM_A_KIND": "claude",
			},
		},
		{
			name: "missing model",
			values: map[string]string{
				"LLM_CHAIN":  "A",
				"LLM_A_KIND": "gemini",
			},
		},
		{
			name: "openai_compat without base URL",
			values: map[string]string{
				"LLM_CHAIN":     "A",
				"LLM_A_KIND":    "openai_compat",
				"LLM_A_MODEL":   "m",
				"LLM_A_API_KEY": secretKey,
			},
		},
		{
			name: "invalid base URL scheme",
			values: map[string]string{
				"LLM_CHAIN":      "A",
				"LLM_A_KIND":     "openai_compat",
				"LLM_A_BASE_URL": "ftp://api.example.com",
				"LLM_A_MODEL":    "m",
			},
		},
		{
			name: "invalid SUPPORTS_PDF",
			values: map[string]string{
				"LLM_CHAIN":          "A",
				"LLM_A_KIND":         "gemini",
				"LLM_A_MODEL":        "m",
				"LLM_A_SUPPORTS_PDF": "yes-please",
			},
		},
		{
			name: "model with spaces",
			values: map[string]string{
				"LLM_CHAIN":   "A",
				"LLM_A_KIND":  "gemini",
				"LLM_A_MODEL": "gemini 2.5",
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := LoadChain(context.Background(), "LLM_CHAIN", envMap(testCase.values))
			if err == nil {
				t.Fatal("LoadChain returned nil error, want validation error")
			}
			if strings.Contains(err.Error(), secretKey) {
				t.Fatalf("validation error leaked the API key: %v", err)
			}
		})
	}
}

func TestLoadChainCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := LoadChain(ctx, "LLM_CHAIN", envMap(map[string]string{"LLM_CHAIN": "A"}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("LoadChain error = %v, want context.Canceled", err)
	}
}

func TestProviderConfigStringRedactsAPIKey(t *testing.T) {
	config := testProvider("PRIMARY", KindOpenAICompat, "https://api.example.com", "claude-3-5-sonnet", "sk-super-secret", true)
	rendered := config.String()
	if strings.Contains(rendered, "sk-super-secret") {
		t.Fatalf("String() leaked the API key: %s", rendered)
	}
	if !strings.Contains(rendered, "<redacted>") {
		t.Errorf("String() = %s, want api_key=<redacted>", rendered)
	}
	if !strings.Contains(rendered, "PRIMARY") || !strings.Contains(rendered, "claude-3-5-sonnet") {
		t.Errorf("String() = %s, want id and model", rendered)
	}
}

func TestLoadConfigFromEnvLookup(t *testing.T) {
	values := map[string]string{
		"LLM_CHAIN":       "A",
		"LLM_A_KIND":      "gemini",
		"LLM_A_MODEL":     "gemini-1.5-pro",
		"LLM_CV_CHAIN":    "CV",
		"LLM_CV_KIND":     "openai_compat",
		"LLM_CV_BASE_URL": "https://cv.example.com/v1",
		"LLM_CV_MODEL":    "claude-3-5-sonnet",
	}
	config, err := LoadConfigFromEnvLookup(context.Background(), envMap(values))
	if err != nil {
		t.Fatalf("LoadConfigFromEnvLookup: %v", err)
	}
	if len(config.Chain) != 1 || config.Chain[0].ID != "A" {
		t.Fatalf("Chain = %v, want one provider A", config.Chain)
	}
	if len(config.CVChain) != 1 || config.CVChain[0].ID != "CV" {
		t.Fatalf("CVChain = %v, want one provider CV", config.CVChain)
	}
}

func TestNewChainNormalizesGeminiDefaults(t *testing.T) {
	chain, err := NewChain([]ProviderConfig{
		{ID: " gemini-default ", Kind: "gemini", Model: "gemini-1.5-pro"},
	}, Options{})
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}
	provider := chain.providers[0]
	if provider.ID() != "GEMINI-DEFAULT" {
		t.Errorf("provider ID = %q, want GEMINI-DEFAULT", provider.ID())
	}
	gemini, ok := provider.(*geminiProvider)
	if !ok {
		t.Fatalf("provider type = %T, want *geminiProvider", provider)
	}
	if gemini.config.BaseURL != DefaultGeminiBaseURL {
		t.Errorf("base URL = %q, want %q", gemini.config.BaseURL, DefaultGeminiBaseURL)
	}
}

func TestNewChainRejectsInvalidConfigs(t *testing.T) {
	cases := []struct {
		name   string
		config ProviderConfig
	}{
		{name: "empty id", config: ProviderConfig{Kind: KindGemini, Model: "m"}},
		{name: "unknown kind", config: ProviderConfig{ID: "A", Kind: "claude", Model: "m"}},
		{name: "missing model", config: ProviderConfig{ID: "A", Kind: KindGemini}},
		{name: "openai without base URL", config: ProviderConfig{ID: "A", Kind: KindOpenAICompat, Model: "m"}},
		{name: "bad base URL", config: ProviderConfig{ID: "A", Kind: KindGemini, Model: "m", BaseURL: "not a url"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if _, err := NewChain([]ProviderConfig{testCase.config}, Options{}); err == nil {
				t.Fatal("NewChain returned nil error, want validation error")
			}
		})
	}
}
