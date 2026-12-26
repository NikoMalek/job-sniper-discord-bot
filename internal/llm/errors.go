package llm

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Typed provider errors. Cooldown policy lives in chain.go and is selected by
// these values.
var (
	// ErrAuth means the API key is invalid or lacks access (HTTP 401/403).
	ErrAuth = errors.New("llm: authentication failed")
	// ErrNoCredit means the account ran out of credit (HTTP 402).
	ErrNoCredit = errors.New("llm: no credit")
	// ErrRateLimit means the provider throttled the call (HTTP 429).
	ErrRateLimit = errors.New("llm: rate limited")
	// ErrServer means the provider returned a 5xx status.
	ErrServer = errors.New("llm: server error")
	// ErrBadOutput means the response was not usable (invalid JSON or empty
	// text). It does not open a cooldown; the chain moves on.
	ErrBadOutput = errors.New("llm: bad output")
	// ErrTimeout means the call exceeded its deadline.
	ErrTimeout = errors.New("llm: timeout")
)

// ErrNoProvider is returned when a chain has no usable provider left.
var ErrNoProvider = errors.New("llm: no providers available")

// ProviderError carries the HTTP context of a failed provider call. The body
// snippet is truncated and has every occurrence of the API key redacted.
type ProviderError struct {
	Provider   string
	StatusCode int
	RetryAfter time.Duration
	Snippet    string
	Err        error
}

func (e *ProviderError) Error() string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "llm: provider %q", e.Provider)
	if e.StatusCode != 0 {
		fmt.Fprintf(&builder, " status %d", e.StatusCode)
	}
	if e.RetryAfter > 0 {
		fmt.Fprintf(&builder, " retry-after %s", e.RetryAfter)
	}
	if e.Snippet != "" {
		fmt.Fprintf(&builder, ": %s", e.Snippet)
	}
	if e.Err != nil {
		fmt.Fprintf(&builder, ": %s", e.Err)
	}
	return builder.String()
}

func (e *ProviderError) Unwrap() error { return e.Err }

// newProviderError builds a ProviderError and picks the matching sentinel by
// HTTP status. Bodies are truncated to snippetLimit bytes and the API key is
// redacted so no log or error can leak it.
func newProviderError(provider string, status int, body, apiKey string, retryAfter time.Duration) *ProviderError {
	cause := causeForStatus(status)
	return &ProviderError{
		Provider:   provider,
		StatusCode: status,
		RetryAfter: retryAfter,
		Snippet:    snippet(body, apiKey),
		Err:        cause,
	}
}

// snippet truncates a response body for error messages and redacts the API
// key. An empty body yields an empty snippet.
func snippet(body, secret string) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return ""
	}
	const snippetLimit = 200
	if len(trimmed) > snippetLimit {
		trimmed = trimmed[:snippetLimit] + "…"
	}
	return redact(trimmed, secret)
}

// redact replaces every occurrence of secret with a placeholder. It never
// returns the secret itself.
func redact(text, secret string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "[redacted]")
}

// causeForStatus maps an HTTP status to its typed error.
func causeForStatus(status int) error {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return ErrAuth
	case status == http.StatusPaymentRequired:
		return ErrNoCredit
	case status == http.StatusTooManyRequests:
		return ErrRateLimit
	case status >= 500 && status <= 599:
		return ErrServer
	case status >= 400:
		return fmt.Errorf("llm: unexpected status %d", status)
	default:
		return fmt.Errorf("llm: unexpected non-error status %d", status)
	}
}

// parseRetryAfter reads a Retry-After header value, accepting both the
// delay-seconds form and the HTTP-date form. Zero is returned for absent or
// invalid values.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		if delay := date.Sub(now); delay > 0 {
			return delay
		}
		return time.Nanosecond // date already passed: retry immediately
	}
	return 0
}
