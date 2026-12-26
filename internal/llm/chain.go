package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

// Cooldown policy (Parte 2.5). backoff() doubles the base by the number of
// prior failures stored in provider_state.
const (
	authCooldown   = 24 * time.Hour // 401/403: invalid key, do not retry sooner
	creditCooldown = 6 * time.Hour  // 402
	rateLimitBase  = 60 * time.Second
	rateLimitMax   = 6 * time.Hour
	serverBase     = 2 * time.Minute
	serverMax      = 30 * time.Minute
)

// AlertEvent is one admin notification emitted by the chain. Discord wiring
// lands with later parts; the default handler logs a warning.
type AlertEvent struct {
	Kind          string // "auth" | "credit"
	Provider      string
	Message       string
	CooldownUntil time.Time
}

// StateStore is the persistence the chain needs. *store.Store implements it.
type StateStore interface {
	RecordUsage(ctx context.Context, entry store.UsageEntry) error
	GetProviderState(ctx context.Context, providerName string) (*store.ProviderState, error)
	RecordProviderFailure(ctx context.Context, providerName string, cooldownUntil time.Time, lastError string) error
	ClearProviderFailure(ctx context.Context, providerName string) error
}

// ChainOptions tunes one chain instance.
type ChainOptions struct {
	// UsageKind labels usage_log rows ("eval", "cv_extract", ...).
	UsageKind string
	// Now overrides the wall clock (tests).
	Now func() time.Time
	// OnAlert receives admin alerts for auth/credit failures.
	OnAlert func(AlertEvent)
}

// LLMChainProvider walks an ordered provider chain, skipping providers in
// cooldown, persisting cooldowns in provider_state and accounting every call
// in usage_log. It satisfies Provider so callers stay chain-agnostic.
type LLMChainProvider struct {
	name      string
	aliases   []string
	providers []Provider
	settings  map[string]ProviderSettings
	usageKind string
	store     StateStore
	now       func() time.Time
	onAlert   func(AlertEvent)

	mu        sync.Mutex
	cooldowns map[string]time.Time
	failCount map[string]int
	loaded    map[string]bool
}

// NewLLMChainProvider builds one chain over the given aliases (already
// ordered and filtered by the caller: LLM_CHAIN or LLM_CV_CHAIN).
func NewLLMChainProvider(cfg *ChainsConfig, aliases []string, st StateStore, opts ChainOptions) *LLMChainProvider {
	providers := make([]Provider, 0, len(aliases))
	for _, alias := range aliases {
		if provider, ok := cfg.Providers[alias]; ok {
			providers = append(providers, provider)
		}
	}
	usageKind := strings.TrimSpace(opts.UsageKind)
	if usageKind == "" {
		usageKind = "eval"
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	onAlert := opts.OnAlert
	if onAlert == nil {
		onAlert = func(event AlertEvent) {
			slog.Warn("llm: provider alert",
				slog.String("kind", event.Kind),
				slog.String("provider", event.Provider),
				slog.String("message", event.Message))
		}
	}
	return &LLMChainProvider{
		name:      "chain:" + strings.Join(aliases, "+"),
		aliases:   append([]string{}, aliases...),
		providers: providers,
		settings:  cfg.Settings,
		usageKind: usageKind,
		store:     st,
		now:       now,
		onAlert:   onAlert,
		cooldowns: map[string]time.Time{},
		failCount: map[string]int{},
		loaded:    map[string]bool{},
	}
}

func (c *LLMChainProvider) Name() string { return c.name }
func (c *LLMChainProvider) Kind() string { return "chain" }

// SupportsPDF reports whether any chain member reads PDFs; used to decide if
// /cv subir can run against this chain.
func (c *LLMChainProvider) SupportsPDF() bool {
	for _, provider := range c.providers {
		if provider.SupportsPDF() {
			return true
		}
	}
	return false
}

// Aliases returns the ordered provider names of the chain (no secrets).
func (c *LLMChainProvider) Aliases() []string {
	return append([]string{}, c.aliases...)
}

// Complete tries every provider in order until one returns a usable answer.
// Providers in cooldown are skipped; typed failures persist a cooldown before
// the next provider is tried.
func (c *LLMChainProvider) Complete(ctx context.Context, req CompleteRequest) (CompleteResponse, error) {
	if len(c.providers) == 0 {
		return CompleteResponse{}, ErrNoProvider
	}

	var lastErr error
	for _, provider := range c.providers {
		if err := ctx.Err(); err != nil {
			return CompleteResponse{}, fmt.Errorf("llm: chain %s canceled: %w", c.name, err)
		}
		if len(req.PDF) > 0 && !provider.SupportsPDF() {
			// The CV chain is filtered at load time, so this only guards
			// against runtime misconfiguration; no cooldown applies.
			slog.Debug("llm: skipping provider without PDF support",
				slog.String("provider", provider.Name()))
			continue
		}
		if until := c.cooldownUntil(ctx, provider.Name()); c.now().Before(until) {
			slog.Info("llm: skipping provider in cooldown",
				slog.String("provider", provider.Name()),
				slog.String("until", until.Format(time.RFC3339)))
			continue
		}

		response, err := provider.Complete(ctx, req)
		if err == nil && ctx.Err() != nil {
			// The caller's context ended while the provider was thinking;
			// the result is unusable and the chain must stop.
			return CompleteResponse{}, fmt.Errorf("llm: chain %s canceled: %w", c.name, ctx.Err())
		}
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				if ctx.Err() != nil {
					// The caller's context ended: stop the whole chain.
					return CompleteResponse{}, fmt.Errorf("llm: chain %s canceled: %w", c.name, err)
				}
				// Provider-side HTTP timeout: treat as a typed timeout.
				err = &ProviderError{Provider: provider.Name(), Err: fmt.Errorf("%w: %v", ErrTimeout, err)}
			}
			lastErr = err
			if !c.handleFailure(ctx, provider.Name(), err) {
				// Caller context ended while recording state.
				return CompleteResponse{}, fmt.Errorf("llm: chain %s canceled: %w", c.name, ctx.Err())
			}
			continue
		}

		if req.JSONMode {
			if !validJSONOutput(response.Text) {
				badErr := &ProviderError{
					Provider: provider.Name(),
					Err:      fmt.Errorf("%w: response is not valid JSON", ErrBadOutput),
				}
				lastErr = badErr
				c.recordUsage(ctx, provider.Name(), response, 0, false)
				continue
			}
		}

		settings := c.settings[provider.Name()]
		cost := settings.CostUSD(response.TokensIn, response.TokensCachedIn, response.TokensOut)
		c.recordUsage(ctx, provider.Name(), response, cost, true)
		c.clearFailure(ctx, provider.Name())
		return response, nil
	}

	if lastErr == nil {
		lastErr = ErrNoProvider
	}
	return CompleteResponse{}, fmt.Errorf("llm: chain %s exhausted: %w", c.name, lastErr)
}

// handleFailure records usage, persists the cooldown and fires admin alerts.
// It returns false when the caller context ended mid-flight.
func (c *LLMChainProvider) handleFailure(ctx context.Context, providerName string, err error) bool {
	c.recordUsage(ctx, providerName, CompleteResponse{}, 0, false)
	if ctx.Err() != nil {
		return false
	}

	var providerErr *ProviderError
	cause := unwrapCause(err)
	if !errors.As(err, &providerErr) {
		providerErr = &ProviderError{Provider: providerName, Err: cause}
	}

	previousFails := 0
	c.cooldownUntil(ctx, providerName) // ensures state (incl. failCount) is loaded
	c.mu.Lock()
	previousFails = c.failCount[providerName]
	c.mu.Unlock()
	var cooldown time.Duration
	switch {
	case errors.Is(cause, ErrAuth):
		cooldown = authCooldown
	case errors.Is(cause, ErrNoCredit):
		cooldown = creditCooldown
	case errors.Is(cause, ErrRateLimit):
		cooldown = providerErr.RetryAfter
		if cooldown <= 0 {
			cooldown = backoff(rateLimitBase, rateLimitMax, previousFails)
		}
	default:
		// ErrServer, ErrTimeout, transport and unknown errors share the
		// conservative server policy.
		cooldown = backoff(serverBase, serverMax, previousFails)
	}

	until := c.now().Add(cooldown)
	c.setCooldown(providerName, until, previousFails+1)
	if ctx.Err() == nil {
		lastError := snippet(providerErr.Error(), c.settings[providerName].APIKey)
		if lastError == "" {
			lastError = cause.Error()
		}
		if recordErr := c.store.RecordProviderFailure(ctx, providerName, until, lastError); recordErr != nil {
			slog.Warn("llm: could not persist provider cooldown",
				slog.String("provider", providerName), slog.String("error", recordErr.Error()))
		}
	}

	switch {
	case errors.Is(cause, ErrAuth):
		c.onAlert(AlertEvent{
			Kind:          "auth",
			Provider:      providerName,
			Message:       "API key inválida o sin acceso; proveedor en cooldown 24h",
			CooldownUntil: until,
		})
	case errors.Is(cause, ErrNoCredit):
		c.onAlert(AlertEvent{
			Kind:          "credit",
			Provider:      providerName,
			Message:       "Sin saldo en la cuenta del proveedor; cooldown 6h",
			CooldownUntil: until,
		})
	}

	slog.Warn("llm: provider call failed",
		slog.String("provider", providerName),
		slog.String("error", redact(err.Error(), c.settings[providerName].APIKey)),
		slog.String("cooldown", cooldown.String()))
	return true
}

func (c *LLMChainProvider) recordUsage(ctx context.Context, providerName string, response CompleteResponse, cost float64, ok bool) {
	if c.store == nil {
		return
	}
	entry := store.UsageEntry{
		TS:             c.now(),
		Kind:           c.usageKind,
		Provider:       providerName,
		Model:          response.Model,
		TokensIn:       response.TokensIn,
		TokensCachedIn: response.TokensCachedIn,
		TokensOut:      response.TokensOut,
		CostUSD:        cost,
		OK:             ok,
	}
	if err := c.store.RecordUsage(ctx, entry); err != nil {
		slog.Warn("llm: could not record usage",
			slog.String("provider", providerName), slog.String("error", err.Error()))
	}
}

// cooldownUntil returns the provider cooldown, reading provider_state once per
// process. Survives restarts because the source of truth is the database.
func (c *LLMChainProvider) cooldownUntil(ctx context.Context, providerName string) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded[providerName] {
		c.loaded[providerName] = true
		if state, err := c.store.GetProviderState(ctx, providerName); err == nil && state != nil {
			if state.CooldownUntil != nil {
				c.cooldowns[providerName] = *state.CooldownUntil
			}
			c.failCount[providerName] = state.FailCount
		} else if err != nil {
			slog.Warn("llm: could not read provider state",
				slog.String("provider", providerName), slog.String("error", err.Error()))
		}
	}
	return c.cooldowns[providerName]
}

func (c *LLMChainProvider) setCooldown(providerName string, until time.Time, failCount int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cooldowns[providerName] = until
	c.failCount[providerName] = failCount
	c.loaded[providerName] = true
}

func (c *LLMChainProvider) clearFailure(ctx context.Context, providerName string) {
	c.mu.Lock()
	c.cooldowns[providerName] = time.Time{}
	c.failCount[providerName] = 0
	c.mu.Unlock()
	if err := c.store.ClearProviderFailure(ctx, providerName); err != nil {
		slog.Warn("llm: could not clear provider failure",
			slog.String("provider", providerName), slog.String("error", err.Error()))
	}
}

// backoff doubles base by failCount iterations, capped at max.
func backoff(base, max time.Duration, failCount int) time.Duration {
	duration := base
	for i := 0; i < failCount && duration < max; i++ {
		duration *= 2
	}
	if duration > max {
		duration = max
	}
	return duration
}

// unwrapCause walks an error chain and returns the deepest typed cause.
func unwrapCause(err error) error {
	for {
		var providerErr *ProviderError
		if errors.As(err, &providerErr) && providerErr.Err != nil {
			err = providerErr.Err
			continue
		}
		return err
	}
}

// validJSONOutput checks that a completion is bare JSON, tolerating a single
// markdown code fence wrapper.
func validJSONOutput(text string) bool {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "```") {
		trimmed = strings.TrimPrefix(trimmed, "```json")
		trimmed = strings.TrimPrefix(trimmed, "```JSON")
		trimmed = strings.TrimPrefix(trimmed, "```")
		trimmed = strings.TrimSuffix(strings.TrimSpace(trimmed), "```")
	}
	return json.Valid([]byte(trimmed)) && strings.TrimSpace(trimmed) != ""
}
