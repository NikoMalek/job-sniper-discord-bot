// Package llm implements the provider adapters and the failover chain used by
// the CV matching module. Providers are configured exclusively through
// environment variables (see .env.example); API keys never reach logs or
// errors.
package llm

import (
	"context"
	"time"
)

// Adapter kinds accepted in LLM_<ALIAS>_KIND.
const (
	KindOpenAICompat = "openai_compat"
	KindGemini       = "gemini"
	KindAnthropic    = "anthropic"
)

// Default base URLs used when LLM_<ALIAS>_BASE_URL is unset for native kinds.
// openai_compat has no meaningful default, so it must always be configured.
const (
	DefaultGeminiBaseURL    = "https://generativelanguage.googleapis.com"
	DefaultAnthropicBaseURL = "https://api.anthropic.com"
)

// AnthropicVersion is the anthropic-version header sent with every Messages
// API call (current version per platform.claude.com docs).
const AnthropicVersion = "2026-10-21"

// CompleteRequest is one chat completion request. PDF is optional inline
// bytes; adapters that cannot read PDFs reject it before any network call.
type CompleteRequest struct {
	System       string
	User         string
	PDF          []byte
	MaxOutTokens int
	JSONMode     bool
}

// CompleteResponse is a normalized provider answer with the token usage
// reported by the API.
type CompleteResponse struct {
	Text           string
	TokensIn       int
	TokensCachedIn int
	TokensOut      int
	Model          string
}

// Provider is one LLM endpoint behind a common contract. Name is the stable
// alias used in provider_state and usage_log rows.
type Provider interface {
	Name() string
	Kind() string
	SupportsPDF() bool
	Complete(ctx context.Context, req CompleteRequest) (CompleteResponse, error)
}

// requestTimeout is the fallback per-call HTTP timeout when
// LLM_<ALIAS>_TIMEOUT_SECONDS is unset. Flex-tier aliases should raise it
// (Google documents 10+ minute waits under congestion).
const requestTimeout = 120 * time.Second

// maxResponseBytes bounds how much of a provider response is read; completion
// outputs are tiny, so this only guards against runaway endpoints.
const maxResponseBytes = 4 << 20
