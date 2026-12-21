package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	// Embed the IANA time zone database so America/Santiago resolves even on
	// minimal containers and Windows hosts without system tzdata.
	_ "time/tzdata"
)

const (
	// DefaultMinMatch is the minimum compatibility score used when none is set.
	DefaultMinMatch = 4
	// SantiagoDayLayout is the date format stored in daily_counters.day.
	SantiagoDayLayout = "2006-01-02"
	// monthLayout is the month key accepted by the cost helpers.
	monthLayout = "2006-01"

	// PlanModeAI lets a guild send offers to the LLM.
	PlanModeAI = "ai"
	// PlanModeKeywordsOnly keeps a guild on the free keyword filter only.
	PlanModeKeywordsOnly = "keywords_only"

	// BYOKProviderGemini is the native Gemini preset.
	BYOKProviderGemini = "gemini"
	// BYOKProviderAnthropic is the native Anthropic preset.
	BYOKProviderAnthropic = "anthropic"
	// BYOKProviderOpenAI is the OpenAI-compatible preset.
	BYOKProviderOpenAI = "openai"
	// BYOKProviderDeepSeek is the DeepSeek preset.
	BYOKProviderDeepSeek = "deepseek"
	// BYOKProviderCustom is a user supplied OpenAI-compatible endpoint.
	BYOKProviderCustom = "custom"
)

// ErrCVUploadLimit is returned when a user reaches the daily CV upload cap.
var ErrCVUploadLimit = errors.New("cv upload limit reached")

// ErrNoUserCV is returned when an operation needs a stored CV that does not exist.
var ErrNoUserCV = errors.New("user cv not found")

var byokProviders = map[string]struct{}{
	BYOKProviderGemini:    {},
	BYOKProviderAnthropic: {},
	BYOKProviderOpenAI:    {},
	BYOKProviderDeepSeek:  {},
	BYOKProviderCustom:    {},
}

var (
	santiagoOnce sync.Once
	santiagoLoc  *time.Location
)

// SantiagoLocation returns the America/Santiago zone, falling back to a fixed
// UTC-4 offset only if the embedded tzdata cannot be loaded.
func SantiagoLocation() *time.Location {
	santiagoOnce.Do(func() {
		location, err := time.LoadLocation("America/Santiago")
		if err != nil {
			location = time.FixedZone("America/Santiago", -4*60*60)
		}
		santiagoLoc = location
	})
	return santiagoLoc
}

// SantiagoDay renders t as the America/Santiago calendar day ("2006-01-02").
func SantiagoDay(t time.Time) string {
	return t.In(SantiagoLocation()).Format(SantiagoDayLayout)
}

// UserCV is one processed CV profile. The PDF itself is never persisted.
type UserCV struct {
	CVID          string
	DiscordUserID int64
	CVHash        string
	ProfileJSON   string
	ProfileLine   string
	KeywordsJSON  string
	PromptVersion string
	Pages         int
	UploadsDay    string
	UploadsToday  int
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// GuildCV links a CV to a guild where it is active.
type GuildCV struct {
	GuildID       int64
	CVID          string
	DiscordUserID int64
	MinMatch      int
	Active        bool
	CVHash        string
	ProfileLine   string
	KeywordsJSON  string
	PromptVersion string
}

// GuildPlan stores the plan limits of one guild.
type GuildPlan struct {
	GuildID          int64
	Plan             string
	MaxCVs           int
	MaxOffersDay     int
	MonthlyBudgetUSD float64
	Mode             string
}

// EvalScore is one cached CV/offer compatibility score.
type EvalScore struct {
	OfferHash     string
	CVHash        string
	PromptVersion string
	Score         int
	Model         string
	CreatedAt     time.Time
}

// UsageEntry is one row of the LLM accounting log.
type UsageEntry struct {
	TS             time.Time
	Kind           string
	Provider       string
	Model          string
	GuildID        *int64
	TokensIn       int
	TokensCachedIn int
	TokensOut      int
	CostUSD        float64
	OK             bool
	LatencyMS      int
}

// UsageSummary aggregates usage_log rows for a month.
type UsageSummary struct {
	Calls          int64
	TokensIn       int64
	TokensCachedIn int64
	TokensOut      int64
	CostUSD        float64
}

// ProviderState is the persisted circuit breaker state of one provider.
type ProviderState struct {
	ProviderName  string
	CooldownUntil *time.Time
	LastError     string
	FailCount     int
}

// BYOKKey is a user supplied API key, encrypted with AES-256-GCM by the caller.
type BYOKKey struct {
	DiscordUserID int64
	Provider      string
	BaseURL       *string
	Model         string
	SupportsPDF   bool
	KeyEnc        []byte
	Nonce         []byte
	CreatedAt     time.Time
}

// scanner is satisfied by *sql.Row and *sql.Rows.
type scanner interface {
	Scan(dest ...any) error
}

func formatTimestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

func parseTimestamp(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse timestamp %q: %w", value, err)
	}
	return parsed, nil
}

func newCVID() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("generate cv id: %w", err)
	}
	return hex.EncodeToString(buffer), nil
}

const userCVColumns = `cv_id, discord_user_id, cv_hash, profile_json,
	profile_line, keywords_json, prompt_version, pages, uploads_day,
	uploads_today, created_at, updated_at`

func scanUserCV(row scanner) (*UserCV, error) {
	var cv UserCV
	var createdAt, updatedAt string
	if err := row.Scan(
		&cv.CVID, &cv.DiscordUserID, &cv.CVHash, &cv.ProfileJSON,
		&cv.ProfileLine, &cv.KeywordsJSON, &cv.PromptVersion, &cv.Pages,
		&cv.UploadsDay, &cv.UploadsToday, &createdAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	created, err := parseTimestamp(createdAt)
	if err != nil {
		return nil, err
	}
	updated, err := parseTimestamp(updatedAt)
	if err != nil {
		return nil, err
	}
	cv.CreatedAt = created
	cv.UpdatedAt = updated
	return &cv, nil
}

// SaveUserCV inserts or updates the CV of a Discord user. The cv_id stays
// stable across replacements so guild_cv and alerts_sent references survive;
// only cv_hash and the profile fields change.
func (s *Store) SaveUserCV(ctx context.Context, cv UserCV) (*UserCV, error) {
	if cv.DiscordUserID == 0 {
		return nil, fmt.Errorf("save user cv: empty discord user id")
	}
	if strings.TrimSpace(cv.CVHash) == "" {
		return nil, fmt.Errorf("save user cv: empty cv hash")
	}
	if strings.TrimSpace(cv.ProfileLine) == "" {
		return nil, fmt.Errorf("save user cv: empty profile line")
	}
	if cv.Pages < 0 {
		return nil, fmt.Errorf("save user cv: negative page count %d", cv.Pages)
	}

	cvID := strings.TrimSpace(cv.CVID)
	if cvID == "" {
		generated, err := newCVID()
		if err != nil {
			return nil, fmt.Errorf("save user cv: %w", err)
		}
		cvID = generated
	}

	now := s.utcNow()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("save user cv: begin: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO user_cv (
			cv_id, discord_user_id, cv_hash, profile_json, profile_line,
			keywords_json, prompt_version, pages, uploads_day, uploads_today,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(discord_user_id) DO UPDATE SET
			cv_hash = excluded.cv_hash,
			profile_json = excluded.profile_json,
			profile_line = excluded.profile_line,
			keywords_json = excluded.keywords_json,
			prompt_version = excluded.prompt_version,
			pages = excluded.pages,
			updated_at = excluded.updated_at`,
		cvID, cv.DiscordUserID, cv.CVHash, cv.ProfileJSON, cv.ProfileLine,
		cv.KeywordsJSON, cv.PromptVersion, cv.Pages, cv.UploadsDay,
		cv.UploadsToday, formatTimestamp(now), formatTimestamp(now),
	); err != nil {
		return nil, fmt.Errorf("save user cv: %w", err)
	}

	saved, err := scanUserCV(tx.QueryRowContext(ctx,
		"SELECT "+userCVColumns+" FROM user_cv WHERE discord_user_id = ?",
		cv.DiscordUserID,
	))
	if err != nil {
		return nil, fmt.Errorf("read saved user cv: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("save user cv: commit: %w", err)
	}
	return saved, nil
}

// GetUserCV returns the stored CV of a Discord user, or nil when absent.
func (s *Store) GetUserCV(ctx context.Context, discordUserID int64) (*UserCV, error) {
	cv, err := scanUserCV(s.db.QueryRowContext(ctx,
		"SELECT "+userCVColumns+" FROM user_cv WHERE discord_user_id = ?",
		discordUserID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get user cv: %w", err)
	}
	return cv, nil
}

// DeleteUserCV removes a user's CV. Related guild_cv and alerts_sent rows
// cascade.
func (s *Store) DeleteUserCV(ctx context.Context, discordUserID int64) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		"DELETE FROM user_cv WHERE discord_user_id = ?", discordUserID)
	if err != nil {
		return false, fmt.Errorf("delete user cv: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read deleted user cv count: %w", err)
	}
	return count > 0, nil
}

// IncrementCVUploads counts one upload for the America/Santiago day and returns
// the number of uploads used today. When the stored day differs the counter
// starts again. It returns ErrCVUploadLimit (with the current count) once limit
// is reached; limit <= 0 means unlimited. Users without a stored CV have
// nothing to count yet, so they get ErrNoUserCV.
func (s *Store) IncrementCVUploads(
	ctx context.Context, discordUserID int64, day string, limit int,
) (int, error) {
	if strings.TrimSpace(day) == "" {
		return 0, fmt.Errorf("increment cv uploads: empty day")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("increment cv uploads: begin: %w", err)
	}
	defer tx.Rollback()

	var storedDay string
	var uploads int
	err = tx.QueryRowContext(ctx, `
		SELECT uploads_day, uploads_today FROM user_cv
		WHERE discord_user_id = ?`, discordUserID,
	).Scan(&storedDay, &uploads)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("increment cv uploads: %w", ErrNoUserCV)
	}
	if err != nil {
		return 0, fmt.Errorf("increment cv uploads: read counter: %w", err)
	}
	if storedDay != day {
		uploads = 0
	}
	if limit > 0 && uploads >= limit {
		return uploads, ErrCVUploadLimit
	}
	uploads++

	if _, err := tx.ExecContext(ctx, `
		UPDATE user_cv
		SET uploads_day = ?, uploads_today = ?, updated_at = ?
		WHERE discord_user_id = ?`,
		day, uploads, formatTimestamp(s.utcNow()), discordUserID,
	); err != nil {
		return 0, fmt.Errorf("increment cv uploads: update counter: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("increment cv uploads: commit: %w", err)
	}
	return uploads, nil
}

// GetCVUploadsToday returns how many CV uploads the user already used for day.
// A missing CV or a different stored day reports zero.
func (s *Store) GetCVUploadsToday(ctx context.Context, discordUserID int64, day string) (int, error) {
	var storedDay string
	var uploads int
	err := s.db.QueryRowContext(ctx, `
		SELECT uploads_day, uploads_today FROM user_cv
		WHERE discord_user_id = ?`, discordUserID,
	).Scan(&storedDay, &uploads)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("get cv uploads today: %w", err)
	}
	if storedDay != day {
		return 0, nil
	}
	return uploads, nil
}

// ActivateGuildCV activates a user's CV in a guild. maxCVs <= 0 means no cap;
// minMatch 0 falls back to DefaultMinMatch.
func (s *Store) ActivateGuildCV(
	ctx context.Context, guildID, discordUserID int64, maxCVs, minMatch int,
) (*GuildCV, error) {
	if minMatch == 0 {
		minMatch = DefaultMinMatch
	}
	if err := validateMatchScore(minMatch); err != nil {
		return nil, fmt.Errorf("activate guild cv: %w", err)
	}
	if err := s.ensureGuild(ctx, guildID); err != nil {
		return nil, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("activate guild cv: begin: %w", err)
	}
	defer tx.Rollback()

	var cvID string
	err = tx.QueryRowContext(ctx,
		"SELECT cv_id FROM user_cv WHERE discord_user_id = ?", discordUserID,
	).Scan(&cvID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("activate guild cv: %w", ErrNoUserCV)
	}
	if err != nil {
		return nil, fmt.Errorf("activate guild cv: read cv: %w", err)
	}

	var active int
	err = tx.QueryRowContext(ctx, `
		SELECT active FROM guild_cv WHERE guild_id = ? AND cv_id = ?`,
		guildID, cvID,
	).Scan(&active)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if maxCVs > 0 {
			var count int
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM guild_cv WHERE guild_id = ? AND active = 1`,
				guildID,
			).Scan(&count); err != nil {
				return nil, fmt.Errorf("activate guild cv: count active cvs: %w", err)
			}
			if count >= maxCVs {
				return nil, fmt.Errorf("activate guild cv: %w", ErrLimitReached)
			}
		}
	case err != nil:
		return nil, fmt.Errorf("activate guild cv: read link: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO guild_cv (guild_id, cv_id, min_match, active)
		VALUES (?, ?, ?, 1)
		ON CONFLICT(guild_id, cv_id) DO UPDATE SET
			active = 1, min_match = excluded.min_match`,
		guildID, cvID, minMatch,
	); err != nil {
		return nil, fmt.Errorf("activate guild cv: upsert link: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("activate guild cv: commit: %w", err)
	}

	return &GuildCV{
		GuildID: guildID, CVID: cvID, DiscordUserID: discordUserID,
		MinMatch: minMatch, Active: true,
	}, nil
}

// DeactivateGuildCV deactivates a user's CV in a guild and reports whether a
// row changed.
func (s *Store) DeactivateGuildCV(
	ctx context.Context, guildID, discordUserID int64,
) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
		UPDATE guild_cv SET active = 0
		WHERE guild_id = ? AND active = 1 AND cv_id IN (
			SELECT cv_id FROM user_cv WHERE discord_user_id = ?
		)`, guildID, discordUserID)
	if err != nil {
		return false, fmt.Errorf("deactivate guild cv: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read deactivated guild cv count: %w", err)
	}
	return count > 0, nil
}

// SetGuildCVMinMatch updates the per-user minimum score inside one guild.
func (s *Store) SetGuildCVMinMatch(
	ctx context.Context, guildID, discordUserID int64, minMatch int,
) (bool, error) {
	if err := validateMatchScore(minMatch); err != nil {
		return false, fmt.Errorf("set guild cv min match: %w", err)
	}
	result, err := s.db.ExecContext(ctx, `
		UPDATE guild_cv SET min_match = ?
		WHERE guild_id = ? AND cv_id IN (
			SELECT cv_id FROM user_cv WHERE discord_user_id = ?
		)`, minMatch, guildID, discordUserID)
	if err != nil {
		return false, fmt.Errorf("set guild cv min match: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read updated guild cv count: %w", err)
	}
	return count > 0, nil
}

// ListGuildCVs returns the CVs linked to a guild, joined with their profiles.
func (s *Store) ListGuildCVs(
	ctx context.Context, guildID int64, activeOnly bool,
) ([]GuildCV, error) {
	query := `
		SELECT g.guild_id, g.cv_id, u.discord_user_id, g.min_match, g.active,
			u.cv_hash, u.profile_line, u.keywords_json, u.prompt_version
		FROM guild_cv g
		JOIN user_cv u ON u.cv_id = g.cv_id
		WHERE g.guild_id = ?`
	if activeOnly {
		query += " AND g.active = 1"
	}
	query += " ORDER BY g.cv_id"

	rows, err := s.db.QueryContext(ctx, query, guildID)
	if err != nil {
		return nil, fmt.Errorf("list guild cvs: %w", err)
	}
	defer rows.Close()

	result := make([]GuildCV, 0)
	for rows.Next() {
		var entry GuildCV
		var active int
		if err := rows.Scan(
			&entry.GuildID, &entry.CVID, &entry.DiscordUserID, &entry.MinMatch,
			&active, &entry.CVHash, &entry.ProfileLine,
			&entry.KeywordsJSON, &entry.PromptVersion,
		); err != nil {
			return nil, fmt.Errorf("scan guild cv: %w", err)
		}
		entry.Active = active != 0
		result = append(result, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate guild cvs: %w", err)
	}
	return result, nil
}

// CountActiveGuildCVs returns how many CVs are active in a guild.
func (s *Store) CountActiveGuildCVs(ctx context.Context, guildID int64) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM guild_cv WHERE guild_id = ? AND active = 1`,
		guildID,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count active guild cvs: %w", err)
	}
	return count, nil
}

// SaveGuildPlan inserts or replaces the plan of a guild.
func (s *Store) SaveGuildPlan(ctx context.Context, plan GuildPlan) error {
	if strings.TrimSpace(plan.Plan) == "" {
		return fmt.Errorf("save guild plan: empty plan")
	}
	if plan.Mode == "" {
		plan.Mode = PlanModeAI
	}
	if err := validatePlanMode(plan.Mode); err != nil {
		return fmt.Errorf("save guild plan: %w", err)
	}
	if plan.MaxCVs < 0 || plan.MaxOffersDay < 0 || plan.MonthlyBudgetUSD < 0 {
		return fmt.Errorf("save guild plan: negative limits")
	}
	if err := s.ensureGuild(ctx, plan.GuildID); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO guild_plan (
			guild_id, plan, max_cvs, max_offers_day, monthly_budget_usd, mode
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(guild_id) DO UPDATE SET
			plan = excluded.plan,
			max_cvs = excluded.max_cvs,
			max_offers_day = excluded.max_offers_day,
			monthly_budget_usd = excluded.monthly_budget_usd,
			mode = excluded.mode`,
		plan.GuildID, plan.Plan, plan.MaxCVs, plan.MaxOffersDay,
		plan.MonthlyBudgetUSD, plan.Mode,
	); err != nil {
		return fmt.Errorf("save guild plan: %w", err)
	}
	return nil
}

// GetGuildPlan returns the stored plan of a guild, or nil when unset.
func (s *Store) GetGuildPlan(ctx context.Context, guildID int64) (*GuildPlan, error) {
	var plan GuildPlan
	err := s.db.QueryRowContext(ctx, `
		SELECT guild_id, plan, max_cvs, max_offers_day, monthly_budget_usd, mode
		FROM guild_plan WHERE guild_id = ?`, guildID,
	).Scan(
		&plan.GuildID, &plan.Plan, &plan.MaxCVs, &plan.MaxOffersDay,
		&plan.MonthlyBudgetUSD, &plan.Mode,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get guild plan: %w", err)
	}
	return &plan, nil
}

// SetGuildMode switches a guild between AI and keyword-only mode.
func (s *Store) SetGuildMode(ctx context.Context, guildID int64, mode string) error {
	if err := validatePlanMode(mode); err != nil {
		return fmt.Errorf("set guild mode: %w", err)
	}
	if err := s.ensureGuild(ctx, guildID); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx,
		"UPDATE guild_plan SET mode = ? WHERE guild_id = ?", mode, guildID,
	); err != nil {
		return fmt.Errorf("set guild mode: %w", err)
	}
	return nil
}

// SaveEvalScore inserts or refreshes a cached compatibility score.
func (s *Store) SaveEvalScore(
	ctx context.Context, offerHash, cvHash, promptVersion string,
	score int, model string,
) error {
	if strings.TrimSpace(offerHash) == "" || strings.TrimSpace(cvHash) == "" {
		return fmt.Errorf("save eval score: empty offer or cv hash")
	}
	if strings.TrimSpace(promptVersion) == "" {
		return fmt.Errorf("save eval score: empty prompt version")
	}
	if err := validateMatchScore(score); err != nil {
		return fmt.Errorf("save eval score: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO eval_cache (
			offer_hash, cv_hash, prompt_version, score, model, created_at
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(offer_hash, cv_hash, prompt_version) DO UPDATE SET
			score = excluded.score,
			model = excluded.model,
			created_at = excluded.created_at`,
		offerHash, cvHash, promptVersion, score, model,
		formatTimestamp(s.utcNow()),
	); err != nil {
		return fmt.Errorf("save eval score: %w", err)
	}
	return nil
}

// GetEvalScore returns a cached score, or nil when the key is unknown.
func (s *Store) GetEvalScore(
	ctx context.Context, offerHash, cvHash, promptVersion string,
) (*EvalScore, error) {
	var entry EvalScore
	var createdAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT offer_hash, cv_hash, prompt_version, score, model, created_at
		FROM eval_cache
		WHERE offer_hash = ? AND cv_hash = ? AND prompt_version = ?`,
		offerHash, cvHash, promptVersion,
	).Scan(
		&entry.OfferHash, &entry.CVHash, &entry.PromptVersion, &entry.Score,
		&entry.Model, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get eval score: %w", err)
	}
	created, err := parseTimestamp(createdAt)
	if err != nil {
		return nil, err
	}
	entry.CreatedAt = created
	return &entry, nil
}

// CleanupEvalCache deletes scores older than ttlHours and returns the count.
func (s *Store) CleanupEvalCache(ctx context.Context, ttlHours float64) (int64, error) {
	if ttlHours <= 0 {
		return 0, fmt.Errorf("cleanup eval cache: ttl must be positive")
	}
	cutoff := s.utcNow().Add(-time.Duration(ttlHours * float64(time.Hour)))
	result, err := s.db.ExecContext(ctx,
		"DELETE FROM eval_cache WHERE created_at < ?", formatTimestamp(cutoff))
	if err != nil {
		return 0, fmt.Errorf("cleanup eval cache: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("read cleaned eval cache count: %w", err)
	}
	return count, nil
}

// MarkAlertSent records an alert and reports whether it was new. Repeated calls
// for the same (guild, cv, offer) return false.
func (s *Store) MarkAlertSent(
	ctx context.Context, guildID int64, cvID, offerHash string, score int,
) (bool, error) {
	if strings.TrimSpace(cvID) == "" || strings.TrimSpace(offerHash) == "" {
		return false, fmt.Errorf("mark alert sent: empty cv or offer hash")
	}
	if err := validateMatchScore(score); err != nil {
		return false, fmt.Errorf("mark alert sent: %w", err)
	}
	if err := s.ensureGuild(ctx, guildID); err != nil {
		return false, err
	}
	result, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO alerts_sent
			(guild_id, cv_id, offer_hash, score, sent_at)
		VALUES (?, ?, ?, ?, ?)`,
		guildID, cvID, offerHash, score, formatTimestamp(s.utcNow()),
	)
	if err != nil {
		return false, fmt.Errorf("mark alert sent: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read alert insert count: %w", err)
	}
	return count == 1, nil
}

// WasAlertSent reports whether an alert for (guild, cv, offer) already exists.
func (s *Store) WasAlertSent(
	ctx context.Context, guildID int64, cvID, offerHash string,
) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM alerts_sent
		WHERE guild_id = ? AND cv_id = ? AND offer_hash = ?`,
		guildID, cvID, offerHash,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("check alert sent: %w", err)
	}
	return count > 0, nil
}

// RecordUsage appends one LLM accounting row. Failed calls are stored with
// ok = false because they may still have consumed tokens.
func (s *Store) RecordUsage(ctx context.Context, entry UsageEntry) error {
	if strings.TrimSpace(entry.Kind) == "" || strings.TrimSpace(entry.Provider) == "" {
		return fmt.Errorf("record usage: empty kind or provider")
	}
	if entry.TokensIn < 0 || entry.TokensCachedIn < 0 || entry.TokensOut < 0 {
		return fmt.Errorf("record usage: negative token count")
	}
	if entry.CostUSD < 0 {
		return fmt.Errorf("record usage: negative cost")
	}
	ts := entry.TS
	if ts.IsZero() {
		ts = s.utcNow()
	}
	ok := 0
	if entry.OK {
		ok = 1
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO usage_log (
			ts, kind, provider, model, guild_id, tokens_in, tokens_cached_in,
			tokens_out, cost_usd, ok, latency_ms
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		formatTimestamp(ts), entry.Kind, entry.Provider, entry.Model,
		entry.GuildID, entry.TokensIn, entry.TokensCachedIn, entry.TokensOut,
		entry.CostUSD, ok, entry.LatencyMS,
	); err != nil {
		return fmt.Errorf("record usage: %w", err)
	}
	return nil
}

// MonthlyUsage aggregates usage_log for the America/Santiago month "2006-01".
// A nil guildID aggregates every guild (the global budget).
func (s *Store) MonthlyUsage(
	ctx context.Context, guildID *int64, month string,
) (UsageSummary, error) {
	start, end, err := monthBounds(month)
	if err != nil {
		return UsageSummary{}, fmt.Errorf("monthly usage: %w", err)
	}
	query := `
		SELECT COUNT(*), COALESCE(SUM(tokens_in), 0),
			COALESCE(SUM(tokens_cached_in), 0), COALESCE(SUM(tokens_out), 0),
			COALESCE(SUM(cost_usd), 0)
		FROM usage_log
		WHERE ts >= ? AND ts < ?`
	args := []any{start, end}
	if guildID != nil {
		query += " AND guild_id = ?"
		args = append(args, *guildID)
	}

	var summary UsageSummary
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(
		&summary.Calls, &summary.TokensIn, &summary.TokensCachedIn,
		&summary.TokensOut, &summary.CostUSD,
	); err != nil {
		return UsageSummary{}, fmt.Errorf("monthly usage: %w", err)
	}
	return summary, nil
}

// MonthlyCostByGuild returns the month cost charged to one guild.
func (s *Store) MonthlyCostByGuild(
	ctx context.Context, guildID int64, month string,
) (float64, error) {
	summary, err := s.MonthlyUsage(ctx, &guildID, month)
	if err != nil {
		return 0, fmt.Errorf("monthly cost by guild: %w", err)
	}
	return summary.CostUSD, nil
}

// MonthlyCostTotal returns the month cost of every guild.
func (s *Store) MonthlyCostTotal(ctx context.Context, month string) (float64, error) {
	summary, err := s.MonthlyUsage(ctx, nil, month)
	if err != nil {
		return 0, fmt.Errorf("monthly cost total: %w", err)
	}
	return summary.CostUSD, nil
}

// monthBounds converts an America/Santiago month key to a UTC [start, end)
// range. Usage rows are stored in UTC, so the range is offset-aware.
func monthBounds(month string) (string, string, error) {
	start, err := time.ParseInLocation(monthLayout, month, SantiagoLocation())
	if err != nil {
		return "", "", fmt.Errorf("parse month %q: %w", month, err)
	}
	end := start.AddDate(0, 1, 0)
	return formatTimestamp(start), formatTimestamp(end), nil
}

// GetProviderState returns the persisted circuit breaker state, or nil.
func (s *Store) GetProviderState(
	ctx context.Context, providerName string,
) (*ProviderState, error) {
	var state ProviderState
	var cooldown sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT provider_name, cooldown_until, last_error, fail_count
		FROM provider_state WHERE provider_name = ?`, providerName,
	).Scan(&state.ProviderName, &cooldown, &state.LastError, &state.FailCount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get provider state: %w", err)
	}
	if cooldown.Valid && cooldown.String != "" {
		until, err := parseTimestamp(cooldown.String)
		if err != nil {
			return nil, err
		}
		state.CooldownUntil = &until
	}
	return &state, nil
}

// RecordProviderFailure stores a cooldown and increments the failure counter.
func (s *Store) RecordProviderFailure(
	ctx context.Context, providerName string, cooldownUntil time.Time, lastError string,
) error {
	if strings.TrimSpace(providerName) == "" {
		return fmt.Errorf("record provider failure: empty provider name")
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO provider_state (
			provider_name, cooldown_until, last_error, fail_count
		) VALUES (?, ?, ?, 1)
		ON CONFLICT(provider_name) DO UPDATE SET
			cooldown_until = excluded.cooldown_until,
			last_error = excluded.last_error,
			fail_count = provider_state.fail_count + 1`,
		providerName, formatTimestamp(cooldownUntil), lastError,
	); err != nil {
		return fmt.Errorf("record provider failure: %w", err)
	}
	return nil
}

// ClearProviderFailure resets the cooldown and failure counter of a provider.
func (s *Store) ClearProviderFailure(ctx context.Context, providerName string) error {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE provider_state
		SET cooldown_until = NULL, last_error = '', fail_count = 0
		WHERE provider_name = ?`, providerName,
	); err != nil {
		return fmt.Errorf("clear provider failure: %w", err)
	}
	return nil
}

// IncrementDailyOffers counts one offer sent to the LLM for the guild on day
// and returns the new daily total.
func (s *Store) IncrementDailyOffers(
	ctx context.Context, guildID int64, day string,
) (int, error) {
	if strings.TrimSpace(day) == "" {
		return 0, fmt.Errorf("increment daily offers: empty day")
	}
	if err := s.ensureGuild(ctx, guildID); err != nil {
		return 0, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("increment daily offers: begin: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO daily_counters (guild_id, day, offers_sent)
		VALUES (?, ?, 1)
		ON CONFLICT(guild_id, day) DO UPDATE SET
			offers_sent = daily_counters.offers_sent + 1`,
		guildID, day,
	); err != nil {
		return 0, fmt.Errorf("increment daily offers: upsert: %w", err)
	}

	var offers int
	if err := tx.QueryRowContext(ctx, `
		SELECT offers_sent FROM daily_counters
		WHERE guild_id = ? AND day = ?`, guildID, day,
	).Scan(&offers); err != nil {
		return 0, fmt.Errorf("increment daily offers: read counter: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("increment daily offers: commit: %w", err)
	}
	return offers, nil
}

// DailyOffers returns how many offers the guild already sent on day.
func (s *Store) DailyOffers(ctx context.Context, guildID int64, day string) (int, error) {
	var offers int
	err := s.db.QueryRowContext(ctx, `
		SELECT offers_sent FROM daily_counters
		WHERE guild_id = ? AND day = ?`, guildID, day,
	).Scan(&offers)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("daily offers: %w", err)
	}
	return offers, nil
}

// SaveBYOKKey inserts or replaces the encrypted API key of a user.
func (s *Store) SaveBYOKKey(ctx context.Context, key BYOKKey) error {
	if key.DiscordUserID == 0 {
		return fmt.Errorf("save byok key: empty discord user id")
	}
	if _, ok := byokProviders[key.Provider]; !ok {
		return fmt.Errorf("save byok key: unknown provider %q", key.Provider)
	}
	if strings.TrimSpace(key.Model) == "" {
		return fmt.Errorf("save byok key: empty model")
	}
	if key.Provider == BYOKProviderCustom &&
		(key.BaseURL == nil || strings.TrimSpace(*key.BaseURL) == "") {
		return fmt.Errorf("save byok key: custom provider requires base url")
	}
	if len(key.KeyEnc) == 0 || len(key.Nonce) == 0 {
		return fmt.Errorf("save byok key: empty encrypted key or nonce")
	}
	createdAt := key.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.utcNow()
	}
	supportsPDF := 0
	if key.SupportsPDF {
		supportsPDF = 1
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO byok_key (
			discord_user_id, provider, base_url, model, supports_pdf,
			key_enc, nonce, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(discord_user_id) DO UPDATE SET
			provider = excluded.provider,
			base_url = excluded.base_url,
			model = excluded.model,
			supports_pdf = excluded.supports_pdf,
			key_enc = excluded.key_enc,
			nonce = excluded.nonce,
			created_at = excluded.created_at`,
		key.DiscordUserID, key.Provider, key.BaseURL, key.Model, supportsPDF,
		key.KeyEnc, key.Nonce, formatTimestamp(createdAt),
	); err != nil {
		return fmt.Errorf("save byok key: %w", err)
	}
	return nil
}

// GetBYOKKey returns a user's BYOK configuration, or nil when unset.
func (s *Store) GetBYOKKey(ctx context.Context, discordUserID int64) (*BYOKKey, error) {
	var key BYOKKey
	var baseURL sql.NullString
	var supportsPDF int
	var createdAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT discord_user_id, provider, base_url, model, supports_pdf,
			key_enc, nonce, created_at
		FROM byok_key WHERE discord_user_id = ?`, discordUserID,
	).Scan(
		&key.DiscordUserID, &key.Provider, &baseURL, &key.Model,
		&supportsPDF, &key.KeyEnc, &key.Nonce, &createdAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get byok key: %w", err)
	}
	if baseURL.Valid {
		value := baseURL.String
		key.BaseURL = &value
	}
	key.SupportsPDF = supportsPDF != 0
	created, err := parseTimestamp(createdAt)
	if err != nil {
		return nil, err
	}
	key.CreatedAt = created
	return &key, nil
}

// DeleteBYOKKey removes a user's BYOK configuration.
func (s *Store) DeleteBYOKKey(ctx context.Context, discordUserID int64) (bool, error) {
	result, err := s.db.ExecContext(ctx,
		"DELETE FROM byok_key WHERE discord_user_id = ?", discordUserID)
	if err != nil {
		return false, fmt.Errorf("delete byok key: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read deleted byok count: %w", err)
	}
	return count > 0, nil
}

func validateMatchScore(score int) error {
	if score < 1 || score > 5 {
		return fmt.Errorf("match score %d out of range 1-5", score)
	}
	return nil
}

func validatePlanMode(mode string) error {
	switch mode {
	case PlanModeAI, PlanModeKeywordsOnly:
		return nil
	default:
		return fmt.Errorf("unknown plan mode %q", mode)
	}
}
