package llm

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

// Env var names of the two ordered provider chains.
const (
	EnvChain    = "LLM_CHAIN"
	EnvCVChain  = "LLM_CV_CHAIN"
	chainPrefix = "LLM_"
)

// ProviderSettings is the resolved configuration of one alias.
type ProviderSettings struct {
	Alias           string
	Kind            string
	BaseURL         string
	Model           string
	APIKey          string
	PriceIn         float64 // USD per 1M tokens
	PriceCached     float64
	PriceOut        float64
	SupportsPDF     bool
	ServiceTier     string
	ThinkingLevel   string
	ThinkingBudget  *int
	DisableThinking bool
	ExtraBody       map[string]any
	MaxContext      int
	Timeout         time.Duration

	provider Provider
}

// CostUSD prices one call from the .env rates. Missing rates default to 0.
func (s ProviderSettings) CostUSD(tokensIn, tokensCachedIn, tokensOut int) float64 {
	cost := float64(tokensIn)*s.PriceIn +
		float64(tokensCachedIn)*s.PriceCached +
		float64(tokensOut)*s.PriceOut
	return cost / 1_000_000
}

// ChainsConfig is the parsed LLM_CHAIN / LLM_CV_CHAIN configuration.
type ChainsConfig struct {
	EvalAliases  []string
	CVAliases    []string // already filtered to providers with SupportsPDF()
	Settings     map[string]ProviderSettings
	Providers    map[string]Provider
	SkippedNames []string // aliases ignored because their config is missing/invalid
}

type envLookup func(key string) (string, bool)

func osLookup(key string) (string, bool) { return os.LookupEnv(key) }

// LoadChains parses the environment (.env already loaded by config.Load).
// It never fails on missing prices (they default to 0) and never fails on
// incomplete aliases: those are skipped with a warning so a stale entry in the
// chain cannot keep the bot from starting.
func LoadChains() (*ChainsConfig, error) {
	return loadChains(osLookup)
}

func loadChains(lookup envLookup) (*ChainsConfig, error) {
	evalAliases, err := parseChainList(lookup, EnvChain)
	if err != nil {
		return nil, err
	}
	cvAliases, err := parseChainList(lookup, EnvCVChain)
	if err != nil {
		return nil, err
	}

	cfg := &ChainsConfig{
		Settings:  map[string]ProviderSettings{},
		Providers: map[string]Provider{},
	}
	seen := map[string]bool{}
	for _, alias := range append(append([]string{}, evalAliases...), cvAliases...) {
		if seen[alias] {
			continue
		}
		seen[alias] = true
		settings, buildErr := buildProvider(alias, lookup)
		if buildErr != nil {
			slog.Warn("llm: skipping provider alias",
				slog.String("alias", alias), slog.String("reason", buildErr.Error()))
			cfg.SkippedNames = append(cfg.SkippedNames, alias)
			continue
		}
		cfg.Settings[alias] = settings
		cfg.Providers[alias] = settings.provider
	}

	cfg.EvalAliases = keepConfigured(evalAliases, cfg)
	cfg.CVAliases = filterCVChain(keepConfigured(cvAliases, cfg), cfg)
	return cfg, nil
}

// parseChainList splits a comma separated chain: TrimSpace per entry, empty
// entries dropped, contiguous duplicates dropped with a warning (non-contiguous
// repeats are kept: they are an intentional documented second pass).
func parseChainList(lookup envLookup, key string) ([]string, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	if strings.Contains(raw, "\n") {
		return nil, fmt.Errorf("%s must be a single comma separated line", key)
	}
	entries := strings.Split(raw, ",")
	chain := make([]string, 0, len(entries))
	for _, entry := range entries {
		alias := strings.TrimSpace(entry)
		if alias == "" {
			continue
		}
		if len(chain) > 0 && chain[len(chain)-1] == alias {
			slog.Warn("llm: ignoring contiguous duplicate in chain",
				slog.String("chain", key), slog.String("alias", alias))
			continue
		}
		chain = append(chain, alias)
	}
	return chain, nil
}

func keepConfigured(aliases []string, cfg *ChainsConfig) []string {
	result := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		if _, ok := cfg.Providers[alias]; ok {
			result = append(result, alias)
		}
	}
	return result
}

// filterCVChain enforces that the CV chain only contains providers able to
// read PDFs (Parte 2: LLM_CV_CHAIN filtrada por SupportsPDF).
func filterCVChain(aliases []string, cfg *ChainsConfig) []string {
	result := make([]string, 0, len(aliases))
	for _, alias := range aliases {
		if !cfg.Providers[alias].SupportsPDF() {
			slog.Warn("llm: dropping provider from CV chain: no PDF support",
				slog.String("alias", alias))
			continue
		}
		result = append(result, alias)
	}
	return result
}

// buildProvider reads LLM_<ALIAS>_* variables and constructs the adapter.
// The returned ProviderSettings keeps both the adapter and the pricing data.
func buildProvider(alias string, lookup envLookup) (ProviderSettings, error) {
	prefix := chainPrefix + envAliasKey(alias) + "_"
	settings := ProviderSettings{Alias: alias}
	var err error

	settings.Kind = strings.ToLower(getEnvString(lookup, prefix+"KIND"))
	settings.Model = strings.TrimSpace(getEnvString(lookup, prefix+"MODEL"))
	settings.APIKey = getEnvString(lookup, prefix+"API_KEY")
	settings.BaseURL = strings.TrimSpace(getEnvString(lookup, prefix+"BASE_URL"))

	if settings.Model == "" || settings.APIKey == "" {
		return ProviderSettings{}, fmt.Errorf("missing %sMODEL or %sAPI_KEY", prefix, prefix)
	}

	if settings.PriceIn, err = getEnvFloat(lookup, prefix+"PRICE_IN"); err != nil {
		return ProviderSettings{}, err
	}
	if settings.PriceCached, err = getEnvFloat(lookup, prefix+"PRICE_CACHED"); err != nil {
		return ProviderSettings{}, err
	}
	if settings.PriceOut, err = getEnvFloat(lookup, prefix+"PRICE_OUT"); err != nil {
		return ProviderSettings{}, err
	}
	if raw, ok := lookup(prefix + "SUPPORTS_PDF"); ok && strings.TrimSpace(raw) != "" {
		settings.SupportsPDF = getEnvBoolValue(raw)
	} else {
		// Default reflects the real adapter capability: gemini and anthropic
		// read PDFs natively; openai_compat has no validated route (Parte 7).
		settings.SupportsPDF = settings.Kind == KindGemini || settings.Kind == KindAnthropic
	}
	settings.ServiceTier = strings.ToLower(getEnvString(lookup, prefix+"TIER"))
	settings.MaxContext = getEnvInt(lookup, prefix+"MAX_CONTEXT")
	settings.Timeout = time.Duration(getEnvInt(lookup, prefix+"TIMEOUT_SECONDS")) * time.Second

	if extra := getEnvString(lookup, prefix+"EXTRA_BODY"); extra != "" {
		decoded := map[string]any{}
		if err := json.Unmarshal([]byte(extra), &decoded); err != nil {
			return ProviderSettings{}, fmt.Errorf("invalid %sEXTRA_BODY JSON: %w", prefix, err)
		}
		settings.ExtraBody = decoded
	}

	switch settings.Kind {
	case KindGemini:
		applyGeminiDefaults(&settings, lookup, prefix)
		settings.provider, err = NewGemini(GeminiConfig{
			Name:           alias,
			BaseURL:        settings.BaseURL,
			Model:          settings.Model,
			APIKey:         settings.APIKey,
			SupportsPDF:    settings.SupportsPDF,
			ServiceTier:    settings.ServiceTier,
			ThinkingBudget: settings.ThinkingBudget,
			ThinkingLevel:  settings.ThinkingLevel,
			ExtraBody:      settings.ExtraBody,
			Timeout:        settings.Timeout,
		})
		if err != nil {
			return ProviderSettings{}, err
		}
	case KindAnthropic:
		settings.provider, err = NewAnthropic(AnthropicConfig{
			Name:        alias,
			BaseURL:     settings.BaseURL,
			Model:       settings.Model,
			APIKey:      settings.APIKey,
			SupportsPDF: settings.SupportsPDF,
			ExtraBody:   settings.ExtraBody,
			Timeout:     settings.Timeout,
		})
		if err != nil {
			return ProviderSettings{}, err
		}
	case KindOpenAICompat:
		if settings.BaseURL == "" {
			return ProviderSettings{}, fmt.Errorf("%sBASE_URL is required for openai_compat", prefix)
		}
		// DeepSeek (verified) and most OpenAI-compatible vendors: thinking
		// stays untouched unless explicitly disabled via env.
		disableThinking := getEnvBool(lookup, prefix+"DISABLE_THINKING")
		if raw, ok := lookup(prefix + "ENABLE_THINKING"); ok {
			disableThinking = !getEnvBoolValue(raw)
		}
		settings.DisableThinking = disableThinking
		settings.provider, err = NewOpenAICompat(OpenAICompatConfig{
			Name:            alias,
			BaseURL:         settings.BaseURL,
			Model:           settings.Model,
			APIKey:          settings.APIKey,
			SupportsPDF:     settings.SupportsPDF,
			DisableThinking: settings.DisableThinking,
			ExtraBody:       settings.ExtraBody,
			MaxContext:      settings.MaxContext,
			Timeout:         settings.Timeout,
		})
		if err != nil {
			return ProviderSettings{}, err
		}
	default:
		return ProviderSettings{}, fmt.Errorf("unknown %sKIND %q", prefix, settings.Kind)
	}
	return settings, nil
}

// applyGeminiDefaults implements "thinking desactivado" for the gemini kind:
// 2.5-family models take thinkingBudget 0; Gemini 3 models take
// thinkingLevel (default "minimal", the documented near-off level).
// TODO(verificar): whether Gemini 3.x gains a true off switch; the thinking
// docs describe "minimal" as "little to no thinking" as of 2026-12.
func applyGeminiDefaults(settings *ProviderSettings, lookup envLookup, prefix string) {
	disable := true
	if raw, ok := lookup(prefix + "DISABLE_THINKING"); ok {
		disable = getEnvBoolValue(raw)
	}
	settings.ThinkingLevel = strings.ToLower(getEnvString(lookup, prefix+"THINKING_LEVEL"))
	if raw, ok := lookup(prefix + "THINKING_BUDGET"); ok && strings.TrimSpace(raw) != "" {
		budget := getEnvIntValue(raw)
		settings.ThinkingBudget = &budget
	}
	if disable && settings.ThinkingBudget == nil && settings.ThinkingLevel == "" {
		if strings.HasPrefix(settings.Model, "gemini-2.5") {
			zero := 0
			settings.ThinkingBudget = &zero
		} else {
			settings.ThinkingLevel = "minimal"
		}
	}
}

// getEnvString returns "" when the variable is unset.
func getEnvString(lookup envLookup, key string) string {
	value, _ := lookup(key)
	return value
}

func getEnvFloat(lookup envLookup, key string) (float64, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return 0, nil // missing prices are valid: cost is unknown/zero
	}
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", key, err)
	}
	if value < 0 {
		return 0, fmt.Errorf("%s must not be negative", key)
	}
	return value, nil
}

func getEnvBool(lookup envLookup, key string) bool {
	raw, ok := lookup(key)
	if !ok {
		return false
	}
	return getEnvBoolValue(raw)
}

func getEnvBoolValue(raw string) bool {
	parsed, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return parsed
}

func getEnvInt(lookup envLookup, key string) int {
	raw, ok := lookup(key)
	if !ok {
		return 0
	}
	return getEnvIntValue(raw)
}

func getEnvIntValue(raw string) int {
	parsed, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}
	return parsed
}
