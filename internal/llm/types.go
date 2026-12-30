// Package llm provides the optional LLM client shared by keyword profiling,
// relevance judging, and future CV-analysis features. Provider chains are
// configured exclusively through environment variables (LLM_CHAIN,
// LLM_CV_CHAIN, ...), degrade cleanly when unconfigured, and never log or
// expose API keys.
package llm

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrNoProviders means the chain has no configured providers.
	ErrNoProviders = errors.New("llm: no providers configured")
	// ErrAllProvidersFailed means every available provider attempt failed.
	ErrAllProvidersFailed = errors.New("llm: all providers failed")
	// ErrDailyQuotaExhausted means the daily quota of the chain is exhausted;
	// consumers should retry after the next UTC day starts.
	ErrDailyQuotaExhausted = errors.New("llm: daily quota exhausted")
	// ErrInvalidResponse means a provider returned an unusable response.
	ErrInvalidResponse = errors.New("llm: invalid provider response")
)

// Request describes a single completion request.
type Request struct {
	SystemPrompt string
	UserPrompt   string
	JSONMode     bool
	MaxTokens    int
	Temperature  float64
	// RequirePDF restricts the chain to providers with SUPPORTS_PDF=true.
	RequirePDF bool
}

// Response is the result of a successful completion.
type Response struct {
	Text     string
	Provider string
	Model    string
	Usage    TokenUsage
}

// TokenUsage contains token counts reported by the provider, when available.
type TokenUsage struct {
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	Reported         bool
}

// Client is the minimal interface consumers (profiler, judge, bot) depend on.
type Client interface {
	Complete(ctx context.Context, req Request) (Response, error)
	Enabled() bool
}

// Clock provides the current time. ChainClient uses it so cooldowns and daily
// quota resets can be tested deterministically.
type Clock interface {
	Now() time.Time
}

// SystemClock reports the real wall clock.
type SystemClock struct{}

// Now returns time.Now().
func (SystemClock) Now() time.Time { return time.Now() }
