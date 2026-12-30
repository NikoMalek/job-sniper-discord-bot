package llm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	// defaultRequestTimeout bounds a single provider call.
	// NVIDIA NIM models vary in latency: nemotron is fast (~1s), qwen can be
	// fast (~1s) but occasionally slow (>1 min). 30 s keeps the failover to
	// the next provider timely without waiting too long on a stalled call.
	defaultRequestTimeout = 30 * time.Second
	// defaultMaxBodyBytes bounds the provider response read into memory.
	defaultMaxBodyBytes int64 = 2 << 20
	// errorBodySnippet limits how much of a provider error body is kept.
	errorBodySnippet = 300
	// maxCooldownSeconds caps a Retry-After value applied to the breaker.
	maxCooldownSeconds = 15 * 60
)

// provider performs one completion call against a single backend.
type provider interface {
	ID() string
	Model() string
	SupportsPDF() bool
	Complete(ctx context.Context, req Request) (Response, error)
}

// ProviderError describes a failed provider call. Body holds a truncated
// snippet of the provider's error response and never contains credentials.
type ProviderError struct {
	Provider   string
	Model      string
	Status     int
	Body       string
	Retryable  bool
	DailyQuota bool
	RetryAfter time.Duration
	Err        error
}

func (e *ProviderError) Error() string {
	if e == nil {
		return "<nil>"
	}
	var message string
	switch {
	case e.Err != nil:
		message = e.Err.Error()
	case e.Status > 0:
		message = fmt.Sprintf("unexpected status %d", e.Status)
	default:
		message = "request failed"
	}
	if e.Body != "" {
		message += ": " + e.Body
	}
	return fmt.Sprintf("llm provider %s: %s", e.Provider, message)
}

// Unwrap exposes the underlying cause for errors.Is/As checks.
func (e *ProviderError) Unwrap() error { return e.Err }

// classifyStatus maps an HTTP status plus response body to breaker semantics.
// A 429 whose body mentions a quota (RESOURCE_EXHAUSTED or "quota") is treated
// as daily quota exhaustion; plain 429, 408 and 5xx are retryable cooldowns.
func classifyStatus(status int, body string) (retryable, dailyQuota bool) {
	switch {
	case status == http.StatusTooManyRequests:
		return true, looksLikeDailyQuota(body)
	case status == http.StatusRequestTimeout:
		return true, false
	case status >= 500 && status <= 599:
		return true, false
	default:
		return false, false
	}
}

func looksLikeDailyQuota(body string) bool {
	normalized := strings.ToLower(body)
	return strings.Contains(normalized, "resource_exhausted") ||
		strings.Contains(normalized, "quota")
}

// wrapTransportFailure classifies a network-level error. Context cancellations
// and deadlines propagate untouched so they never trip the circuit breaker.
func wrapTransportFailure(providerID, model string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("llm provider %s: %w", providerID, err)
	}
	return &ProviderError{Provider: providerID, Model: model, Retryable: true, Err: err}
}

type rawResponse struct {
	status int
	header http.Header
	body   []byte
}

// doPost performs one JSON POST with a bounded response read.
func doPost(
	ctx context.Context,
	client *http.Client,
	endpoint string,
	headers map[string]string,
	payload []byte,
	maxBody int64,
) (*rawResponse, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		request.Header.Set(name, value)
	}

	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	if int64(len(body)) > maxBody {
		return nil, fmt.Errorf("response body exceeds %d byte limit", maxBody)
	}
	return &rawResponse{
		status: response.StatusCode,
		header: response.Header.Clone(),
		body:   body,
	}, nil
}

// parseRetryAfterSeconds reads a numeric Retry-After header, capped so a hostile
// or mistyped value cannot lock a provider out for hours.
func parseRetryAfterSeconds(header http.Header) time.Duration {
	raw := strings.TrimSpace(header.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	var seconds float64
	if _, err := fmt.Sscanf(raw, "%f", &seconds); err != nil {
		return 0
	}
	if seconds <= 0 {
		return 0
	}
	if seconds > maxCooldownSeconds {
		seconds = maxCooldownSeconds
	}
	return time.Duration(seconds * float64(time.Second))
}

func truncateRunes(text string, max int) string {
	runes := []rune(text)
	if len(runes) <= max {
		return text
	}
	return string(runes[:max]) + "..."
}
