package profiler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/llm"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

const (
	// DefaultDailyBudget is the default global daily LLM call budget for
	// keyword profiling (KEYWORD_PROFILE_DAILY_BUDGET).
	DefaultDailyBudget = 20
	// DefaultDebounce is the default wait that groups rapid keyword edits into
	// one LLM call (KEYWORD_PROFILE_DEBOUNCE_SECONDS).
	DefaultDebounce = 90 * time.Second
	// DefaultGuildHourlyLimit is the default per-guild hourly LLM call limit
	// (KEYWORD_PROFILE_GUILD_HOURLY_LIMIT).
	DefaultGuildHourlyLimit = 5
	// DefaultProfileVersion invalidates stored profiles when heuristics change.
	DefaultProfileVersion int64 = 1

	usageDayLayout = "2006-01-02"
)

// Clock provides the current time so debounce, resets and quotas are testable.
type Clock interface {
	Now() time.Time
}

// SystemClock reports the real wall clock.
type SystemClock struct{}

// Now returns time.Now().UTC().
func (SystemClock) Now() time.Time { return time.Now().UTC() }

// Store is the persistence subset KeywordProfiler needs. *store.Store
// satisfies it, and tests can substitute an in-memory fake.
type Store interface {
	GetMonitorConfigs(ctx context.Context) ([]store.GuildMonitorConfig, error)
	GetGuildConfig(ctx context.Context, guildID int64) (store.GuildMonitorConfig, error)
	GetGuildKeywordProfile(ctx context.Context, guildID int64) (*store.KeywordProfile, error)
	SaveGuildKeywordProfile(ctx context.Context, profile store.KeywordProfile) error
	MarkGuildProfileDirty(ctx context.Context, guildID int64, keywordsHash string, recomputeAfter time.Time) error
	MarkGuildProfileFailed(ctx context.Context, guildID int64, lastError string, recomputeAfter time.Time) error
	ListDueKeywordProfiles(ctx context.Context, now time.Time, limit int) ([]store.KeywordProfile, error)
	RequeueProfilesForNewDay(ctx context.Context, newDayStart time.Time) (int64, error)

	GetTermScores(ctx context.Context, terms []string) (map[string]store.TermScore, error)
	PutTermScore(ctx context.Context, score store.TermScore) error
	GetGuildProfileTerms(ctx context.Context, guildID int64) ([]store.TermScore, error)
	ReplaceGuildProfileTerms(ctx context.Context, guildID int64, scores []store.TermScore) error

	GetDailyUsage(ctx context.Context, dayUTC, scope string) (int64, error)
	IncrementDailyUsage(ctx context.Context, dayUTC, scope string, delta int) (int64, error)
	RecordDailyLLMTokenUsage(
		ctx context.Context, dayUTC string, guildID int64, feature, provider, model string,
		usage store.LLMTokenUsage,
	) error
}

// Config configures a KeywordProfiler. Zero values receive defaults.
type Config struct {
	// DailyBudget is the global daily LLM call budget.
	DailyBudget int
	// Debounce groups rapid keyword edits before profiling.
	Debounce time.Duration
	// GuildHourlyLimit caps LLM calls per guild in a rolling hour.
	GuildHourlyLimit int
	// ProfileVersion is stored with profiles; bumping it forces reprofiling.
	ProfileVersion int64
	// Clock is injectable for deterministic tests.
	Clock Clock
	// Logger receives operational logs; nil uses slog.Default().
	Logger *slog.Logger
}

// KeywordProfiler scores guild keywords with a Go heuristic as immediate base
// and an optional LLM profile protected by caching, debounce, limits and daily
// retries.
type KeywordProfiler struct {
	store Store
	llm   llm.Client
	cfg   Config

	titleOnly       map[string]struct{}
	contextRequired map[string]struct{}
	normal          map[string]struct{}

	processMu sync.Mutex

	mu         sync.Mutex
	lastDay    string
	guildCalls map[int64][]time.Time
}

var _ Clock = SystemClock{}

// NewKeywordProfiler builds a profiler. A nil llm client is valid and leaves
// the profiler in clean heuristic mode. titleOnly, contextRequired and normal
// are the editable policy lists loaded from internal/data/keyword_policies.json.
func NewKeywordProfiler(st Store, client llm.Client, cfg Config, titleOnly, contextRequired, normal map[string]struct{}) *KeywordProfiler {
	cfg = normalizeConfig(cfg)
	return &KeywordProfiler{
		store:           st,
		llm:             client,
		cfg:             cfg,
		titleOnly:       titleOnly,
		contextRequired: contextRequired,
		normal:          normal,
		guildCalls:      make(map[int64][]time.Time),
	}
}

func normalizeConfig(cfg Config) Config {
	if cfg.DailyBudget <= 0 {
		cfg.DailyBudget = DefaultDailyBudget
	}
	if cfg.Debounce <= 0 {
		cfg.Debounce = DefaultDebounce
	}
	if cfg.GuildHourlyLimit <= 0 {
		cfg.GuildHourlyLimit = DefaultGuildHourlyLimit
	}
	if cfg.ProfileVersion <= 0 {
		cfg.ProfileVersion = DefaultProfileVersion
	}
	if cfg.Clock == nil {
		cfg.Clock = SystemClock{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return cfg
}

func (p *KeywordProfiler) now() time.Time {
	return p.cfg.Clock.Now().UTC()
}

type promptTerm struct {
	Weight string `json:"weight"`
	Policy string `json:"policy"`
	Reason string `json:"reason,omitempty"`
}

type profilePrompt struct {
	Keywords    []string              `json:"keywords"`
	NewTerms    []string              `json:"new_terms"`
	CachedTerms map[string]promptTerm `json:"cached_terms,omitempty"`
}

type profileResponse struct {
	Summary string                `json:"summary"`
	Terms   map[string]promptTerm `json:"terms"`
}

const profileSystemPrompt = `Eres un clasificador de palabras clave de búsqueda de empleo.
Devuelve SOLO un objeto JSON válido con esta forma:
{"summary":"resumen breve del perfil del servidor (máx. 400 caracteres)","terms":{"<termino>":{"weight":"low|medium|high","policy":"normal|context_required|title_only","reason":"motivo breve"}}}
Reglas:
- "high": frase específica o rol técnico claro; "medium": término estándar; "low": término genérico, ambiguo o muy corto.
- "title_only": solo tiene sentido en el título; úsalo para siglas ultra cortas y ambiguas (ej. "it", "ti", "qa", "go") que en descripción generan falsos positivos.
- "context_required": requiere corroboración/contexto; úsalo para términos genéricos de una sola palabra muy amplios (ej. "desarrollo", "soporte", "datos", "redes", "operaciones").
- "normal": puede evaluarse en título o descripción; úsalo para términos de rol técnico específicos (ej. "desarrollador", "developer", "ingeniero de software", "devops", "backend", "frontend").
- Evalúa principalmente "new_terms" y añade solo ajustes contextuales necesarios en "terms".
- Responde en español y no incluyas texto fuera del JSON.`

// MarkDirty queues a guild profile refresh. It applies the global term cache
// and Go heuristic immediately, then schedules a debounced LLM evaluation.
// When the guild already has an llm_ready profile for the same keyword hash and
// profile version, MarkDirty is a zero-call no-op.
func (p *KeywordProfiler) MarkDirty(ctx context.Context, guildID int64, keywords []string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("mark keyword profile dirty: %w", err)
	}
	p.processMu.Lock()
	defer p.processMu.Unlock()
	now := p.now()
	canonical := normalizedKeywords(keywords)
	hash := ComputeKeywordsHash(keywords)

	profile, err := p.store.GetGuildKeywordProfile(ctx, guildID)
	if err != nil {
		return fmt.Errorf("mark keyword profile dirty: read profile: %w", err)
	}
	if profile != nil &&
		profile.KeywordsHash == hash &&
		profile.ProfileVersion == p.cfg.ProfileVersion &&
		profile.Status == store.ProfileStatusLLMReady {
		return nil
	}

	if len(canonical) == 0 {
		attempts := 0
		if profile != nil {
			attempts = profile.Attempts
		}
		if err := p.saveHeuristicProfile(ctx, guildID, canonical, hash, attempts, "", now); err != nil {
			return fmt.Errorf("mark keyword profile dirty: %w", err)
		}
		return nil
	}

	if err := p.populateBaseTerms(ctx, guildID, canonical, now); err != nil {
		return fmt.Errorf("mark keyword profile dirty: %w", err)
	}
	recomputeAfter := now.Add(p.cfg.Debounce)
	if err := p.store.MarkGuildProfileDirty(ctx, guildID, hash, recomputeAfter); err != nil {
		return fmt.Errorf("mark keyword profile dirty: %w", err)
	}
	p.cfg.Logger.Debug(
		"keyword profile marked dirty",
		"guild_id", guildID,
		"keywords_hash", hash,
		"recompute_after", recomputeAfter.Format(time.RFC3339),
	)
	return nil
}

// EnqueueMissingGuilds implements the staggered backfill: guilds without a
// profile or with an outdated keywords hash / profile version are queued as
// pending due now. ProcessPending then consumes them a few per tick.
func (p *KeywordProfiler) EnqueueMissingGuilds(ctx context.Context) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("enqueue missing keyword profiles: %w", err)
	}
	configs, err := p.store.GetMonitorConfigs(ctx)
	if err != nil {
		return 0, fmt.Errorf("enqueue missing keyword profiles: %w", err)
	}
	now := p.now()
	queued := 0
	for _, cfg := range configs {
		if len(cfg.Keywords) == 0 {
			continue
		}
		canonical := normalizedKeywords(cfg.Keywords)
		if len(canonical) == 0 {
			continue
		}
		hash := ComputeKeywordsHash(cfg.Keywords)
		profile, err := p.store.GetGuildKeywordProfile(ctx, cfg.GuildID)
		if err != nil {
			return queued, fmt.Errorf("enqueue missing keyword profiles: read guild %d: %w", cfg.GuildID, err)
		}
		if profile != nil &&
			profile.KeywordsHash == hash &&
			profile.ProfileVersion == p.cfg.ProfileVersion {
			continue
		}
		if err := p.populateBaseTerms(ctx, cfg.GuildID, canonical, now); err != nil {
			return queued, fmt.Errorf("enqueue missing keyword profiles: guild %d: %w", cfg.GuildID, err)
		}
		if err := p.store.MarkGuildProfileDirty(ctx, cfg.GuildID, hash, now); err != nil {
			return queued, fmt.Errorf("enqueue missing keyword profiles: guild %d: %w", cfg.GuildID, err)
		}
		queued++
	}
	return queued, nil
}

// ProcessPending processes up to maxPerTick due profiles. It performs the UTC
// day-change requeue, enforces the global daily budget and per-guild hourly
// limit, persists LLM results and falls back to the Go heuristic whenever the
// LLM is unavailable or returns invalid JSON.
func (p *KeywordProfiler) ProcessPending(ctx context.Context, maxPerTick int) (int, error) {
	if maxPerTick < 1 {
		return 0, errors.New("process pending keyword profiles: max per tick must be positive")
	}
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("process pending keyword profiles: %w", err)
	}

	p.processMu.Lock()
	defer p.processMu.Unlock()

	now := p.now()
	if err := p.handleNewDay(ctx, now); err != nil {
		return 0, err
	}
	due, err := p.store.ListDueKeywordProfiles(ctx, now, maxPerTick)
	if err != nil {
		return 0, fmt.Errorf("process pending keyword profiles: %w", err)
	}

	processed := 0
	for _, profile := range due {
		if err := ctx.Err(); err != nil {
			return processed, fmt.Errorf("process pending keyword profiles: %w", err)
		}
		ok, err := p.processProfile(ctx, profile, now)
		if err != nil {
			return processed, err
		}
		if ok {
			processed++
		}
	}
	return processed, nil
}

// handleNewDay detects a UTC calendar day change. On a new day, pending/failed
// profiles scheduled before the new day start are requeued so nothing is left
// in limbo after a daily budget/quota reset.
func (p *KeywordProfiler) handleNewDay(ctx context.Context, now time.Time) error {
	day := now.UTC().Format(usageDayLayout)
	p.mu.Lock()
	changed := p.lastDay != day
	p.mu.Unlock()
	if !changed {
		return nil
	}

	dayStart := startOfUTCDay(now)
	count, err := p.store.RequeueProfilesForNewDay(ctx, dayStart)
	if err != nil {
		return fmt.Errorf("reset keyword profiles for new day: %w", err)
	}
	p.mu.Lock()
	p.lastDay = day
	p.mu.Unlock()

	p.cfg.Logger.Info(
		"keyword profiler new UTC day reset",
		"day_utc", day,
		"requeued_profiles", count,
	)
	return nil
}

func (p *KeywordProfiler) processProfile(
	ctx context.Context, profile store.KeywordProfile, now time.Time,
) (bool, error) {
	cfg, err := p.store.GetGuildConfig(ctx, profile.GuildID)
	if err != nil {
		return false, fmt.Errorf("process keyword profile guild %d: read config: %w", profile.GuildID, err)
	}
	canonical := normalizedKeywords(cfg.Keywords)
	hash := ComputeKeywordsHash(cfg.Keywords)

	if profile.KeywordsHash == hash &&
		profile.ProfileVersion == p.cfg.ProfileVersion &&
		profile.Status == store.ProfileStatusLLMReady {
		return false, nil
	}

	if len(canonical) == 0 {
		if err := p.saveHeuristicProfile(ctx, profile.GuildID, canonical, hash, profile.Attempts, "", now); err != nil {
			return false, fmt.Errorf("process keyword profile guild %d: %w", profile.GuildID, err)
		}
		return true, nil
	}

	if p.llm == nil || !p.llm.Enabled() {
		if err := p.saveHeuristicProfile(ctx, profile.GuildID, canonical, hash, profile.Attempts, "", now); err != nil {
			return false, fmt.Errorf("process keyword profile guild %d: heuristic fallback: %w", profile.GuildID, err)
		}
		return true, nil
	}

	allowed, retryAt := p.checkGuildQuota(profile.GuildID, now)
	if !allowed {
		if err := p.populateBaseTerms(ctx, profile.GuildID, canonical, now); err != nil {
			return false, fmt.Errorf("process keyword profile guild %d: base terms: %w", profile.GuildID, err)
		}
		if err := p.reschedulePending(
			ctx, profile, hash, retryAt,
			"guild hourly LLM limit reached", profile.Attempts, now,
		); err != nil {
			return false, fmt.Errorf("process keyword profile guild %d: reschedule: %w", profile.GuildID, err)
		}
		p.cfg.Logger.Warn(
			"keyword profile delayed by guild hourly limit",
			"guild_id", profile.GuildID,
			"recompute_after", retryAt.Format(time.RFC3339),
		)
		return false, nil
	}

	day := now.UTC().Format(usageDayLayout)
	usage, err := p.store.GetDailyUsage(ctx, day, store.UsageScopeKeywordProfiler)
	if err != nil {
		return false, fmt.Errorf("process keyword profile guild %d: daily usage: %w", profile.GuildID, err)
	}
	if usage >= int64(p.cfg.DailyBudget) {
		if err := p.populateBaseTerms(ctx, profile.GuildID, canonical, now); err != nil {
			return false, fmt.Errorf("process keyword profile guild %d: base terms: %w", profile.GuildID, err)
		}
		retryAt := nextUTCMidnight(now)
		if err := p.reschedulePending(
			ctx, profile, hash, retryAt,
			"daily keyword profile budget exhausted", profile.Attempts, now,
		); err != nil {
			return false, fmt.Errorf("process keyword profile guild %d: defer daily budget: %w", profile.GuildID, err)
		}
		p.cfg.Logger.Warn(
			"keyword profile deferred until next UTC day (daily budget exhausted)",
			"guild_id", profile.GuildID,
			"recompute_after", retryAt.Format(time.RFC3339),
		)
		return false, nil
	}

	cached, err := p.store.GetTermScores(ctx, canonical)
	if err != nil {
		return false, fmt.Errorf("process keyword profile guild %d: term cache: %w", profile.GuildID, err)
	}
	newTerms := make([]string, 0, len(canonical))
	newSet := make(map[string]struct{}, len(canonical))
	promptCached := make(map[string]promptTerm)
	for _, term := range canonical {
		score, ok := cached[term]
		if ok && score.Source == store.TermSourceLLM {
			promptCached[term] = promptTerm{
				Weight: score.Weight,
				Policy: score.Policy,
				Reason: score.Reason,
			}
			continue
		}
		newTerms = append(newTerms, term)
		newSet[term] = struct{}{}
	}
	payload, err := json.Marshal(profilePrompt{
		Keywords:    canonical,
		NewTerms:    newTerms,
		CachedTerms: promptCached,
	})
	if err != nil {
		return false, fmt.Errorf("process keyword profile guild %d: encode prompt: %w", profile.GuildID, err)
	}

	response, callErr := p.llm.Complete(ctx, llm.Request{
		SystemPrompt: profileSystemPrompt,
		UserPrompt:   string(payload),
		JSONMode:     true,
		MaxTokens:    900,
		Temperature:  0,
	})
	if callErr != nil {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("process keyword profile guild %d: %w", profile.GuildID, err)
		}
		if errors.Is(callErr, llm.ErrDailyQuotaExhausted) {
			if err := p.populateBaseTerms(ctx, profile.GuildID, canonical, now); err != nil {
				return false, fmt.Errorf("process keyword profile guild %d: base terms: %w", profile.GuildID, err)
			}
			retryAt := nextUTCMidnight(now)
			if err := p.reschedulePending(
				ctx, profile, hash, retryAt,
				"llm daily quota exhausted: "+callErr.Error(), profile.Attempts+1, now,
			); err != nil {
				return false, fmt.Errorf("process keyword profile guild %d: defer quota: %w", profile.GuildID, err)
			}
			p.cfg.Logger.Warn(
				"keyword profile deferred until next UTC day (LLM daily quota exhausted)",
				"guild_id", profile.GuildID,
				"recompute_after", retryAt.Format(time.RFC3339),
			)
			return false, nil
		}
		if errors.Is(callErr, llm.ErrNoProviders) || errors.Is(callErr, llm.ErrInvalidResponse) {
			if err := p.saveHeuristicProfile(
				ctx, profile.GuildID, canonical, hash, profile.Attempts+1, callErr.Error(), now,
			); err != nil {
				return false, fmt.Errorf("process keyword profile guild %d: heuristic fallback: %w", profile.GuildID, err)
			}
			return true, nil
		}
		if err := p.populateBaseTerms(ctx, profile.GuildID, canonical, now); err != nil {
			return false, fmt.Errorf("process keyword profile guild %d: base terms: %w", profile.GuildID, err)
		}
		retryAt := now.Add(p.cfg.Debounce)
		if err := p.store.MarkGuildProfileFailed(
			ctx, profile.GuildID,
			truncateRunes(sanitizeText(callErr.Error()), maxErrorRunes),
			retryAt,
		); err != nil {
			return false, fmt.Errorf("process keyword profile guild %d: mark failed: %w", profile.GuildID, err)
		}
		p.cfg.Logger.Warn(
			"keyword profile LLM call failed; heuristic base kept and retry scheduled",
			"guild_id", profile.GuildID,
			"error", callErr.Error(),
			"recompute_after", retryAt.Format(time.RFC3339),
		)
		return false, nil
	}

	// Solo contamos llamadas de LLM realmente exitosas hacia el presupuesto
	// diario y la cuota de servidor: los fallos transitorios no deben consumir
	// cuota ni deferrar servidores hasta el próximo UTC.
	p.recordGuildCall(profile.GuildID, now)
	if err := p.store.RecordDailyLLMTokenUsage(
		ctx, day, profile.GuildID, store.LLMUsageFeatureKeywordProfiler,
		response.Provider, response.Model,
		store.LLMTokenUsage{
			PromptTokens:     response.Usage.PromptTokens,
			CompletionTokens: response.Usage.CompletionTokens,
			TotalTokens:      response.Usage.TotalTokens,
			Reported:         response.Usage.Reported,
		},
	); err != nil {
		p.cfg.Logger.Warn(
			"keyword profiler token usage could not be recorded",
			"guild_id", profile.GuildID,
			"provider", response.Provider,
			"model", response.Model,
			"error", err,
		)
	}
	if _, err := p.store.IncrementDailyUsage(ctx, day, store.UsageScopeKeywordProfiler, 1); err != nil {
		return false, fmt.Errorf("process keyword profile guild %d: daily usage: %w", profile.GuildID, err)
	}
	if _, err := p.store.IncrementDailyUsage(
		ctx, day, store.GuildProfilerUsageScope(profile.GuildID), 1,
	); err != nil {
		return false, fmt.Errorf("process keyword profile guild %d: guild usage: %w", profile.GuildID, err)
	}

	summary, responseScores, parseErr := parseProfileResponse(response.Text, canonical)
	if parseErr != nil {
		if err := p.saveHeuristicProfile(
			ctx, profile.GuildID, canonical, hash, profile.Attempts+1,
			"invalid LLM JSON: "+parseErr.Error(), now,
		); err != nil {
			return false, fmt.Errorf("process keyword profile guild %d: heuristic fallback: %w", profile.GuildID, err)
		}
		p.cfg.Logger.Warn(
			"keyword profile invalid LLM JSON; fell back to heuristic",
			"guild_id", profile.GuildID,
			"provider", response.Provider,
			"error", parseErr.Error(),
		)
		return true, nil
	}

	baseScores, err := p.baseTermScores(ctx, canonical, now)
	if err != nil {
		return false, fmt.Errorf("process keyword profile guild %d: base terms: %w", profile.GuildID, err)
	}
	finalMap := make(map[string]store.TermScore, len(baseScores))
	for _, score := range baseScores {
		finalMap[score.Term] = score
	}
	for term, score := range responseScores {
		validated := score
		validated.Term = term
		validated.ProfileVersion = p.cfg.ProfileVersion
		validated.UpdatedAt = now
		if _, isNew := newSet[term]; isNew {
			global := validated
			global.Source = store.TermSourceLLM
			if err := p.store.PutTermScore(ctx, global); err != nil {
				return false, fmt.Errorf("process keyword profile guild %d: cache term %q: %w", profile.GuildID, term, err)
			}
		}
		finalMap[term] = validated
	}
	finalScores := make([]store.TermScore, 0, len(canonical))
	for _, term := range canonical {
		score, ok := finalMap[term]
		if !ok || !validWeight(score.Weight) || !validPolicy(score.Policy) {
			score = HeuristicTermScore(term, p.titleOnly, p.contextRequired, p.normal)
			score.ProfileVersion = p.cfg.ProfileVersion
			score.UpdatedAt = now
		}
		finalScores = append(finalScores, score)
	}

	latest, err := p.store.GetGuildKeywordProfile(ctx, profile.GuildID)
	if err != nil {
		return false, fmt.Errorf("process keyword profile guild %d: re-read profile: %w", profile.GuildID, err)
	}
	if latest != nil && latest.KeywordsHash != hash {
		// A newer keyword edit won the race; keep its pending debounce intact.
		p.cfg.Logger.Debug(
			"keyword profile result discarded after newer keyword edit",
			"guild_id", profile.GuildID,
		)
		return false, nil
	}

	if err := p.store.ReplaceGuildProfileTerms(ctx, profile.GuildID, finalScores); err != nil {
		return false, fmt.Errorf("process keyword profile guild %d: save terms: %w", profile.GuildID, err)
	}
	if summary == "" {
		summary = HeuristicSummary(canonical)
	}
	attempts := profile.Attempts + 1
	if latest != nil && latest.Attempts >= attempts {
		attempts = latest.Attempts + 1
	}
	if err := p.store.SaveGuildKeywordProfile(ctx, store.KeywordProfile{
		GuildID:        profile.GuildID,
		KeywordsHash:   hash,
		ProfileVersion: p.cfg.ProfileVersion,
		Summary:        summary,
		Status:         store.ProfileStatusLLMReady,
		Attempts:       attempts,
		LastError:      "",
		UpdatedAt:      now,
	}); err != nil {
		return false, fmt.Errorf("process keyword profile guild %d: save profile: %w", profile.GuildID, err)
	}
	p.cfg.Logger.Debug(
		"keyword profile ready",
		"guild_id", profile.GuildID,
		"provider", response.Provider,
		"model", response.Model,
		"keywords_hash", hash,
	)
	return true, nil
}

// KeywordProfileView is the display-oriented snapshot of a guild's keyword
// profile used by admin commands (for example /list-keywords). It is built
// exclusively from local data and never calls the LLM.
type KeywordProfileView struct {
	// Rules are the resolved matcher rules, one per keyword in the order
	// supplied (guild profile terms -> global cache -> Go heuristic).
	Rules []matching.KeywordRule
	// Summary is the stored profile summary. It is empty when no profile row
	// matches the current keywords and profile version.
	Summary string
	// Pending reports whether a detailed LLM evaluation is still queued for
	// the current keywords (profile status pending or failed).
	Pending bool
}

// ProfileView resolves the display view for a guild's keywords: rules come
// from BuildRules, Summary only reflects a settled profile (llm_ready or
// heuristic) whose keywords hash and profile version match the given
// keywords, and Pending reports a queued evaluation for the current keywords
// regardless of the stored profile version (rows freshly marked dirty by
// MarkDirty carry version 0 until they are processed).
func (p *KeywordProfiler) ProfileView(
	ctx context.Context, guildID int64, keywords []string,
) (KeywordProfileView, error) {
	if err := ctx.Err(); err != nil {
		return KeywordProfileView{}, fmt.Errorf("read keyword profile view: %w", err)
	}
	rules, _ := p.BuildRules(ctx, guildID, keywords)
	view := KeywordProfileView{Rules: rules}
	profile, err := p.store.GetGuildKeywordProfile(ctx, guildID)
	if err != nil {
		return view, fmt.Errorf("read keyword profile view: %w", err)
	}
	if profile != nil && profile.KeywordsHash == ComputeKeywordsHash(keywords) {
		switch profile.Status {
		case store.ProfileStatusPending, store.ProfileStatusFailed:
			view.Pending = true
		case store.ProfileStatusLLMReady, store.ProfileStatusHeuristic:
			if profile.ProfileVersion == p.cfg.ProfileVersion {
				view.Summary = strings.TrimSpace(profile.Summary)
			}
		}
	}
	return view, nil
}

// BuildRules resolves matcher rules with precedence per-guild profile terms ->
// global term cache -> Go heuristic, and returns the best available summary.
func (p *KeywordProfiler) BuildRules(
	ctx context.Context, guildID int64, keywords []string,
) ([]matching.KeywordRule, string) {
	type orderedTerm struct {
		raw  string
		norm string
	}
	ordered := make([]orderedTerm, 0, len(keywords))
	seen := make(map[string]struct{}, len(keywords))
	for _, keyword := range keywords {
		norm := matching.Normalize(keyword)
		if norm == "" {
			continue
		}
		if _, duplicate := seen[norm]; duplicate {
			continue
		}
		seen[norm] = struct{}{}
		ordered = append(ordered, orderedTerm{raw: strings.TrimSpace(keyword), norm: norm})
	}
	fallbackSummary := HeuristicSummary(keywords)
	if len(ordered) == 0 {
		return []matching.KeywordRule{}, fallbackSummary
	}

	canonical := make([]string, 0, len(ordered))
	for _, term := range ordered {
		canonical = append(canonical, term.norm)
	}

	guildTerms, err := p.store.GetGuildProfileTerms(ctx, guildID)
	if err != nil {
		p.cfg.Logger.Warn("build keyword rules: read guild terms failed; using heuristic fallback",
			"guild_id", guildID, "error", err)
		guildTerms = nil
	}
	guildMap := make(map[string]store.TermScore, len(guildTerms))
	for _, score := range guildTerms {
		key := matching.Normalize(score.Term)
		if key == "" {
			continue
		}
		guildMap[key] = score
	}

	globalMap := make(map[string]store.TermScore)
	if len(guildMap) < len(canonical) {
		cached, err := p.store.GetTermScores(ctx, canonical)
		if err != nil {
			p.cfg.Logger.Warn("build keyword rules: read global term cache failed; using heuristic fallback",
				"guild_id", guildID, "error", err)
		} else {
			globalMap = cached
		}
	}

	rules := make([]matching.KeywordRule, 0, len(ordered))
	for _, term := range ordered {
		score, ok := guildMap[term.norm]
		if !ok {
			score, ok = globalMap[term.norm]
		}
		if !ok || !validWeight(score.Weight) || !validPolicy(score.Policy) {
			score = HeuristicTermScore(term.norm, p.titleOnly, p.contextRequired, p.normal)
		}
		keyword := term.raw
		if keyword == "" {
			keyword = term.norm
		}
		rules = append(rules, matching.KeywordRule{
			Keyword: keyword,
			Weight:  matching.KeywordWeight(score.Weight),
			Policy:  matching.KeywordPolicy(score.Policy),
		})
	}

	summary := fallbackSummary
	profile, err := p.store.GetGuildKeywordProfile(ctx, guildID)
	if err != nil {
		p.cfg.Logger.Warn("build keyword rules: read profile failed; using heuristic summary",
			"guild_id", guildID, "error", err)
	} else if profile != nil &&
		profile.KeywordsHash == ComputeKeywordsHash(keywords) &&
		profile.ProfileVersion == p.cfg.ProfileVersion &&
		(profile.Status == store.ProfileStatusLLMReady || profile.Status == store.ProfileStatusHeuristic) &&
		strings.TrimSpace(profile.Summary) != "" {
		summary = profile.Summary
	}
	return rules, summary
}

func (p *KeywordProfiler) populateBaseTerms(
	ctx context.Context, guildID int64, canonical []string, now time.Time,
) error {
	base, err := p.baseTermScores(ctx, canonical, now)
	if err != nil {
		return err
	}
	if err := p.store.ReplaceGuildProfileTerms(ctx, guildID, base); err != nil {
		return fmt.Errorf("replace guild profile terms: %w", err)
	}
	return nil
}

func (p *KeywordProfiler) baseTermScores(
	ctx context.Context, canonical []string, now time.Time,
) ([]store.TermScore, error) {
	cached, err := p.store.GetTermScores(ctx, canonical)
	if err != nil {
		return nil, fmt.Errorf("read global term cache: %w", err)
	}
	result := make([]store.TermScore, 0, len(canonical))
	for _, term := range canonical {
		if score, ok := cached[term]; ok && validWeight(score.Weight) && validPolicy(score.Policy) {
			score.Term = term
			result = append(result, score)
			continue
		}
		score := HeuristicTermScore(term, p.titleOnly, p.contextRequired, p.normal)
		score.ProfileVersion = p.cfg.ProfileVersion
		score.UpdatedAt = now
		if err := p.store.PutTermScore(ctx, score); err != nil {
			return nil, fmt.Errorf("cache heuristic term %q: %w", term, err)
		}
		result = append(result, score)
	}
	return result, nil
}

func (p *KeywordProfiler) saveHeuristicProfile(
	ctx context.Context,
	guildID int64,
	canonical []string,
	hash string,
	attempts int,
	lastError string,
	now time.Time,
) error {
	if err := p.populateBaseTerms(ctx, guildID, canonical, now); err != nil {
		return err
	}
	return p.store.SaveGuildKeywordProfile(ctx, store.KeywordProfile{
		GuildID:        guildID,
		KeywordsHash:   hash,
		ProfileVersion: p.cfg.ProfileVersion,
		Summary:        HeuristicSummary(canonical),
		Status:         store.ProfileStatusHeuristic,
		Attempts:       attempts,
		LastError:      truncateRunes(sanitizeText(lastError), maxErrorRunes),
		UpdatedAt:      now,
	})
}

func (p *KeywordProfiler) reschedulePending(
	ctx context.Context,
	profile store.KeywordProfile,
	hash string,
	retryAt time.Time,
	lastError string,
	attempts int,
	now time.Time,
) error {
	updated := profile
	updated.KeywordsHash = hash
	updated.ProfileVersion = p.cfg.ProfileVersion
	updated.Status = store.ProfileStatusPending
	updated.Attempts = attempts
	updated.LastError = truncateRunes(sanitizeText(lastError), maxErrorRunes)
	updated.RecomputeAfter = retryAt
	updated.UpdatedAt = now
	return p.store.SaveGuildKeywordProfile(ctx, updated)
}

func (p *KeywordProfiler) checkGuildQuota(guildID int64, now time.Time) (bool, time.Time) {
	cutoff := now.Add(-time.Hour)
	p.mu.Lock()
	defer p.mu.Unlock()
	calls := pruneGuildCalls(p.guildCalls[guildID], cutoff)
	if len(calls) == 0 {
		delete(p.guildCalls, guildID)
	} else {
		p.guildCalls[guildID] = calls
	}
	if len(calls) >= p.cfg.GuildHourlyLimit {
		retryAt := calls[0].Add(time.Hour)
		if !retryAt.After(now) {
			retryAt = now.Add(time.Minute)
		}
		return false, retryAt
	}
	return true, time.Time{}
}

func (p *KeywordProfiler) recordGuildCall(guildID int64, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.guildCalls[guildID] = append(p.guildCalls[guildID], now)
}

func pruneGuildCalls(calls []time.Time, cutoff time.Time) []time.Time {
	if len(calls) == 0 {
		return calls
	}
	keep := calls[:0]
	for _, at := range calls {
		if at.After(cutoff) {
			keep = append(keep, at)
		}
	}
	return keep
}

func parseProfileResponse(
	text string, allowedTerms []string,
) (string, map[string]store.TermScore, error) {
	allowed := make(map[string]struct{}, len(allowedTerms))
	for _, term := range allowedTerms {
		allowed[matching.Normalize(term)] = struct{}{}
	}
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "```") {
		if newline := strings.IndexByte(trimmed, '\n'); newline >= 0 {
			trimmed = trimmed[newline+1:]
		}
		trimmed = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(trimmed), "```"))
	}
	if !strings.HasPrefix(trimmed, "{") {
		start := strings.IndexByte(trimmed, '{')
		end := strings.LastIndexByte(trimmed, '}')
		if start >= 0 && end > start {
			trimmed = trimmed[start : end+1]
		}
	}

	var raw profileResponse
	if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
		return "", nil, fmt.Errorf("parse profile JSON: %w", err)
	}
	summary := sanitizeSummary(raw.Summary)
	scores := make(map[string]store.TermScore)
	for rawTerm, value := range raw.Terms {
		term := matching.Normalize(rawTerm)
		if _, ok := allowed[term]; !ok || term == "" {
			continue
		}
		weight := strings.ToLower(strings.TrimSpace(value.Weight))
		policy := strings.ToLower(strings.TrimSpace(value.Policy))
		if !validWeight(weight) || !validPolicy(policy) {
			continue
		}
		scores[term] = store.TermScore{
			Term:   term,
			Weight: weight,
			Policy: policy,
			Reason: sanitizeReason(value.Reason),
			Source: store.TermSourceLLM,
		}
	}
	if summary == "" && len(scores) == 0 {
		return "", nil, errors.New("empty or invalid profile JSON")
	}
	return summary, scores, nil
}

func startOfUTCDay(now time.Time) time.Time {
	utc := now.UTC()
	return time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
}

func nextUTCMidnight(now time.Time) time.Time {
	return startOfUTCDay(now).AddDate(0, 0, 1)
}
