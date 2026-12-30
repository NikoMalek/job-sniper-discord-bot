// Package judge evaluates ambiguous gray-zone job matches with an optional LLM.
// It batches multiple offers per request, caches verdicts in SQLite keyed by
// (job_hash, keywords_hash), bounds calls with a global daily budget, keeps
// prompts compact around the matched text, and falls back safely whenever the
// LLM is unavailable, over budget, or returns invalid JSON.
package judge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/llm"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

const (
	// DefaultDailyBudget is the default per-guild daily call budget for gray
	// zone judging (RELEVANCE_JUDGE_DAILY_BUDGET).
	DefaultDailyBudget = 300
	// DefaultGlobalDailyBudget caps total judge calls across all guilds
	// (RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET).
	DefaultGlobalDailyBudget = 300
	// DefaultMaxBatch is the default number of gray jobs grouped into one LLM
	// request (RELEVANCE_JUDGE_MAX_BATCH).
	DefaultMaxBatch = 10
	// maxExcerptRunes bounds the compact job excerpt sent to the LLM.
	maxExcerptRunes = 700
	// maxReasonRunes bounds each verdict reason stored in the cache.
	maxReasonRunes = 240
	// usageDayLayout is the UTC calendar day key used by llm_daily_usage.
	usageDayLayout = "2006-01-02"
)

// Mode controls how delivery uses gray-zone verdicts.
type Mode string

const (
	// ModeOff never calls the relevance judge.
	ModeOff Mode = "off"
	// ModeShadow evaluates and logs verdicts without changing delivery.
	ModeShadow Mode = "shadow"
	// ModeEnforce drops gray-zone jobs with relevant=false and publishes the
	// ones with relevant=true.
	ModeEnforce Mode = "enforce"
	// DefaultMode is the recommended first production mode.
	DefaultMode = ModeShadow
)

// ErrDailyBudgetExhausted is returned when the global daily judge budget has
// been spent. Callers should fall back to their deterministic policy.
var ErrDailyBudgetExhausted = errors.New("relevance judge: daily budget exhausted")

// ErrInvalidResponse is returned when the LLM response does not satisfy the
// strict JSON contract.
var ErrInvalidResponse = errors.New("relevance judge: invalid response")

// ParseMode parses RELEVANCE_JUDGE_MODE. Empty values select shadow.
func ParseMode(value string) (Mode, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if normalized == "" {
		return DefaultMode, nil
	}
	switch Mode(normalized) {
	case ModeOff, ModeShadow, ModeEnforce:
		return Mode(normalized), nil
	default:
		return "", fmt.Errorf(
			"invalid relevance judge mode %q (want off, shadow or enforce)", normalized,
		)
	}
}

// Clock provides the current time so daily budgets can be tested.
type Clock interface {
	Now() time.Time
}

// SystemClock reports the real wall clock.
type SystemClock struct{}

// Now returns time.Now().UTC().
func (SystemClock) Now() time.Time { return time.Now().UTC() }

// Store is the persistence subset the judge needs. *store.Store satisfies it.
type Store interface {
	GetRelevanceCache(ctx context.Context, jobHash, keywordsHash string) (*store.RelevanceVerdict, error)
	PutRelevanceCache(ctx context.Context, verdict store.RelevanceVerdict) error
	GetDailyUsage(ctx context.Context, dayUTC, scope string) (int64, error)
	IncrementDailyUsage(ctx context.Context, dayUTC, scope string, delta int) (int64, error)
	RecordDailyLLMTokenUsage(
		ctx context.Context, dayUTC string, guildID int64, feature, provider, model string,
		usage store.LLMTokenUsage,
	) error
}

// Config configures a Judge. Zero values receive defaults.
type Config struct {
	// MaxBatch is the maximum number of gray jobs per LLM request.
	MaxBatch int
	// DailyBudget caps LLM requests per guild and UTC day.
	DailyBudget int
	// GlobalDailyBudget caps LLM requests across all guilds and the UTC day.
	GlobalDailyBudget int
	// Clock is injectable for deterministic tests.
	Clock Clock
	// Logger receives operational logs; nil uses slog.Default().
	Logger *slog.Logger
}

// GrayJob couples a job with the deterministic match that classified it as
// gray so the prompt can center on the matched context.
type GrayJob struct {
	Job   job.Job
	Match matching.MatchResult
}

// Verdict is the judge outcome for one gray-zone job.
type Verdict struct {
	JobID      string
	Source     string
	Relevant   bool
	Confidence float64
	Reason     string
	FromCache  bool
	Provider   string
}

// Judge evaluates gray-zone jobs in batches using the shared LLM client.
type Judge struct {
	store Store
	llm   llm.Client
	cfg   Config

	// callMu serializes the daily budget check, LLM call and usage increment so
	// concurrent guild flushes never overspend the global budget.
	callMu sync.Mutex
}

// New builds a Judge. A nil llm client is valid and leaves the judge in a
// cache-only mode where uncached jobs are left to deterministic fallback.
func New(st Store, client llm.Client, cfg Config) *Judge {
	return &Judge{
		store: st,
		llm:   client,
		cfg:   normalizeConfig(cfg),
	}
}

func normalizeConfig(cfg Config) Config {
	if cfg.MaxBatch <= 0 {
		cfg.MaxBatch = DefaultMaxBatch
	}
	if cfg.DailyBudget <= 0 {
		cfg.DailyBudget = DefaultDailyBudget
	}
	if cfg.GlobalDailyBudget <= 0 {
		cfg.GlobalDailyBudget = DefaultGlobalDailyBudget
	}
	if cfg.Clock == nil {
		cfg.Clock = SystemClock{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return cfg
}

func (j *Judge) now() time.Time {
	return j.cfg.Clock.Now().UTC()
}

// ComputeKeywordsHash normalizes, deduplicates and sorts keywords and returns
// their SHA-256 hex digest.
func ComputeKeywordsHash(keywords []string) string {
	seen := make(map[string]struct{}, len(keywords))
	canonical := make([]string, 0, len(keywords))
	for _, keyword := range keywords {
		norm := matching.Normalize(keyword)
		if norm == "" {
			continue
		}
		if _, duplicate := seen[norm]; duplicate {
			continue
		}
		seen[norm] = struct{}{}
		canonical = append(canonical, norm)
	}
	sort.Strings(canonical)
	sum := sha256.Sum256([]byte(strings.Join(canonical, "\n")))
	return hex.EncodeToString(sum[:])
}

func rulesKeywords(rules []matching.KeywordRule) []string {
	keywords := make([]string, 0, len(rules))
	for _, rule := range rules {
		if strings.TrimSpace(rule.Keyword) != "" {
			keywords = append(keywords, rule.Keyword)
		}
	}
	return keywords
}

// ComputeJobHash derives a stable content hash for a job. It intentionally
// ignores portal IDs, source and URL so reposts of the same offer share a
// cache entry across portals.
func ComputeJobHash(record job.Job) string {
	parts := []string{
		matching.Normalize(record.Title),
		matching.Normalize(record.Company),
		matching.Normalize(record.Location),
		matching.Normalize(record.Description),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return hex.EncodeToString(sum[:])
}

type uniqueCandidate struct {
	grayJob GrayJob
	jobHash string
}

// EvaluateGrayBatch resolves cached verdicts first, then sends uncached gray
// jobs to the LLM in chunks of at most MaxBatch. Cached verdicts are returned
// even when a later LLM call fails; unresolved jobs are simply absent so the
// caller can fall back to its deterministic policy.
func (j *Judge) EvaluateGrayBatch(
	ctx context.Context,
	guildID int64,
	guildSummary string,
	rules []matching.KeywordRule,
	jobs []GrayJob,
) ([]Verdict, error) {
	if len(jobs) == 0 {
		return []Verdict{}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("relevance judge: %w", err)
	}

	keywordsHash := ComputeKeywordsHash(rulesKeywords(rules))
	resolved := make(map[string]Verdict)
	uncached := make([]uniqueCandidate, 0, len(jobs))
	seenHash := make(map[string]struct{}, len(jobs))
	entries := make([]struct {
		grayJob GrayJob
		jobHash string
	}, 0, len(jobs))

	for _, grayJob := range jobs {
		hash := ComputeJobHash(grayJob.Job)
		entries = append(entries, struct {
			grayJob GrayJob
			jobHash string
		}{grayJob: grayJob, jobHash: hash})
		if _, seen := seenHash[hash]; seen {
			continue
		}
		seenHash[hash] = struct{}{}

		if cached := j.lookupCache(ctx, hash, keywordsHash); cached != nil {
			cachedVerdict := Verdict{
				Relevant:   cached.Relevant,
				Confidence: cached.Confidence,
				Reason:     cached.Reason,
				FromCache:  true,
				Provider:   cached.Provider,
			}
			resolved[hash] = cachedVerdict
			continue
		}
		uncached = append(uncached, uniqueCandidate{grayJob: grayJob, jobHash: hash})
	}

	var firstErr error
	if len(uncached) > 0 && j.llm != nil && j.llm.Enabled() {
		for start := 0; start < len(uncached); start += j.cfg.MaxBatch {
			if err := ctx.Err(); err != nil {
				firstErr = fmt.Errorf("relevance judge: %w", err)
				break
			}
			end := start + j.cfg.MaxBatch
			if end > len(uncached) {
				end = len(uncached)
			}
			verdicts, err := j.evaluateChunk(ctx, guildID, guildSummary, rules, keywordsHash, uncached[start:end])
			if err != nil {
				firstErr = err
				break
			}
			for hash, verdict := range verdicts {
				resolved[hash] = verdict
			}
		}
	}

	results := make([]Verdict, 0, len(entries))
	for _, entry := range entries {
		verdict, ok := resolved[entry.jobHash]
		if !ok {
			continue
		}
		verdict.JobID = entry.grayJob.Job.ID
		verdict.Source = entry.grayJob.Job.Source
		results = append(results, verdict)
	}
	return results, firstErr
}

func (j *Judge) lookupCache(ctx context.Context, jobHash, keywordsHash string) *store.RelevanceVerdict {
	if j.store == nil {
		return nil
	}
	cached, err := j.store.GetRelevanceCache(ctx, jobHash, keywordsHash)
	if err != nil {
		j.cfg.Logger.Warn(
			"relevance judge cache lookup failed",
			"error", err,
		)
		return nil
	}
	return cached
}

type promptKeyword struct {
	Keyword string `json:"keyword"`
	Weight  string `json:"weight"`
	Policy  string `json:"policy,omitempty"`
}

type promptJob struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Company string `json:"company"`
	Excerpt string `json:"excerpt"`
}

type judgePrompt struct {
	Summary  string          `json:"summary"`
	Keywords []promptKeyword `json:"keywords"`
	Jobs     []promptJob     `json:"jobs"`
}

type rawResult struct {
	ID         string   `json:"id"`
	Relevant   *bool    `json:"relevant"`
	Confidence *float64 `json:"confidence"`
	Reason     string   `json:"reason"`
}

type judgeResponse struct {
	Results []rawResult `json:"results"`
}

const systemPrompt = `Eres un evaluador de relevancia de ofertas de empleo para un servidor de Discord.
Recibes el perfil del servidor (resumen y palabras clave con su nota) y una lista de ofertas dudosas.
Devuelve SOLO un objeto JSON válido con esta forma:
{"results":[{"id":"<id>","relevant":true,"confidence":0.85,"reason":"motivo breve en español"}]}
Reglas:
- Evalúa cada oferta por su título, empresa y extracto.
- Responde exactamente por cada id recibido: no inventes ids, no los omitas y no los repitas.
- "relevant": true si la oferta corresponde al perfil buscado; false si es ambigua, genérica o de otro rubro.
- "confidence": número entre 0 y 1.
- Responde en español y no incluyas texto fuera del JSON.`

func (j *Judge) evaluateChunk(
	ctx context.Context,
	guildID int64,
	guildSummary string,
	rules []matching.KeywordRule,
	keywordsHash string,
	chunk []uniqueCandidate,
) (map[string]Verdict, error) {
	prompt := judgePrompt{
		Summary:  sanitizeText(guildSummary),
		Keywords: make([]promptKeyword, 0, len(rules)),
		Jobs:     make([]promptJob, 0, len(chunk)),
	}
	for _, rule := range rules {
		if strings.TrimSpace(rule.Keyword) == "" {
			continue
		}
		prompt.Keywords = append(prompt.Keywords, promptKeyword{
			Keyword: strings.TrimSpace(rule.Keyword),
			Weight:  weightNote(rule.Weight),
			Policy:  policyNote(rule.Policy),
		})
	}
	idToHash := make(map[string]string, len(chunk))
	expectedIDs := make(map[string]struct{}, len(chunk))
	for index, candidate := range chunk {
		id := strconv.Itoa(index + 1)
		idToHash[id] = candidate.jobHash
		expectedIDs[id] = struct{}{}
		prompt.Jobs = append(prompt.Jobs, promptJob{
			ID:      id,
			Title:   sanitizeText(candidate.grayJob.Job.Title),
			Company: sanitizeText(candidate.grayJob.Job.Company),
			Excerpt: BuildExcerpt(candidate.grayJob.Job, candidate.grayJob.Match),
		})
	}
	payload, err := json.Marshal(prompt)
	if err != nil {
		return nil, fmt.Errorf("relevance judge: encode prompt: %w", err)
	}

	j.callMu.Lock()
	defer j.callMu.Unlock()

	now := j.now()
	day := now.Format(usageDayLayout)
	if j.store != nil {
		globalUsage, err := j.store.GetDailyUsage(ctx, day, store.UsageScopeRelevanceJudge)
		if err != nil {
			return nil, fmt.Errorf("relevance judge: read global daily usage: %w", err)
		}
		if globalUsage >= int64(j.cfg.GlobalDailyBudget) {
			return nil, ErrDailyBudgetExhausted
		}
		guildUsage, err := j.store.GetDailyUsage(
			ctx, day, store.GuildRelevanceJudgeUsageScope(guildID),
		)
		if err != nil {
			return nil, fmt.Errorf("relevance judge: read guild daily usage: %w", err)
		}
		if guildUsage >= int64(j.cfg.DailyBudget) {
			return nil, ErrDailyBudgetExhausted
		}
	}
	if j.llm == nil || !j.llm.Enabled() {
		return nil, nil
	}
	response, callErr := j.llm.Complete(ctx, llm.Request{
		SystemPrompt: systemPrompt,
		UserPrompt:   string(payload),
		JSONMode:     true,
		MaxTokens:    200 + 120*len(chunk),
		Temperature:  0,
	})
	if callErr != nil {
		if errors.Is(callErr, llm.ErrDailyQuotaExhausted) {
			return nil, fmt.Errorf("%w: %v", ErrDailyBudgetExhausted, callErr)
		}
		return nil, fmt.Errorf("relevance judge: llm call: %w", callErr)
	}
	if j.store != nil {
		if err := j.store.RecordDailyLLMTokenUsage(
			ctx, day, guildID, store.LLMUsageFeatureRelevanceJudge,
			response.Provider, response.Model,
			store.LLMTokenUsage{
				PromptTokens:     response.Usage.PromptTokens,
				CompletionTokens: response.Usage.CompletionTokens,
				TotalTokens:      response.Usage.TotalTokens,
				Reported:         response.Usage.Reported,
			},
		); err != nil {
			j.cfg.Logger.Warn(
				"relevance judge token usage could not be recorded",
				"guild_id", guildID,
				"provider", response.Provider,
				"model", response.Model,
				"error", err,
			)
		}
		if _, err := j.store.IncrementDailyUsage(
			ctx, day, store.UsageScopeRelevanceJudge, 1,
		); err != nil {
			return nil, fmt.Errorf("relevance judge: record global daily usage: %w", err)
		}
		if _, err := j.store.IncrementDailyUsage(
			ctx, day, store.GuildRelevanceJudgeUsageScope(guildID), 1,
		); err != nil {
			return nil, fmt.Errorf("relevance judge: record guild daily usage: %w", err)
		}
	}

	parsed, err := parseResponse(response.Text, expectedIDs)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidResponse, err)
	}

	verdicts := make(map[string]Verdict, len(chunk))
	for id, raw := range parsed {
		hash := idToHash[id]
		verdict := Verdict{
			Relevant:   raw.Relevant,
			Confidence: raw.Confidence,
			Reason:     raw.Reason,
			FromCache:  false,
			Provider:   response.Provider,
		}
		verdicts[hash] = verdict
		if j.store != nil {
			cacheEntry := store.RelevanceVerdict{
				JobHash:      hash,
				KeywordsHash: keywordsHash,
				Relevant:     verdict.Relevant,
				Confidence:   verdict.Confidence,
				Reason:       verdict.Reason,
				Provider:     verdict.Provider,
				CreatedAt:    now,
			}
			if err := j.store.PutRelevanceCache(ctx, cacheEntry); err != nil {
				j.cfg.Logger.Warn(
					"relevance judge cache write failed",
					"error", err,
				)
			}
		}
	}
	return verdicts, nil
}

type parsedResult struct {
	Relevant   bool
	Confidence float64
	Reason     string
}

func parseResponse(
	text string, expectedIDs map[string]struct{},
) (map[string]parsedResult, error) {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "```") {
		if newline := strings.IndexByte(trimmed, '\n'); newline >= 0 {
			trimmed = trimmed[newline+1:]
		}
		trimmed = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(trimmed), "```"))
	}
	if trimmed == "" {
		return nil, errors.New("empty response")
	}
	var response judgeResponse
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&response); err != nil {
		return nil, fmt.Errorf("decode JSON: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing content after JSON")
	}
	if len(response.Results) == 0 {
		return nil, errors.New("results is empty")
	}

	results := make(map[string]parsedResult, len(response.Results))
	for _, raw := range response.Results {
		id := strings.TrimSpace(raw.ID)
		if _, ok := expectedIDs[id]; !ok {
			return nil, fmt.Errorf("unexpected result id %q", raw.ID)
		}
		if _, duplicate := results[id]; duplicate {
			return nil, fmt.Errorf("duplicate result id %q", id)
		}
		if raw.Relevant == nil {
			return nil, fmt.Errorf("result %q is missing relevant", id)
		}
		if raw.Confidence == nil ||
			math.IsNaN(*raw.Confidence) ||
			math.IsInf(*raw.Confidence, 0) ||
			*raw.Confidence < 0 ||
			*raw.Confidence > 1 {
			return nil, fmt.Errorf("result %q has invalid confidence", id)
		}
		results[id] = parsedResult{
			Relevant:   *raw.Relevant,
			Confidence: *raw.Confidence,
			Reason:     truncateRunes(sanitizeText(raw.Reason), maxReasonRunes),
		}
	}
	if len(results) != len(expectedIDs) {
		return nil, fmt.Errorf(
			"expected %d results, got %d", len(expectedIDs), len(results),
		)
	}
	return results, nil
}

// BuildExcerpt returns a compact single-line excerpt of the job description
// centered on the matched keyword/snippet. Descriptions are never sent whole.
func BuildExcerpt(record job.Job, match matching.MatchResult) string {
	description := matching.Normalize(record.Description)
	if description == "" {
		description = matching.Normalize(match.Snippet)
	}
	if description == "" {
		description = matching.Normalize(record.Title)
	}
	if description == "" {
		return ""
	}
	runes := []rune(description)
	if len(runes) <= maxExcerptRunes {
		return description
	}

	anchorRune := 0
	keyword := matching.Normalize(match.Keyword)
	anchorByte := -1
	if keyword != "" {
		if index := strings.Index(description, keyword); index >= 0 {
			anchorByte = index
		}
	}
	if anchorByte < 0 && match.Snippet != "" {
		snippet := matching.Normalize(match.Snippet)
		if snippet != "" {
			if index := strings.Index(description, snippet); index >= 0 {
				anchorByte = index + len(snippet)/2
			} else {
				prefix := firstRunes(snippet, 40)
				if prefix != "" {
					if index := strings.Index(description, prefix); index >= 0 {
						anchorByte = index
					}
				}
			}
		}
	}
	if anchorByte > 0 {
		anchorRune = utf8.RuneCountInString(description[:anchorByte])
	}
	start := anchorRune - maxExcerptRunes/2
	if start < 0 {
		start = 0
	}
	end := start + maxExcerptRunes
	if end > len(runes) {
		end = len(runes)
		start = end - maxExcerptRunes
		if start < 0 {
			start = 0
		}
	}
	return strings.TrimSpace(string(runes[start:end]))
}

func weightNote(weight matching.KeywordWeight) string {
	switch weight {
	case matching.WeightHigh:
		return "alta"
	case matching.WeightMedium:
		return "media"
	case matching.WeightLow:
		return "baja"
	default:
		return "media"
	}
}

func policyNote(policy matching.KeywordPolicy) string {
	switch policy {
	case matching.PolicyContextRequired:
		return "requiere contexto"
	case matching.PolicyTitleOnly:
		return "solo título"
	case matching.PolicyNormal:
		return "normal"
	default:
		return "normal"
	}
}

func sanitizeText(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return strings.TrimSpace(string(runes[:limit-1])) + "…"
}

func firstRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit])
}
