package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// defaultBreakerFailureLimit is the number of consecutive retryable failures
// before a provider enters cooldown.
const defaultBreakerFailureLimit = 2

// cooldownLadder is the escalating cooldown applied each time a provider's
// circuit opens (1 min -> 5 min -> 15 min, per the relevance plan).
var cooldownLadder = []time.Duration{1 * time.Minute, 5 * time.Minute, 15 * time.Minute}

// Options configures a ChainClient. Zero values receive sane defaults.
type Options struct {
	// Name identifies the chain in logs (for example "LLM_CHAIN").
	Name string
	// Clock is injectable so tests control cooldowns and daily resets.
	Clock Clock
	// HTTPClient overrides the default client (which applies RequestTimeout).
	HTTPClient *http.Client
	// RequestTimeout bounds each provider call when HTTPClient is nil.
	RequestTimeout time.Duration
	// MaxBodyBytes bounds each provider response read into memory.
	MaxBodyBytes int64
	// BreakerFailureLimit overrides defaultBreakerFailureLimit.
	BreakerFailureLimit int
}

// providerState tracks the circuit breaker of one provider.
type providerState struct {
	consecutive      int
	cooldownUntil    time.Time
	cooldownLevel    int
	dailyLockedUntil time.Time
}

func (s *providerState) inCooldown(now time.Time) bool {
	return !s.cooldownUntil.IsZero() && now.Before(s.cooldownUntil)
}

func (s *providerState) dailyLocked(now time.Time) bool {
	return !s.dailyLockedUntil.IsZero() && now.Before(s.dailyLockedUntil)
}

// ChainClient tries providers in order with a per-provider circuit breaker:
// repeated 429/5xx failures open a cooldown (Retry-After when present, else
// the 1 min -> 5 min -> 15 min ladder), and daily-quota errors lock a provider
// until the next UTC day boundary.
type ChainClient struct {
	providers    []provider
	clock        Clock
	failureLimit int

	mu     sync.Mutex
	states map[string]*providerState
}

var _ Client = (*ChainClient)(nil)

// NewChain builds a chain client from validated provider configs. An empty
// list yields a disabled client whose Complete returns ErrNoProviders.
func NewChain(configs []ProviderConfig, opts Options) (*ChainClient, error) {
	clock := opts.Clock
	if clock == nil {
		clock = SystemClock{}
	}
	timeout := opts.RequestTimeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	maxBody := opts.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxBodyBytes
	}
	failureLimit := opts.BreakerFailureLimit
	if failureLimit <= 0 {
		failureLimit = defaultBreakerFailureLimit
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}

	providers := make([]provider, 0, len(configs))
	states := make(map[string]*providerState, len(configs))
	for _, config := range configs {
		config, err := normalizeProviderConfig(config)
		if err != nil {
			return nil, err
		}
		if err := validateProviderConfig(config); err != nil {
			return nil, err
		}
		providers = append(providers, buildProvider(config, httpClient, maxBody))
		states[config.ID] = &providerState{}
	}

	return &ChainClient{
		providers:    providers,
		clock:        clock,
		failureLimit: failureLimit,
		states:       states,
	}, nil
}

func buildProvider(config ProviderConfig, httpClient *http.Client, maxBody int64) provider {
	switch config.Kind {
	case KindGemini:
		return newGeminiProvider(config, httpClient, maxBody)
	default:
		return newOpenAICompatProvider(config, httpClient, maxBody)
	}
}

func normalizeProviderConfig(config ProviderConfig) (ProviderConfig, error) {
	config.ID = strings.ToUpper(strings.TrimSpace(config.ID))
	config.Kind = Kind(strings.ToLower(strings.TrimSpace(string(config.Kind))))
	config.Model = strings.TrimSpace(config.Model)
	config.BaseURL = strings.TrimRight(strings.TrimSpace(config.BaseURL), "/")
	if config.Kind == KindGemini && config.BaseURL == "" {
		config.BaseURL = DefaultGeminiBaseURL
	}
	return config, nil
}

// Enabled reports whether the chain has at least one configured provider.
func (c *ChainClient) Enabled() bool { return len(c.providers) > 0 }

// Available reports whether at least one provider can be attempted right now
// (not in cooldown and not locked by daily quota).
func (c *ChainClient) Available() bool {
	now := c.clock.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, prov := range c.providers {
		state := c.states[prov.ID()]
		if state.inCooldown(now) || state.dailyLocked(now) {
			continue
		}
		return true
	}
	return false
}

// ResetDailyIfNeeded releases daily-quota locks whose next-UTC-day boundary
// has passed. Complete calls it automatically before every attempt loop.
func (c *ChainClient) ResetDailyIfNeeded(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, state := range c.states {
		if !state.dailyLockedUntil.IsZero() && !now.Before(state.dailyLockedUntil) {
			state.dailyLockedUntil = time.Time{}
			slog.Info("LLM provider daily quota lock released (new UTC day)", "provider", id)
		}
	}
}

// Complete tries each provider in order and returns the first success. It
// respects circuit-breaker cooldowns, daily-quota locks and Request.RequirePDF.
func (c *ChainClient) Complete(ctx context.Context, req Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, fmt.Errorf("llm complete: %w", err)
	}
	if len(c.providers) == 0 {
		return Response{}, ErrNoProviders
	}

	now := c.clock.Now()
	c.ResetDailyIfNeeded(now)

	var (
		lastErr       error
		attempts      int
		dailySkipped  int
		sawDailyQuota bool
		lastWasDailyQ bool
	)
	for _, prov := range c.providers {
		if err := ctx.Err(); err != nil {
			return Response{}, fmt.Errorf("llm complete: %w", err)
		}

		c.mu.Lock()
		state := c.states[prov.ID()]
		dailyLocked := state.dailyLocked(now)
		cooling := !dailyLocked && state.inCooldown(now)
		c.mu.Unlock()

		if dailyLocked {
			dailySkipped++
			slog.Debug("LLM provider skipped: daily quota lock", "provider", prov.ID())
			continue
		}
		if cooling {
			slog.Debug("LLM provider skipped: cooldown", "provider", prov.ID())
			continue
		}
		if req.RequirePDF && !prov.SupportsPDF() {
			slog.Debug("LLM provider skipped: PDF required", "provider", prov.ID())
			continue
		}

		attempts++
		// Cada proveedor recibe su propio contexto con timeout fresco para que
		// el fallover funcione aunque un proveedor anterior agote el deadline.
		callCtx, cancel := context.WithTimeout(context.Background(), defaultRequestTimeout)
		defer cancel()

		// Propagar cancelación del padre (apagado del bot) al intento actual
		go func() {
			select {
			case <-ctx.Done():
				cancel()
			case <-callCtx.Done():
			}
		}()

		response, err := prov.Complete(callCtx, req)
		if err == nil {
			c.noteSuccess(prov.ID())
			return response, nil
		}

		var providerErr *ProviderError
		if errors.As(err, &providerErr) {
			c.noteFailure(prov.ID(), providerErr, now)
			if providerErr.DailyQuota {
				sawDailyQuota = true
				lastWasDailyQ = true
			} else {
				lastWasDailyQ = false
			}
			lastErr = err
			continue
		}
		// Context cancellation means the bot is shutting down: stop immediately.
		if errors.Is(err, context.Canceled) {
			return Response{}, err
		}
		// Deadline exceeded (timeout) or other non-provider errors: try the
		// next provider in the chain instead of giving up entirely.
		lastErr = err
		continue
	}

	switch {
	case attempts == 0 && dailySkipped > 0:
		return Response{}, fmt.Errorf(
			"%w: %d provider(s) locked until the next UTC day", ErrDailyQuotaExhausted, dailySkipped,
		)
	case attempts == 0:
		return Response{}, fmt.Errorf(
			"%w: no provider available (cooldown or PDF requirement)", ErrAllProvidersFailed,
		)
	case lastWasDailyQ || (sawDailyQuota && lastErr != nil):
		return Response{}, fmt.Errorf("%w: %w", ErrDailyQuotaExhausted, lastErr)
	default:
		return Response{}, fmt.Errorf("%w: %w", ErrAllProvidersFailed, lastErr)
	}
}

func (c *ChainClient) noteSuccess(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.states[id]
	if state == nil {
		return
	}
	state.consecutive = 0
	state.cooldownUntil = time.Time{}
	state.cooldownLevel = 0
	state.dailyLockedUntil = time.Time{}
}

func (c *ChainClient) noteFailure(id string, providerErr *ProviderError, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.states[id]
	if state == nil {
		return
	}

	slog.Warn(
		"LLM provider call failed",
		"provider", id,
		"model", providerErr.Model,
		"status", providerErr.Status,
		"retryable", providerErr.Retryable,
		"daily_quota", providerErr.DailyQuota,
		"error", providerErr.Error(),
	)

	switch {
	case providerErr.DailyQuota:
		state.dailyLockedUntil = nextUTCMidnight(now)
		slog.Warn(
			"LLM provider daily quota exhausted; locked until next UTC day",
			"provider", id,
			"locked_until", state.dailyLockedUntil.Format(time.RFC3339),
		)
	case providerErr.Retryable:
		state.consecutive++
		if state.consecutive < c.failureLimit {
			return
		}
		level := state.cooldownLevel
		if level >= len(cooldownLadder) {
			level = len(cooldownLadder) - 1
		}
		duration := cooldownLadder[level]
		state.cooldownLevel++
		if providerErr.RetryAfter > duration {
			duration = providerErr.RetryAfter
		}
		if maxCooldown := cooldownLadder[len(cooldownLadder)-1]; duration > maxCooldown {
			duration = maxCooldown
		}
		state.cooldownUntil = now.Add(duration)
		slog.Warn(
			"LLM provider circuit opened",
			"provider", id,
			"cooldown", duration.String(),
			"consecutive_failures", state.consecutive,
		)
	}
}

// nextUTCMidnight returns the start of the next UTC day after now.
func nextUTCMidnight(now time.Time) time.Time {
	utc := now.UTC()
	return time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
}
