package llm

import (
	"testing"
)

func mapLookup(values map[string]string) envLookup {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func TestParseChainList(t *testing.T) {
	lookup := mapLookup(map[string]string{
		"LLM_CHAIN": " alpha , beta ,,  beta , gamma , alpha ",
	})
	chain, err := parseChainList(lookup, "LLM_CHAIN")
	if err != nil {
		t.Fatalf("parseChainList() unexpected error: %v", err)
	}
	// Contiguous duplicate "beta, beta" is dropped with a warning; the
	// non-contiguous repeat of alpha is intentional and kept.
	want := []string{"alpha", "beta", "gamma", "alpha"}
	if len(chain) != len(want) {
		t.Fatalf("chain = %v, want %v", chain, want)
	}
	for i := range want {
		if chain[i] != want[i] {
			t.Fatalf("chain = %v, want %v", chain, want)
		}
	}
}

func TestParseChainListEmpty(t *testing.T) {
	chain, err := parseChainList(mapLookup(nil), "LLM_CHAIN")
	if err != nil || chain != nil {
		t.Fatalf("parseChainList() = %v, %v; want nil, nil", chain, err)
	}
}

func TestLoadChainsPricesDefaultToZero(t *testing.T) {
	values := map[string]string{
		"LLM_CHAIN":          "cheap",
		"LLM_CHEAP_KIND":     KindOpenAICompat,
		"LLM_CHEAP_BASE_URL": "https://example.com/v1",
		"LLM_CHEAP_MODEL":    "cheap-model",
		"LLM_CHEAP_API_KEY":  "k",
	}
	cfg, err := loadChains(mapLookup(values))
	if err != nil {
		t.Fatalf("loadChains() unexpected error: %v", err)
	}
	if len(cfg.EvalAliases) != 1 || cfg.EvalAliases[0] != "cheap" {
		t.Fatalf("EvalAliases = %v", cfg.EvalAliases)
	}
	settings := cfg.Settings["cheap"]
	if settings.PriceIn != 0 || settings.PriceCached != 0 || settings.PriceOut != 0 {
		t.Errorf("prices = %v %v %v, want zeros", settings.PriceIn, settings.PriceCached, settings.PriceOut)
	}
	if cost := settings.CostUSD(1000, 500, 2000); cost != 0 {
		t.Errorf("CostUSD = %v, want 0", cost)
	}
	if cfg.Providers["cheap"].SupportsPDF() {
		t.Errorf("openai_compat defaults to SupportsPDF=false")
	}
}

func TestLoadChainsSkipsIncompleteAliases(t *testing.T) {
	values := map[string]string{
		"LLM_CHAIN":         "ready,broken,missing",
		"LLM_READY_KIND":    KindGemini,
		"LLM_READY_MODEL":   "gemini-3.1-flash-lite",
		"LLM_READY_API_KEY": "k",
		"LLM_BROKEN_KIND":   KindOpenAICompat,
		"LLM_BROKEN_MODEL":  "m",
		// missing LLM_BROKEN_API_KEY
		// alias "missing" has no variables at all
		"LLM_UNKNOWNKIND_KIND":    "claude-native",
		"LLM_UNKNOWNKIND_MODEL":   "m",
		"LLM_UNKNOWNKIND_API_KEY": "k",
	}
	values["LLM_CHAIN"] = "ready,broken,missing,unknownkind"
	cfg, err := loadChains(mapLookup(values))
	if err != nil {
		t.Fatalf("loadChains() unexpected error: %v", err)
	}
	if len(cfg.EvalAliases) != 1 || cfg.EvalAliases[0] != "ready" {
		t.Fatalf("EvalAliases = %v, want [ready]", cfg.EvalAliases)
	}
	for _, skipped := range []string{"broken", "missing", "unknownkind"} {
		if _, ok := cfg.Providers[skipped]; ok {
			t.Errorf("provider %q must be skipped", skipped)
		}
	}
	if len(cfg.SkippedNames) != 3 {
		t.Errorf("SkippedNames = %v", cfg.SkippedNames)
	}
}

func TestLoadChainsCVChainFilteredBySupportsPDF(t *testing.T) {
	values := map[string]string{
		"LLM_CV_CHAIN":          "vision,textonly",
		"LLM_VISION_KIND":       KindGemini,
		"LLM_VISION_MODEL":      "gemini-3.1-flash-lite",
		"LLM_VISION_API_KEY":    "k",
		"LLM_TEXTONLY_KIND":     KindOpenAICompat,
		"LLM_TEXTONLY_BASE_URL": "https://example.com/v1",
		"LLM_TEXTONLY_MODEL":    "m",
		"LLM_TEXTONLY_API_KEY":  "k",
	}
	cfg, err := loadChains(mapLookup(values))
	if err != nil {
		t.Fatalf("loadChains() unexpected error: %v", err)
	}
	if len(cfg.CVAliases) != 1 || cfg.CVAliases[0] != "vision" {
		t.Fatalf("CVAliases = %v, want [vision]", cfg.CVAliases)
	}
	if len(cfg.EvalAliases) != 0 {
		t.Fatalf("EvalAliases = %v, want empty", cfg.EvalAliases)
	}
}

func TestLoadChainsGeminiThinkingDefaults(t *testing.T) {
	base := func(model string) map[string]string {
		return map[string]string{
			"LLM_CHAIN":     "g",
			"LLM_G_KIND":    KindGemini,
			"LLM_G_MODEL":   model,
			"LLM_G_API_KEY": "k",
		}
	}

	cfg, err := loadChains(mapLookup(base("gemini-2.5-flash-lite")))
	if err != nil {
		t.Fatalf("loadChains() unexpected error: %v", err)
	}
	if budget := cfg.Settings["g"].ThinkingBudget; budget == nil || *budget != 0 {
		t.Errorf("gemini-2.5 ThinkingBudget = %v, want 0", budget)
	}

	cfg, err = loadChains(mapLookup(base("gemini-3.1-flash-lite")))
	if err != nil {
		t.Fatalf("loadChains() unexpected error: %v", err)
	}
	if level := cfg.Settings["g"].ThinkingLevel; level != "minimal" {
		t.Errorf("gemini-3.1 ThinkingLevel = %q, want minimal", level)
	}

	disabled := base("gemini-3.1-flash-lite")
	disabled["LLM_G_DISABLE_THINKING"] = "false"
	cfg, err = loadChains(mapLookup(disabled))
	if err != nil {
		t.Fatalf("loadChains() unexpected error: %v", err)
	}
	if cfg.Settings["g"].ThinkingLevel != "" || cfg.Settings["g"].ThinkingBudget != nil {
		t.Errorf("DISABLE_THINKING=false must leave thinking config empty, got %v/%v",
			cfg.Settings["g"].ThinkingLevel, cfg.Settings["g"].ThinkingBudget)
	}
}

func TestLoadChainsOpenAICompatThinkingToggle(t *testing.T) {
	values := map[string]string{
		"LLM_CHAIN":             "d",
		"LLM_D_KIND":            KindOpenAICompat,
		"LLM_D_BASE_URL":        "https://api.deepseek.com",
		"LLM_D_MODEL":           "deepseek-flash",
		"LLM_D_API_KEY":         "k",
		"LLM_D_ENABLE_THINKING": "false",
	}
	cfg, err := loadChains(mapLookup(values))
	if err != nil {
		t.Fatalf("loadChains() unexpected error: %v", err)
	}
	if !cfg.Settings["d"].DisableThinking {
		t.Errorf("ENABLE_THINKING=false must disable thinking")
	}
}

func TestLoadChainsInvalidExtraBodySkipsAlias(t *testing.T) {
	values := map[string]string{
		"LLM_CHAIN":        "x",
		"LLM_X_KIND":       KindOpenAICompat,
		"LLM_X_BASE_URL":   "https://example.com/v1",
		"LLM_X_MODEL":      "m",
		"LLM_X_API_KEY":    "k",
		"LLM_X_EXTRA_BODY": "{not json",
	}
	cfg, err := loadChains(mapLookup(values))
	if err != nil {
		t.Fatalf("loadChains() unexpected error: %v", err)
	}
	if len(cfg.EvalAliases) != 0 {
		t.Fatalf("EvalAliases = %v, want empty", cfg.EvalAliases)
	}
	if len(cfg.SkippedNames) != 1 {
		t.Fatalf("SkippedNames = %v", cfg.SkippedNames)
	}
}
