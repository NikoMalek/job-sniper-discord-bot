package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNotFound is returned by relevance lookups when the key has no stored row.
var ErrNotFound = errors.New("not found")

const (
	// RelevanceCacheRetentionHours is the default purge window for the gray
	// zone relevance cache (7 days), matching the plan's retention example.
	RelevanceCacheRetentionHours = 7 * 24.0

	// usageDayFormat is the llm_daily_usage day key format (UTC calendar day).
	usageDayFormat = "2006-01-02"
)

// Allowed keyword term weights, policies, sources and profile statuses. The
// schema enforces them with CHECK constraints; the store validates them too so
// callers get a clear error instead of an opaque SQLite failure.
const (
	TermWeightLow    = "low"
	TermWeightMedium = "medium"
	TermWeightHigh   = "high"

	TermPolicyNormal          = "normal"
	TermPolicyContextRequired = "context_required"
	TermPolicyTitleOnly       = "title_only"

	TermSourceHeuristic = "heuristic"
	TermSourceLLM       = "llm"

	ProfileStatusHeuristic = "heuristic"
	ProfileStatusPending   = "pending"
	ProfileStatusLLMReady  = "llm_ready"
	ProfileStatusFailed    = "failed"
)

// Usage scopes stored in llm_daily_usage for daily LLM budgets.
const (
	UsageScopeKeywordProfiler = "keyword_profiler"
	UsageScopeRelevanceJudge  = "relevance_judge"

	LLMUsageFeatureKeywordProfiler = "keyword_profiler"
	LLMUsageFeatureRelevanceJudge  = "relevance_judge"
)

// LLMTokenUsage is the token metadata for one successful provider response.
// Reported is false when the provider omits usage details.
type LLMTokenUsage struct {
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	Reported         bool
}

// DailyLLMTokenUsage is an aggregate row for a UTC day, guild, feature,
// provider and model. GuildID 0 represents the all-guilds aggregate.
type DailyLLMTokenUsage struct {
	DayUTC           string
	GuildID          int64
	Feature          string
	Provider         string
	Model            string
	Requests         int64
	ReportedRequests int64
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
}

// GuildProfilerUsageScope builds the per-guild profiler usage scope stored in
// llm_daily_usage (for example "guild:123:profiler").
func GuildProfilerUsageScope(guildID int64) string {
	return fmt.Sprintf("guild:%d:profiler", guildID)
}

// GuildRelevanceJudgeUsageScope builds the per-guild judge usage scope stored
// in llm_daily_usage (for example "guild:123:relevance_judge").
func GuildRelevanceJudgeUsageScope(guildID int64) string {
	return fmt.Sprintf("guild:%d:relevance_judge", guildID)
}

// TermScore is one normalized keyword's relevance evaluation, shared by the
// global cache (keyword_term_scores) and per-guild overrides
// (guild_keyword_profile_terms).
type TermScore struct {
	Term           string
	Weight         string
	Policy         string
	Reason         string
	Source         string
	ProfileVersion int64
	UpdatedAt      time.Time
}

// KeywordProfile is the per-guild keyword profile and its persistent queue
// state. A zero RecomputeAfter means no scheduled time (due immediately).
type KeywordProfile struct {
	GuildID        int64
	KeywordsHash   string
	ProfileVersion int64
	Summary        string
	Status         string
	Attempts       int
	LastError      string
	RecomputeAfter time.Time
	UpdatedAt      time.Time
}

// RelevanceVerdict is one cached gray-zone relevance judgment.
type RelevanceVerdict struct {
	JobHash      string
	KeywordsHash string
	Relevant     bool
	Confidence   float64
	Reason       string
	Provider     string
	CreatedAt    time.Time
}

// rowScanner abstracts *sql.Row and *sql.Rows for shared scan helpers.
type rowScanner interface {
	Scan(dest ...any) error
}

func formatRelevanceTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339)
}

func parseRelevanceTime(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse relevance timestamp %q: %w", value, err)
	}
	return parsed.UTC(), nil
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func validateTermScore(score TermScore) error {
	if strings.TrimSpace(score.Term) == "" {
		return errors.New("term score: term is empty")
	}
	switch score.Weight {
	case TermWeightLow, TermWeightMedium, TermWeightHigh:
	default:
		return fmt.Errorf("term score: invalid weight %q", score.Weight)
	}
	switch score.Policy {
	case TermPolicyNormal, TermPolicyContextRequired, TermPolicyTitleOnly:
	default:
		return fmt.Errorf("term score: invalid policy %q", score.Policy)
	}
	switch score.Source {
	case TermSourceHeuristic, TermSourceLLM:
	default:
		return fmt.Errorf("term score: invalid source %q", score.Source)
	}
	return nil
}

func validateProfileStatus(status string) error {
	switch status {
	case ProfileStatusHeuristic, ProfileStatusPending, ProfileStatusLLMReady, ProfileStatusFailed:
		return nil
	default:
		return fmt.Errorf("keyword profile: invalid status %q", status)
	}
}

func validateUsageDay(dayUTC string) error {
	if _, err := time.Parse(usageDayFormat, dayUTC); err != nil {
		return fmt.Errorf("invalid usage day %q (want YYYY-MM-DD): %w", dayUTC, err)
	}
	return nil
}

const termScoreSelect = `
	SELECT term, weight, policy, reason, source, profile_version, updated_at
	FROM keyword_term_scores`

const profileSelect = `
	SELECT guild_id, keywords_hash, profile_version, summary, status, attempts,
	       last_error, recompute_after, updated_at
	FROM guild_keyword_profiles`

func scanTermScore(scan rowScanner) (TermScore, error) {
	var (
		score     TermScore
		updatedAt string
	)
	if err := scan.Scan(&score.Term, &score.Weight, &score.Policy, &score.Reason,
		&score.Source, &score.ProfileVersion, &updatedAt); err != nil {
		return TermScore{}, err
	}
	when, err := parseRelevanceTime(updatedAt)
	if err != nil {
		return TermScore{}, err
	}
	score.UpdatedAt = when
	return score, nil
}

func scanKeywordProfile(scan rowScanner) (*KeywordProfile, error) {
	var (
		profile   KeywordProfile
		recompute sql.NullString
		updatedAt string
	)
	if err := scan.Scan(&profile.GuildID, &profile.KeywordsHash, &profile.ProfileVersion,
		&profile.Summary, &profile.Status, &profile.Attempts, &profile.LastError,
		&recompute, &updatedAt); err != nil {
		return nil, err
	}
	if recompute.Valid && recompute.String != "" {
		when, err := parseRelevanceTime(recompute.String)
		if err != nil {
			return nil, err
		}
		profile.RecomputeAfter = when
	}
	when, err := parseRelevanceTime(updatedAt)
	if err != nil {
		return nil, err
	}
	profile.UpdatedAt = when
	return &profile, nil
}

// PutTermScore upserts the global per-term cache entry (keyword_term_scores).
// The term is stored normalized to lowercase; an empty UpdatedAt defaults to
// the current time.
func (s *Store) PutTermScore(ctx context.Context, score TermScore) error {
	if err := validateTermScore(score); err != nil {
		return err
	}
	updatedAt := score.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = s.utcNow()
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO keyword_term_scores
			(term, weight, policy, reason, source, profile_version, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (term) DO UPDATE SET
			weight = excluded.weight,
			policy = excluded.policy,
			reason = excluded.reason,
			source = excluded.source,
			profile_version = excluded.profile_version,
			updated_at = excluded.updated_at`,
		lowerTerm(score.Term), score.Weight, score.Policy, score.Reason,
		score.Source, score.ProfileVersion, formatRelevanceTime(updatedAt),
	); err != nil {
		return fmt.Errorf("put term score: %w", err)
	}
	return nil
}

// GetTermScore returns the global cache entry for one term. It wraps
// ErrNotFound when the term has no entry yet.
func (s *Store) GetTermScore(ctx context.Context, term string) (TermScore, error) {
	normalized := lowerTerm(term)
	if normalized == "" {
		return TermScore{}, fmt.Errorf("get term score for empty term: %w", ErrNotFound)
	}
	score, err := scanTermScore(s.db.QueryRowContext(
		ctx, termScoreSelect+" WHERE term = ?", normalized))
	if errors.Is(err, sql.ErrNoRows) {
		return TermScore{}, fmt.Errorf("term score %q: %w", normalized, ErrNotFound)
	}
	if err != nil {
		return TermScore{}, fmt.Errorf("get term score: %w", err)
	}
	return score, nil
}

// GetTermScores batch-loads the global cache for several terms. Terms without
// an entry are simply absent from the returned map.
func (s *Store) GetTermScores(ctx context.Context, terms []string) (map[string]TermScore, error) {
	normalized := uniqueTerms(terms)
	result := make(map[string]TermScore, len(normalized))
	if len(normalized) == 0 {
		return result, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(normalized)), ",")
	args := make([]any, len(normalized))
	for index, term := range normalized {
		args[index] = term
	}
	rows, err := s.db.QueryContext(ctx,
		termScoreSelect+" WHERE term IN ("+placeholders+")", args...)
	if err != nil {
		return nil, fmt.Errorf("get term scores: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		score, err := scanTermScore(rows)
		if err != nil {
			return nil, fmt.Errorf("scan term score: %w", err)
		}
		result[score.Term] = score
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate term scores: %w", err)
	}
	return result, nil
}

// GetGuildKeywordProfile returns the stored profile for a guild, or nil when
// the guild has no profile yet.
func (s *Store) GetGuildKeywordProfile(
	ctx context.Context, guildID int64,
) (*KeywordProfile, error) {
	profile, err := scanKeywordProfile(s.db.QueryRowContext(
		ctx, profileSelect+" WHERE guild_id = ?", guildID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read keyword profile: %w", err)
	}
	return profile, nil
}

// MarkGuildProfileDirty queues a guild for (re)profiling: it stores the
// keywords hash, sets status to 'pending' and schedules recompute_after for
// the debounce window. Existing attempts, last_error and profile_version are
// preserved.
func (s *Store) MarkGuildProfileDirty(
	ctx context.Context, guildID int64, keywordsHash string, recomputeAfter time.Time,
) error {
	if strings.TrimSpace(keywordsHash) == "" {
		return errors.New("mark guild profile dirty: keywords hash is empty")
	}
	if err := s.ensureGuild(ctx, guildID); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO guild_keyword_profiles
			(guild_id, keywords_hash, profile_version, summary, status,
			 attempts, last_error, recompute_after, updated_at)
		VALUES (?, ?, 0, '', ?, 0, '', ?, ?)
		ON CONFLICT (guild_id) DO UPDATE SET
			keywords_hash = excluded.keywords_hash,
			status = excluded.status,
			recompute_after = excluded.recompute_after,
			updated_at = excluded.updated_at`,
		guildID, keywordsHash, ProfileStatusPending,
		formatRelevanceTime(recomputeAfter), formatRelevanceTime(s.utcNow()),
	); err != nil {
		return fmt.Errorf("mark guild profile dirty: %w", err)
	}
	return nil
}

// SaveGuildKeywordProfile upserts the full profile row (used when the
// profiler finishes successfully or falls back to heuristics). An empty
// RecomputeAfter clears the scheduled time and an empty UpdatedAt defaults to
// the current time.
func (s *Store) SaveGuildKeywordProfile(ctx context.Context, profile KeywordProfile) error {
	if err := validateProfileStatus(profile.Status); err != nil {
		return err
	}
	if err := s.ensureGuild(ctx, profile.GuildID); err != nil {
		return err
	}
	updatedAt := profile.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = s.utcNow()
	}
	var recompute any
	if !profile.RecomputeAfter.IsZero() {
		recompute = formatRelevanceTime(profile.RecomputeAfter)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO guild_keyword_profiles
			(guild_id, keywords_hash, profile_version, summary, status,
			 attempts, last_error, recompute_after, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (guild_id) DO UPDATE SET
			keywords_hash = excluded.keywords_hash,
			profile_version = excluded.profile_version,
			summary = excluded.summary,
			status = excluded.status,
			attempts = excluded.attempts,
			last_error = excluded.last_error,
			recompute_after = excluded.recompute_after,
			updated_at = excluded.updated_at`,
		profile.GuildID, profile.KeywordsHash, profile.ProfileVersion, profile.Summary,
		profile.Status, profile.Attempts, profile.LastError, recompute,
		formatRelevanceTime(updatedAt),
	); err != nil {
		return fmt.Errorf("save guild keyword profile: %w", err)
	}
	return nil
}

// MarkGuildProfileFailed records a profiling failure: status becomes 'failed',
// the attempt counter grows and the next retry is scheduled with
// recompute_after. It wraps ErrNotFound when the guild has no profile row.
func (s *Store) MarkGuildProfileFailed(
	ctx context.Context, guildID int64, lastError string, recomputeAfter time.Time,
) error {
	result, err := s.db.ExecContext(ctx, `
		UPDATE guild_keyword_profiles
		SET status = ?, last_error = ?, attempts = attempts + 1,
		    recompute_after = ?, updated_at = ?
		WHERE guild_id = ?`,
		ProfileStatusFailed, lastError, formatRelevanceTime(recomputeAfter),
		formatRelevanceTime(s.utcNow()), guildID,
	)
	if err != nil {
		return fmt.Errorf("mark guild profile failed: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read marked guild profile count: %w", err)
	}
	if count == 0 {
		return fmt.Errorf("mark guild profile failed for guild %d: %w", guildID, ErrNotFound)
	}
	return nil
}

// ListDueKeywordProfiles returns pending (or failed) profiles whose
// recompute_after has passed, most urgent first: rows without a scheduled
// time, then by scheduled time, then by guild. The limit bounds how many
// guilds are reprocessed per cycle.
func (s *Store) ListDueKeywordProfiles(
	ctx context.Context, now time.Time, limit int,
) ([]KeywordProfile, error) {
	if limit < 1 {
		return nil, fmt.Errorf("list due keyword profiles: limit must be positive")
	}
	rows, err := s.db.QueryContext(ctx, profileSelect+`
		WHERE status IN (?, ?)
		  AND (recompute_after IS NULL OR recompute_after <= ?)
		ORDER BY recompute_after IS NULL DESC, recompute_after, guild_id
		LIMIT ?`,
		ProfileStatusPending, ProfileStatusFailed, formatRelevanceTime(now), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list due keyword profiles: %w", err)
	}
	defer rows.Close()

	profiles := make([]KeywordProfile, 0, limit)
	for rows.Next() {
		profile, err := scanKeywordProfile(rows)
		if err != nil {
			return nil, fmt.Errorf("scan due keyword profile: %w", err)
		}
		profiles = append(profiles, *profile)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate due keyword profiles: %w", err)
	}
	return profiles, nil
}

// RequeueProfilesForNewDay reschedules every pending or failed profile that
// is overdue for the given UTC day start (for example the next midnight, after
// the daily LLM budget reset). Rows without a scheduled time are treated as
// overdue. Rows already scheduled at or after newDayStart keep their time. It
// returns how many rows were rescheduled.
func (s *Store) RequeueProfilesForNewDay(
	ctx context.Context, newDayStart time.Time,
) (int64, error) {
	if newDayStart.IsZero() {
		return 0, errors.New("requeue profiles for new day: day start is required")
	}
	dayStart := formatRelevanceTime(newDayStart)
	result, err := s.db.ExecContext(ctx, `
		UPDATE guild_keyword_profiles
		SET recompute_after = ?, updated_at = ?
		WHERE status IN (?, ?)
		  AND (recompute_after IS NULL OR recompute_after < ?)`,
		dayStart, dayStart,
		ProfileStatusPending, ProfileStatusFailed, dayStart,
	)
	if err != nil {
		return 0, fmt.Errorf("requeue profiles for new day: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("read requeued profile count: %w", err)
	}
	return count, nil
}

const guildTermScoreSelect = `
	SELECT term, weight, policy, reason, source, updated_at
	FROM guild_keyword_profile_terms`

// scanGuildTermScore scans per-guild override rows, which carry no
// profile_version column.
func scanGuildTermScore(scan rowScanner) (TermScore, error) {
	var (
		score     TermScore
		updatedAt string
	)
	if err := scan.Scan(&score.Term, &score.Weight, &score.Policy, &score.Reason,
		&score.Source, &updatedAt); err != nil {
		return TermScore{}, err
	}
	when, err := parseRelevanceTime(updatedAt)
	if err != nil {
		return TermScore{}, err
	}
	score.UpdatedAt = when
	return score, nil
}

// GetGuildProfileTerms returns the per-guild term overrides ordered by term.
func (s *Store) GetGuildProfileTerms(
	ctx context.Context, guildID int64,
) ([]TermScore, error) {
	rows, err := s.db.QueryContext(ctx,
		guildTermScoreSelect+" WHERE guild_id = ? ORDER BY term", guildID)
	if err != nil {
		return nil, fmt.Errorf("get guild profile terms: %w", err)
	}
	defer rows.Close()

	scores := make([]TermScore, 0)
	for rows.Next() {
		score, err := scanGuildTermScore(rows)
		if err != nil {
			return nil, fmt.Errorf("scan guild profile term: %w", err)
		}
		scores = append(scores, score)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate guild profile terms: %w", err)
	}
	return scores, nil
}

// PutGuildProfileTerm upserts one per-guild term override. The term is stored
// normalized to lowercase; an empty UpdatedAt defaults to the current time.
func (s *Store) PutGuildProfileTerm(
	ctx context.Context, guildID int64, score TermScore,
) error {
	if err := validateTermScore(score); err != nil {
		return err
	}
	if err := s.ensureGuild(ctx, guildID); err != nil {
		return err
	}
	updatedAt := score.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = s.utcNow()
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO guild_keyword_profile_terms
			(guild_id, term, weight, policy, reason, source, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (guild_id, term) DO UPDATE SET
			weight = excluded.weight,
			policy = excluded.policy,
			reason = excluded.reason,
			source = excluded.source,
			updated_at = excluded.updated_at`,
		guildID, lowerTerm(score.Term), score.Weight, score.Policy, score.Reason,
		score.Source, formatRelevanceTime(updatedAt),
	); err != nil {
		return fmt.Errorf("put guild profile term: %w", err)
	}
	return nil
}

// ReplaceGuildProfileTerms atomically replaces all per-guild term overrides
// with the given set (invalid entries fail before any row is touched).
func (s *Store) ReplaceGuildProfileTerms(
	ctx context.Context, guildID int64, scores []TermScore,
) error {
	for _, score := range scores {
		if err := validateTermScore(score); err != nil {
			return err
		}
	}
	if err := s.ensureGuild(ctx, guildID); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("replace guild profile terms: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM guild_keyword_profile_terms WHERE guild_id = ?", guildID,
	); err != nil {
		return fmt.Errorf("replace guild profile terms: %w", err)
	}
	updatedAt := formatRelevanceTime(s.utcNow())
	for _, score := range scores {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO guild_keyword_profile_terms
				(guild_id, term, weight, policy, reason, source, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			guildID, lowerTerm(score.Term), score.Weight, score.Policy, score.Reason,
			score.Source, updatedAt,
		); err != nil {
			return fmt.Errorf("replace guild profile terms: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit replace guild profile terms: %w", err)
	}
	return nil
}

// DeleteGuildProfileTerm removes one per-guild term override and reports
// whether a row was deleted.
func (s *Store) DeleteGuildProfileTerm(
	ctx context.Context, guildID int64, term string,
) (bool, error) {
	return s.changed(ctx,
		"DELETE FROM guild_keyword_profile_terms WHERE guild_id = ? AND term = ?",
		guildID, lowerTerm(term),
	)
}

// IncrementDailyUsage adds delta to the daily counter for one scope and day
// (day_utc in YYYY-MM-DD format) and returns the new count. The increment and
// the read happen in a single writer transaction.
func (s *Store) IncrementDailyUsage(
	ctx context.Context, dayUTC, scope string, delta int,
) (int64, error) {
	if err := validateUsageDay(dayUTC); err != nil {
		return 0, fmt.Errorf("increment daily usage: %w", err)
	}
	if strings.TrimSpace(scope) == "" {
		return 0, errors.New("increment daily usage: scope is empty")
	}
	if delta == 0 {
		return 0, errors.New("increment daily usage: delta is zero")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("increment daily usage: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO llm_daily_usage (day_utc, scope, count)
		VALUES (?, ?, ?)
		ON CONFLICT (day_utc, scope) DO UPDATE SET count = count + excluded.count`,
		dayUTC, scope, delta,
	); err != nil {
		return 0, fmt.Errorf("increment daily usage: %w", err)
	}
	var count int64
	if err := tx.QueryRowContext(ctx,
		"SELECT count FROM llm_daily_usage WHERE day_utc = ? AND scope = ?",
		dayUTC, scope,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("read daily usage: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit daily usage: %w", err)
	}
	return count, nil
}

// GetDailyUsage returns the current daily counter for one scope, or 0 when
// the day/scope combination has no entry yet.
func (s *Store) GetDailyUsage(ctx context.Context, dayUTC, scope string) (int64, error) {
	if err := validateUsageDay(dayUTC); err != nil {
		return 0, fmt.Errorf("get daily usage: %w", err)
	}
	if strings.TrimSpace(scope) == "" {
		return 0, errors.New("get daily usage: scope is empty")
	}
	var count int64
	err := s.db.QueryRowContext(ctx,
		"SELECT count FROM llm_daily_usage WHERE day_utc = ? AND scope = ?",
		dayUTC, scope,
	).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("get daily usage: %w", err)
	}
	return count, nil
}

// RecordDailyLLMTokenUsage atomically updates global and per-guild token
// aggregates for one successful completion.
func (s *Store) RecordDailyLLMTokenUsage(
	ctx context.Context,
	dayUTC string,
	guildID int64,
	feature, provider, model string,
	usage LLMTokenUsage,
) error {
	if err := validateUsageDay(dayUTC); err != nil {
		return fmt.Errorf("record daily LLM token usage: %w", err)
	}
	if guildID <= 0 {
		return errors.New("record daily LLM token usage: guild ID must be positive")
	}
	if feature != LLMUsageFeatureKeywordProfiler && feature != LLMUsageFeatureRelevanceJudge {
		return fmt.Errorf("record daily LLM token usage: invalid feature %q", feature)
	}
	if usage.PromptTokens < 0 || usage.CompletionTokens < 0 || usage.TotalTokens < 0 {
		return errors.New("record daily LLM token usage: token counts cannot be negative")
	}
	if !usage.Reported &&
		(usage.PromptTokens != 0 || usage.CompletionTokens != 0 || usage.TotalTokens != 0) {
		return errors.New("record daily LLM token usage: unreported usage cannot include token counts")
	}
	provider = strings.TrimSpace(provider)
	model = strings.TrimSpace(model)
	if provider == "" {
		provider = "unknown"
	}
	if model == "" {
		model = "unknown"
	}

	reported := 0
	if usage.Reported {
		reported = 1
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record daily LLM token usage: %w", err)
	}
	defer tx.Rollback()

	for _, aggregateGuildID := range []int64{0, guildID} {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO llm_daily_token_usage (
				day_utc, guild_id, feature, provider, model, requests,
				reported_requests, prompt_tokens, completion_tokens, total_tokens
			) VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?)
			ON CONFLICT (day_utc, guild_id, feature, provider, model) DO UPDATE SET
				requests = requests + 1,
				reported_requests = reported_requests + excluded.reported_requests,
				prompt_tokens = prompt_tokens + excluded.prompt_tokens,
				completion_tokens = completion_tokens + excluded.completion_tokens,
				total_tokens = total_tokens + excluded.total_tokens`,
			dayUTC, aggregateGuildID, feature, provider, model, reported,
			usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens,
		); err != nil {
			return fmt.Errorf("record daily LLM token usage: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit daily LLM token usage: %w", err)
	}
	return nil
}

// ListDailyLLMTokenUsage returns the token aggregates for one UTC day.
// Set guildID to 0 to read the all-guilds totals.
func (s *Store) ListDailyLLMTokenUsage(
	ctx context.Context,
	dayUTC string,
	guildID int64,
) ([]DailyLLMTokenUsage, error) {
	if err := validateUsageDay(dayUTC); err != nil {
		return nil, fmt.Errorf("list daily LLM token usage: %w", err)
	}
	if guildID < 0 {
		return nil, errors.New("list daily LLM token usage: guild ID cannot be negative")
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT day_utc, guild_id, feature, provider, model, requests,
		       reported_requests, prompt_tokens, completion_tokens, total_tokens
		FROM llm_daily_token_usage
		WHERE day_utc = ? AND guild_id = ?
		ORDER BY feature, provider, model`, dayUTC, guildID)
	if err != nil {
		return nil, fmt.Errorf("list daily LLM token usage: %w", err)
	}
	defer rows.Close()

	var usage []DailyLLMTokenUsage
	for rows.Next() {
		var entry DailyLLMTokenUsage
		if err := rows.Scan(
			&entry.DayUTC, &entry.GuildID, &entry.Feature, &entry.Provider, &entry.Model,
			&entry.Requests, &entry.ReportedRequests, &entry.PromptTokens,
			&entry.CompletionTokens, &entry.TotalTokens,
		); err != nil {
			return nil, fmt.Errorf("scan daily LLM token usage: %w", err)
		}
		usage = append(usage, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read daily LLM token usage: %w", err)
	}
	return usage, nil
}

// GetRelevanceCache returns the cached gray-zone verdict for one
// (job_hash, keywords_hash) pair, or nil when the pair is not cached yet.
func (s *Store) GetRelevanceCache(
	ctx context.Context, jobHash, keywordsHash string,
) (*RelevanceVerdict, error) {
	if jobHash == "" || keywordsHash == "" {
		return nil, nil
	}
	var (
		verdict   RelevanceVerdict
		relevant  int
		createdAt string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT job_hash, keywords_hash, relevant, confidence, reason, provider, created_at
		FROM relevance_judge_cache
		WHERE job_hash = ? AND keywords_hash = ?`,
		jobHash, keywordsHash,
	).Scan(&verdict.JobHash, &verdict.KeywordsHash, &relevant,
		&verdict.Confidence, &verdict.Reason, &verdict.Provider, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read relevance cache: %w", err)
	}
	verdict.Relevant = relevant != 0
	when, err := parseRelevanceTime(createdAt)
	if err != nil {
		return nil, fmt.Errorf("read relevance cache: %w", err)
	}
	verdict.CreatedAt = when
	return &verdict, nil
}

// PutRelevanceCache stores (or refreshes) one gray-zone verdict. Confidence
// must be within [0, 1]; an empty CreatedAt defaults to the current time.
func (s *Store) PutRelevanceCache(ctx context.Context, verdict RelevanceVerdict) error {
	if strings.TrimSpace(verdict.JobHash) == "" || strings.TrimSpace(verdict.KeywordsHash) == "" {
		return errors.New("put relevance cache: job or keywords hash is empty")
	}
	if verdict.Confidence < 0 || verdict.Confidence > 1 {
		return fmt.Errorf("put relevance cache: confidence %v out of range [0, 1]",
			verdict.Confidence)
	}
	createdAt := verdict.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.utcNow()
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO relevance_judge_cache
			(job_hash, keywords_hash, relevant, confidence, reason, provider, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (job_hash, keywords_hash) DO UPDATE SET
			relevant = excluded.relevant,
			confidence = excluded.confidence,
			reason = excluded.reason,
			provider = excluded.provider,
			created_at = excluded.created_at`,
		verdict.JobHash, verdict.KeywordsHash, boolToInt(verdict.Relevant),
		verdict.Confidence, verdict.Reason, verdict.Provider,
		formatRelevanceTime(createdAt),
	); err != nil {
		return fmt.Errorf("put relevance cache: %w", err)
	}
	return nil
}

// CleanupRelevanceCache deletes gray-zone verdicts older than hours using the
// current UTC time. When hours is omitted, RelevanceCacheRetentionHours is
// used.
func (s *Store) CleanupRelevanceCache(ctx context.Context, hours ...float64) (int64, error) {
	if len(hours) > 1 {
		return 0, fmt.Errorf("cleanup relevance cache: expected at most one hours argument")
	}
	window := RelevanceCacheRetentionHours
	if len(hours) == 1 {
		window = hours[0]
	}
	cutoff := formatRelevanceTime(
		s.utcNow().Add(-time.Duration(window * float64(time.Hour))),
	)
	result, err := s.db.ExecContext(ctx,
		"DELETE FROM relevance_judge_cache WHERE created_at < ?", cutoff)
	if err != nil {
		return 0, fmt.Errorf("cleanup relevance cache: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("read cleaned relevance count: %w", err)
	}
	return count, nil
}
