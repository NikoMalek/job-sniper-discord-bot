package llm

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// Kind identifies a provider family.
type Kind string

const (
	// KindOpenAICompat targets any OpenAI-compatible /chat/completions API.
	KindOpenAICompat Kind = "openai_compat"
	// KindGemini targets the Google Gemini generateContent API.
	KindGemini Kind = "gemini"
)

// DefaultGeminiBaseURL is used when a gemini entry leaves BASE_URL empty.
const DefaultGeminiBaseURL = "https://generativelanguage.googleapis.com"

// ProviderConfig is one validated LLM_<ID>_* entry of a chain. The API key is
// never rendered by String or included in logs.
type ProviderConfig struct {
	ID          string
	Kind        Kind
	BaseURL     string
	Model       string
	APIKey      string
	SupportsPDF bool
	Thinking    *bool
}

// String renders the config for logs without exposing the API key.
func (p ProviderConfig) String() string {
	return fmt.Sprintf("%s(kind=%s,base_url=%s,model=%s,api_key=<redacted>,supports_pdf=%t)",
		p.ID, p.Kind, p.BaseURL, p.Model, p.SupportsPDF)
}

// EnvLookup matches the os.LookupEnv signature.
type EnvLookup func(key string) (string, bool)

// Config bundles the optional chains loaded from the environment.
type Config struct {
	// Chain is parsed from LLM_CHAIN (alerts, keyword profiling, judging).
	Chain []ProviderConfig
	// CVChain is parsed from LLM_CV_CHAIN (future CV analyzer / premium mode).
	CVChain []ProviderConfig
}

// LoadConfigFromEnv loads both chains from the process environment. It expects
// .env to have been loaded already (config.LoadContext does this at startup).
func LoadConfigFromEnv(ctx context.Context) (Config, error) {
	return LoadConfigFromEnvLookup(ctx, os.LookupEnv)
}

// LoadConfigFromEnvLookup is LoadConfigFromEnv with an injectable lookup.
func LoadConfigFromEnvLookup(ctx context.Context, lookup EnvLookup) (Config, error) {
	chain, err := LoadChain(ctx, "LLM_CHAIN", lookup)
	if err != nil {
		return Config{}, err
	}
	cvChain, err := LoadChain(ctx, "LLM_CV_CHAIN", lookup)
	if err != nil {
		return Config{}, err
	}
	return Config{Chain: chain, CVChain: cvChain}, nil
}

// LoadChain parses the chain named by envName (for example LLM_CHAIN or
// LLM_CV_CHAIN). Each comma-separated entry is an uppercase provider ID whose
// settings live in LLM_<ID>_KIND, LLM_<ID>_BASE_URL, LLM_<ID>_MODEL,
// LLM_<ID>_API_KEY, LLM_<ID>_SUPPORTS_PDF and optionally
// LLM_<ID>_THINKING. A missing or empty chain yields an empty slice and no
// error, so the bot runs in clean heuristic mode. Only entries declared in the
// chain are validated.
func LoadChain(ctx context.Context, envName string, lookup EnvLookup) ([]ProviderConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("load llm chain %s: %w", envName, err)
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	raw := strings.TrimSpace(valueOr(lookup, envName))
	if raw == "" {
		return nil, nil
	}

	var configs []ProviderConfig
	seen := make(map[string]struct{})
	for _, entry := range strings.Split(raw, ",") {
		id := strings.ToUpper(strings.TrimSpace(entry))
		if id == "" {
			continue
		}
		if _, duplicate := seen[id]; duplicate {
			continue
		}
		seen[id] = struct{}{}

		config, err := loadProvider(id, lookup)
		if err != nil {
			return nil, fmt.Errorf("load llm chain %s: %w", envName, err)
		}
		configs = append(configs, config)
	}
	return configs, nil
}

func loadProvider(id string, lookup EnvLookup) (ProviderConfig, error) {
	kindText := strings.ToLower(strings.TrimSpace(valueOr(lookup, "LLM_"+id+"_KIND")))
	var kind Kind
	switch kindText {
	case string(KindOpenAICompat):
		kind = KindOpenAICompat
	case string(KindGemini):
		kind = KindGemini
	default:
		return ProviderConfig{}, fmt.Errorf(
			"provider %s: LLM_%s_KIND must be %q or %q",
			id, id, KindOpenAICompat, KindGemini,
		)
	}

	model := strings.TrimSpace(valueOr(lookup, "LLM_"+id+"_MODEL"))
	if model == "" {
		return ProviderConfig{}, fmt.Errorf("provider %s: LLM_%s_MODEL is required", id, id)
	}

	baseURL := strings.TrimSpace(valueOr(lookup, "LLM_"+id+"_BASE_URL"))
	if kind == KindOpenAICompat && baseURL == "" {
		return ProviderConfig{}, fmt.Errorf(
			"provider %s: LLM_%s_BASE_URL is required for openai_compat", id, id,
		)
	}
	if baseURL != "" {
		if err := validateBaseURL(baseURL); err != nil {
			return ProviderConfig{}, fmt.Errorf("provider %s: %w", id, err)
		}
	}
	if kind == KindGemini && baseURL == "" {
		baseURL = DefaultGeminiBaseURL
	}

	supportsPDF := false
	pdfText := strings.TrimSpace(valueOr(lookup, "LLM_"+id+"_SUPPORTS_PDF"))
	if pdfText != "" {
		parsed, err := strconv.ParseBool(pdfText)
		if err != nil {
			return ProviderConfig{}, fmt.Errorf(
				"provider %s: LLM_%s_SUPPORTS_PDF must be a boolean", id, id,
			)
		}
		supportsPDF = parsed
	}

	var thinking *bool
	thinkingText := strings.TrimSpace(valueOr(lookup, "LLM_"+id+"_THINKING"))
	if thinkingText != "" {
		parsed, err := strconv.ParseBool(thinkingText)
		if err != nil {
			return ProviderConfig{}, fmt.Errorf(
				"provider %s: LLM_%s_THINKING must be a boolean", id, id,
			)
		}
		thinking = &parsed
	}

	config := ProviderConfig{
		ID:          id,
		Kind:        kind,
		BaseURL:     baseURL,
		Model:       model,
		APIKey:      strings.TrimSpace(valueOr(lookup, "LLM_"+id+"_API_KEY")),
		SupportsPDF: supportsPDF,
		Thinking:    thinking,
	}
	if err := validateProviderConfig(config); err != nil {
		return ProviderConfig{}, err
	}
	return config, nil
}

// validateProviderConfig checks a config built in code (not from env).
func validateProviderConfig(config ProviderConfig) error {
	if strings.TrimSpace(config.ID) == "" {
		return errors.New("provider id is required")
	}
	switch config.Kind {
	case KindOpenAICompat, KindGemini:
	default:
		return fmt.Errorf(
			"provider %s: kind %q must be %q or %q",
			config.ID, config.Kind, KindOpenAICompat, KindGemini,
		)
	}
	if config.Thinking != nil && config.Kind != KindOpenAICompat {
		return fmt.Errorf(
			"provider %s: LLM_%s_THINKING is only supported for openai_compat providers",
			config.ID, config.ID,
		)
	}
	if strings.TrimSpace(config.Model) == "" {
		return fmt.Errorf("provider %s: model is required", config.ID)
	}
	if strings.ContainsAny(config.Model, " \t\n") {
		return fmt.Errorf("provider %s: model must not contain spaces", config.ID)
	}
	if config.Kind == KindOpenAICompat && strings.TrimSpace(config.BaseURL) == "" {
		return fmt.Errorf("provider %s: base URL is required for openai_compat", config.ID)
	}
	if config.BaseURL != "" {
		if err := validateBaseURL(config.BaseURL); err != nil {
			return fmt.Errorf("provider %s: %w", config.ID, err)
		}
	}
	return nil
}

func validateBaseURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid base URL %q: %w", raw, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("base URL %q must use http or https", raw)
	}
	if parsed.Host == "" {
		return fmt.Errorf("base URL %q must include a host", raw)
	}
	return nil
}

func valueOr(lookup EnvLookup, key string) string {
	if value, ok := lookup(key); ok {
		return value
	}
	return ""
}
