package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func fixedClock(at time.Time) func() time.Time {
	return func() time.Time { return at }
}

func equalTermScore(a, b TermScore) bool {
	return a.Term == b.Term && a.Weight == b.Weight && a.Policy == b.Policy &&
		a.Reason == b.Reason && a.Source == b.Source &&
		a.ProfileVersion == b.ProfileVersion && a.UpdatedAt.Equal(b.UpdatedAt)
}

func equalVerdict(a, b RelevanceVerdict) bool {
	return a.JobHash == b.JobHash && a.KeywordsHash == b.KeywordsHash &&
		a.Relevant == b.Relevant && a.Confidence == b.Confidence &&
		a.Reason == b.Reason && a.Provider == b.Provider &&
		a.CreatedAt.Equal(b.CreatedAt)
}

func testTermScore(term string) TermScore {
	return TermScore{
		Term:           term,
		Weight:         TermWeightHigh,
		Policy:         TermPolicyNormal,
		Reason:         "rol técnico específico",
		Source:         TermSourceLLM,
		ProfileVersion: 2,
	}
}

func TestRelevanceSchemaMigrationIsIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")

	store, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open() unexpected error: %v", err)
	}
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	store.now = fixedClock(now)
	score := testTermScore("backend")
	score.UpdatedAt = now
	if err := store.PutTermScore(ctx, score); err != nil {
		t.Fatalf("PutTermScore() unexpected error: %v", err)
	}
	if err := store.Initialize(ctx); err != nil {
		t.Fatalf("Initialize() second run unexpected error: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() unexpected error: %v", err)
	}

	// Reopen simulates a bot restart: migrations run again over an existing DB.
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open() after restart unexpected error: %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("Close() unexpected error: %v", err)
		}
	})
	stored, err := reopened.GetTermScore(ctx, "backend")
	if err != nil {
		t.Fatalf("GetTermScore() unexpected error: %v", err)
	}
	if !equalTermScore(stored, score) {
		t.Fatalf("GetTermScore() = %+v, want %+v", stored, score)
	}
}

func TestRelevanceSchemaIndexesExist(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	rows, err := store.db.QueryContext(ctx, `
		SELECT name FROM sqlite_master
		WHERE type = 'index' AND name IN (
			'idx_guild_keyword_profiles_due',
			'idx_relevance_judge_cache_created_at')`)
	if err != nil {
		t.Fatalf("query indexes: %v", err)
	}
	defer rows.Close()

	names := make([]string, 0, 2)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan index name: %v", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate index names: %v", err)
	}
	if len(names) != 2 {
		t.Fatalf("indexes = %v, want both relevance indexes", names)
	}
}

func TestTermScoreGlobalCache(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	store.now = fixedClock(now)

	score := testTermScore("Backend")
	score.UpdatedAt = now
	if err := store.PutTermScore(ctx, score); err != nil {
		t.Fatalf("PutTermScore() unexpected error: %v", err)
	}
	stored, err := store.GetTermScore(ctx, "backend")
	if err != nil {
		t.Fatalf("GetTermScore() unexpected error: %v", err)
	}
	normalized := score
	normalized.Term = "backend"
	if !equalTermScore(stored, normalized) {
		t.Fatalf("GetTermScore() = %+v, want %+v", stored, normalized)
	}

	// Overwrite keeps a single global row per term.
	refreshed := testTermScore("backend")
	refreshed.Weight = TermWeightLow
	refreshed.Policy = TermPolicyContextRequired
	refreshed.Source = TermSourceHeuristic
	refreshed.ProfileVersion = 3
	refreshed.UpdatedAt = now.Add(time.Hour)
	if err := store.PutTermScore(ctx, refreshed); err != nil {
		t.Fatalf("PutTermScore() overwrite unexpected error: %v", err)
	}
	stored, err = store.GetTermScore(ctx, "BACKEND")
	if err != nil {
		t.Fatalf("GetTermScore() after overwrite unexpected error: %v", err)
	}
	if !equalTermScore(stored, refreshed) {
		t.Fatalf("GetTermScore() after overwrite = %+v, want %+v", stored, refreshed)
	}

	batch, err := store.GetTermScores(ctx, []string{"backend", "it", "it"})
	if err != nil {
		t.Fatalf("GetTermScores() unexpected error: %v", err)
	}
	if len(batch) != 1 {
		t.Fatalf("GetTermScores() = %+v, want only the cached term", batch)
	}
	if !equalTermScore(batch["backend"], refreshed) {
		t.Fatalf("GetTermScores()[backend] = %+v, want %+v", batch["backend"], refreshed)
	}

	if _, err := store.GetTermScore(ctx, "desarrollo"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetTermScore(missing) error = %v, want ErrNotFound", err)
	}
	if _, err := store.GetTermScore(ctx, "  "); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetTermScore(empty) error = %v, want ErrNotFound", err)
	}

	invalid := testTermScore("qa")
	invalid.Weight = "ultra"
	if err := store.PutTermScore(ctx, invalid); err == nil {
		t.Fatal("PutTermScore(invalid weight) error = nil, want an error")
	}
	invalid = testTermScore("qa")
	invalid.Policy = "cualquiera"
	if err := store.PutTermScore(ctx, invalid); err == nil {
		t.Fatal("PutTermScore(invalid policy) error = nil, want an error")
	}
	invalid = testTermScore("qa")
	invalid.Source = "oracle"
	if err := store.PutTermScore(ctx, invalid); err == nil {
		t.Fatal("PutTermScore(invalid source) error = nil, want an error")
	}
}

func TestGuildKeywordProfileQueue(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	store.now = fixedClock(now)

	profile, err := store.GetGuildKeywordProfile(ctx, guild)
	if err != nil {
		t.Fatalf("GetGuildKeywordProfile() unexpected error: %v", err)
	}
	if profile != nil {
		t.Fatalf("GetGuildKeywordProfile() = %+v, want nil for unconfigured guild", profile)
	}

	if err := store.MarkGuildProfileDirty(ctx, guild, "hash-a", now.Add(90*time.Second)); err != nil {
		t.Fatalf("MarkGuildProfileDirty() unexpected error: %v", err)
	}
	if err := store.MarkGuildProfileDirty(ctx, guild, "hash-a", now.Add(3*time.Minute)); err != nil {
		t.Fatalf("MarkGuildProfileDirty() second call unexpected error: %v", err)
	}
	stored, err := store.GetGuildKeywordProfile(ctx, guild)
	if err != nil {
		t.Fatalf("GetGuildKeywordProfile() unexpected error: %v", err)
	}
	if stored == nil || stored.Status != ProfileStatusPending ||
		!stored.RecomputeAfter.Equal(now.Add(3*time.Minute)) {
		t.Fatalf("GetGuildKeywordProfile() = %+v, want pending with debounce window", stored)
	}

	// Not due yet inside the debounce window.
	due, err := store.ListDueKeywordProfiles(ctx, now.Add(time.Minute), 10)
	if err != nil {
		t.Fatalf("ListDueKeywordProfiles() unexpected error: %v", err)
	}
	if len(due) != 0 {
		t.Fatalf("ListDueKeywordProfiles() inside debounce = %+v, want empty", due)
	}

	// Due after the debounce window.
	due, err = store.ListDueKeywordProfiles(ctx, now.Add(4*time.Minute), 10)
	if err != nil {
		t.Fatalf("ListDueKeywordProfiles() unexpected error: %v", err)
	}
	if len(due) != 1 || due[0].GuildID != guild || due[0].KeywordsHash != "hash-a" {
		t.Fatalf("ListDueKeywordProfiles() = %+v, want the pending guild", due)
	}

	// Failure increments attempts and reschedules.
	if err := store.MarkGuildProfileFailed(ctx, guild, "429 rate limited", now.Add(time.Hour)); err != nil {
		t.Fatalf("MarkGuildProfileFailed() unexpected error: %v", err)
	}
	if err := store.MarkGuildProfileFailed(ctx, guild, "timeout", now.Add(2*time.Hour)); err != nil {
		t.Fatalf("MarkGuildProfileFailed() second call unexpected error: %v", err)
	}
	stored, err = store.GetGuildKeywordProfile(ctx, guild)
	if err != nil {
		t.Fatalf("GetGuildKeywordProfile() unexpected error: %v", err)
	}
	if stored.Status != ProfileStatusFailed || stored.Attempts != 2 || stored.LastError != "timeout" {
		t.Fatalf("profile after failures = %+v, want failed with 2 attempts", stored)
	}

	// Successful save clears the queue entry.
	if err := store.SaveGuildKeywordProfile(ctx, KeywordProfile{
		GuildID:        guild,
		KeywordsHash:   "hash-a",
		ProfileVersion: 2,
		Summary:        "servidor de desarrollo backend",
		Status:         ProfileStatusLLMReady,
		UpdatedAt:      now.Add(3 * time.Hour),
	}); err != nil {
		t.Fatalf("SaveGuildKeywordProfile() unexpected error: %v", err)
	}
	due, err = store.ListDueKeywordProfiles(ctx, now.Add(5*time.Hour), 10)
	if err != nil {
		t.Fatalf("ListDueKeywordProfiles() unexpected error: %v", err)
	}
	if len(due) != 0 {
		t.Fatalf("ListDueKeywordProfiles() after llm_ready = %+v, want empty", due)
	}
	stored, err = store.GetGuildKeywordProfile(ctx, guild)
	if err != nil {
		t.Fatalf("GetGuildKeywordProfile() unexpected error: %v", err)
	}
	if stored.Status != ProfileStatusLLMReady || stored.Summary != "servidor de desarrollo backend" ||
		!stored.RecomputeAfter.IsZero() {
		t.Fatalf("profile after save = %+v, want llm_ready without schedule", stored)
	}

	if err := store.MarkGuildProfileFailed(ctx, otherGuild, "no profile", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("MarkGuildProfileFailed(missing) error = %v, want ErrNotFound", err)
	}
	if err := store.MarkGuildProfileDirty(ctx, guild, "  ", now); err == nil {
		t.Fatal("MarkGuildProfileDirty(empty hash) error = nil, want an error")
	}
	if err := store.SaveGuildKeywordProfile(ctx, KeywordProfile{
		GuildID: guild, KeywordsHash: "h", Status: "roto",
	}); err == nil {
		t.Fatal("SaveGuildKeywordProfile(invalid status) error = nil, want an error")
	}
	if _, err := store.ListDueKeywordProfiles(ctx, now, 0); err == nil {
		t.Fatal("ListDueKeywordProfiles(limit=0) error = nil, want an error")
	}
}

func TestListDueKeywordProfilesOrderAndLimit(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	store.now = fixedClock(now)

	if err := store.MarkGuildProfileDirty(ctx, guild, "hash-1", now.Add(time.Hour)); err != nil {
		t.Fatalf("MarkGuildProfileDirty() unexpected error: %v", err)
	}
	if err := store.MarkGuildProfileDirty(ctx, otherGuild, "hash-2", now.Add(-time.Hour)); err != nil {
		t.Fatalf("MarkGuildProfileDirty() unexpected error: %v", err)
	}
	third := int64(3)
	if err := store.MarkGuildProfileDirty(ctx, third, "hash-3", now.Add(-2*time.Hour)); err != nil {
		t.Fatalf("MarkGuildProfileDirty() unexpected error: %v", err)
	}

	due, err := store.ListDueKeywordProfiles(ctx, now, 2)
	if err != nil {
		t.Fatalf("ListDueKeywordProfiles() unexpected error: %v", err)
	}
	if len(due) != 2 {
		t.Fatalf("ListDueKeywordProfiles() = %+v, want the two overdue rows", due)
	}
	if due[0].GuildID != third || due[1].GuildID != otherGuild {
		t.Fatalf("ListDueKeywordProfiles() order = [%d %d], want oldest scheduled first",
			due[0].GuildID, due[1].GuildID)
	}

	// Rows without a scheduled time are treated as due immediately and come first.
	if err := store.SaveGuildKeywordProfile(ctx, KeywordProfile{
		GuildID:      otherGuild,
		KeywordsHash: "hash-2",
		Status:       ProfileStatusPending,
	}); err != nil {
		t.Fatalf("SaveGuildKeywordProfile() unexpected error: %v", err)
	}
	due, err = store.ListDueKeywordProfiles(ctx, now, 10)
	if err != nil {
		t.Fatalf("ListDueKeywordProfiles() unexpected error: %v", err)
	}
	// guild is still inside its future debounce window, so it stays out.
	if len(due) != 2 || due[0].GuildID != otherGuild || !due[0].RecomputeAfter.IsZero() ||
		due[1].GuildID != third {
		t.Fatalf("ListDueKeywordProfiles() with NULL schedule = %+v, want unscheduled row first", due)
	}
}

func TestRequeueProfilesForNewDay(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := time.Date(2026, 12, 26, 23, 30, 0, 0, time.UTC)
	store.now = fixedClock(now)
	newDay := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)

	// Overdue row from the previous day.
	if err := store.MarkGuildProfileDirty(ctx, guild, "hash-a", now.Add(-24*time.Hour)); err != nil {
		t.Fatalf("MarkGuildProfileDirty() unexpected error: %v", err)
	}
	// Row without a scheduled time.
	if err := store.SaveGuildKeywordProfile(ctx, KeywordProfile{
		GuildID:      otherGuild,
		KeywordsHash: "hash-b",
		Status:       ProfileStatusPending,
	}); err != nil {
		t.Fatalf("SaveGuildKeywordProfile() unexpected error: %v", err)
	}
	// Row already scheduled inside the new day stays untouched.
	future := int64(3)
	if err := store.MarkGuildProfileDirty(ctx, future, "hash-c", newDay.Add(time.Hour)); err != nil {
		t.Fatalf("MarkGuildProfileDirty() unexpected error: %v", err)
	}
	// Finished profiles are never requeued.
	if err := store.SaveGuildKeywordProfile(ctx, KeywordProfile{
		GuildID:      int64(4),
		KeywordsHash: "hash-d",
		Status:       ProfileStatusLLMReady,
	}); err != nil {
		t.Fatalf("SaveGuildKeywordProfile() unexpected error: %v", err)
	}

	count, err := store.RequeueProfilesForNewDay(ctx, newDay)
	if err != nil {
		t.Fatalf("RequeueProfilesForNewDay() unexpected error: %v", err)
	}
	if count != 2 {
		t.Fatalf("RequeueProfilesForNewDay() = %d, want 2 requeued rows", count)
	}

	for _, id := range []int64{guild, otherGuild} {
		profile, err := store.GetGuildKeywordProfile(ctx, id)
		if err != nil {
			t.Fatalf("GetGuildKeywordProfile(%d) unexpected error: %v", id, err)
		}
		if profile == nil || !profile.RecomputeAfter.Equal(newDay) {
			t.Fatalf("profile %d after requeue = %+v, want recompute at %v", id, profile, newDay)
		}
	}
	profile, err := store.GetGuildKeywordProfile(ctx, future)
	if err != nil {
		t.Fatalf("GetGuildKeywordProfile() unexpected error: %v", err)
	}
	if !profile.RecomputeAfter.Equal(newDay.Add(time.Hour)) {
		t.Fatalf("future profile after requeue = %+v, want untouched schedule", profile)
	}
	profile, err = store.GetGuildKeywordProfile(ctx, 4)
	if err != nil {
		t.Fatalf("GetGuildKeywordProfile() unexpected error: %v", err)
	}
	if profile.Status != ProfileStatusLLMReady || !profile.RecomputeAfter.IsZero() {
		t.Fatalf("llm_ready profile after requeue = %+v, want untouched", profile)
	}

	if _, err := store.RequeueProfilesForNewDay(ctx, time.Time{}); err == nil {
		t.Fatal("RequeueProfilesForNewDay(zero) error = nil, want an error")
	}
}

func TestGuildKeywordProfileTerms(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	store.now = fixedClock(now)

	term := testTermScore("Backend")
	term.UpdatedAt = now
	if err := store.PutGuildProfileTerm(ctx, guild, term); err != nil {
		t.Fatalf("PutGuildProfileTerm() unexpected error: %v", err)
	}
	other := testTermScore("it")
	other.Weight = TermWeightLow
	other.Policy = TermPolicyContextRequired
	other.Source = TermSourceHeuristic
	other.UpdatedAt = now
	if err := store.PutGuildProfileTerm(ctx, guild, other); err != nil {
		t.Fatalf("PutGuildProfileTerm() unexpected error: %v", err)
	}

	terms, err := store.GetGuildProfileTerms(ctx, guild)
	if err != nil {
		t.Fatalf("GetGuildProfileTerms() unexpected error: %v", err)
	}
	if len(terms) != 2 || terms[0].Term != "backend" || terms[1].Term != "it" {
		t.Fatalf("GetGuildProfileTerms() = %+v, want backend and it ordered", terms)
	}
	// Global cache stays independent from per-guild overrides.
	if _, err := store.GetTermScore(ctx, "backend"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetTermScore() = %v, want ErrNotFound (global cache untouched)", err)
	}

	// Upsert overwrites the same (guild, term) row.
	updated := testTermScore("backend")
	updated.Weight = TermWeightMedium
	updated.UpdatedAt = now.Add(time.Hour)
	if err := store.PutGuildProfileTerm(ctx, guild, updated); err != nil {
		t.Fatalf("PutGuildProfileTerm() overwrite unexpected error: %v", err)
	}
	terms, err = store.GetGuildProfileTerms(ctx, guild)
	if err != nil {
		t.Fatalf("GetGuildProfileTerms() unexpected error: %v", err)
	}
	if len(terms) != 2 {
		t.Fatalf("GetGuildProfileTerms() after upsert = %+v, want 2 rows", terms)
	}
	if terms[0].Weight != TermWeightMedium {
		t.Fatalf("GetGuildProfileTerms()[backend].Weight = %q, want medium", terms[0].Weight)
	}

	// Replace swaps the whole set atomically.
	replacement := testTermScore("cloud")
	replacement.Reason = ""
	replacement.Source = TermSourceHeuristic
	replacement.UpdatedAt = now.Add(2 * time.Hour)
	if err := store.ReplaceGuildProfileTerms(ctx, guild, []TermScore{replacement}); err != nil {
		t.Fatalf("ReplaceGuildProfileTerms() unexpected error: %v", err)
	}
	terms, err = store.GetGuildProfileTerms(ctx, guild)
	if err != nil {
		t.Fatalf("GetGuildProfileTerms() unexpected error: %v", err)
	}
	if len(terms) != 1 || terms[0].Term != "cloud" {
		t.Fatalf("GetGuildProfileTerms() after replace = %+v, want only cloud", terms)
	}
	if err := store.ReplaceGuildProfileTerms(ctx, guild, []TermScore{
		testTermScore("ok"), {Term: "malo", Weight: "ultra", Policy: TermPolicyNormal, Source: TermSourceLLM},
	}); err == nil {
		t.Fatal("ReplaceGuildProfileTerms(invalid) error = nil, want an error")
	}
	terms, err = store.GetGuildProfileTerms(ctx, guild)
	if err != nil {
		t.Fatalf("GetGuildProfileTerms() unexpected error: %v", err)
	}
	if len(terms) != 1 || terms[0].Term != "cloud" {
		t.Fatalf("failed replace must not modify rows, got %+v", terms)
	}

	removed, err := store.DeleteGuildProfileTerm(ctx, guild, "CLOUD")
	if err != nil || !removed {
		t.Fatalf("DeleteGuildProfileTerm() = %v, %v, want true, nil", removed, err)
	}
	removed, err = store.DeleteGuildProfileTerm(ctx, guild, "cloud")
	if err != nil || removed {
		t.Fatalf("DeleteGuildProfileTerm() again = %v, %v, want false, nil", removed, err)
	}
}

func TestDailyUsageCounters(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	count, err := store.IncrementDailyUsage(ctx, "2026-12-26", UsageScopeKeywordProfiler, 1)
	if err != nil || count != 1 {
		t.Fatalf("IncrementDailyUsage() = %d, %v, want 1, nil", count, err)
	}
	count, err = store.IncrementDailyUsage(ctx, "2026-12-26", UsageScopeKeywordProfiler, 2)
	if err != nil || count != 3 {
		t.Fatalf("IncrementDailyUsage() = %d, %v, want 3, nil", count, err)
	}
	stored, err := store.GetDailyUsage(ctx, "2026-12-26", UsageScopeKeywordProfiler)
	if err != nil || stored != 3 {
		t.Fatalf("GetDailyUsage() = %d, %v, want 3, nil", stored, err)
	}

	// Scopes and days are independent.
	if count, err := store.IncrementDailyUsage(
		ctx, "2026-12-26", GuildProfilerUsageScope(guild), 5,
	); err != nil || count != 5 {
		t.Fatalf("IncrementDailyUsage(guild scope) = %d, %v, want 5, nil", count, err)
	}
	if count, err := store.IncrementDailyUsage(ctx, "2026-12-27", UsageScopeKeywordProfiler, 1); err != nil || count != 1 {
		t.Fatalf("IncrementDailyUsage(next day) = %d, %v, want 1, nil", count, err)
	}
	stored, err = store.GetDailyUsage(ctx, "2026-12-25", UsageScopeRelevanceJudge)
	if err != nil || stored != 0 {
		t.Fatalf("GetDailyUsage(missing) = %d, %v, want 0, nil", stored, err)
	}

	if GuildProfilerUsageScope(42) != "guild:42:profiler" {
		t.Fatalf("GuildProfilerUsageScope(42) = %q, want guild:42:profiler", GuildProfilerUsageScope(42))
	}
	if _, err := store.IncrementDailyUsage(ctx, "26-12-2026", UsageScopeKeywordProfiler, 1); err == nil {
		t.Fatal("IncrementDailyUsage(invalid day) error = nil, want an error")
	}
	if _, err := store.IncrementDailyUsage(ctx, "2026-12-26", "  ", 1); err == nil {
		t.Fatal("IncrementDailyUsage(empty scope) error = nil, want an error")
	}
	if _, err := store.IncrementDailyUsage(ctx, "2026-12-26", UsageScopeKeywordProfiler, 0); err == nil {
		t.Fatal("IncrementDailyUsage(zero delta) error = nil, want an error")
	}
	if _, err := store.GetDailyUsage(ctx, "nope", UsageScopeKeywordProfiler); err == nil {
		t.Fatal("GetDailyUsage(invalid day) error = nil, want an error")
	}
}

func TestDailyLLMTokenUsageAggregatesGlobalAndGuild(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	usage := LLMTokenUsage{
		PromptTokens:     100,
		CompletionTokens: 25,
		TotalTokens:      125,
		Reported:         true,
	}
	for _, guildID := range []int64{42, 42, 84} {
		if err := st.RecordDailyLLMTokenUsage(
			ctx, "2026-12-26", guildID, LLMUsageFeatureRelevanceJudge,
			"CLAUDE", "claude-3-5-sonnet", usage,
		); err != nil {
			t.Fatalf("RecordDailyLLMTokenUsage(guild %d): %v", guildID, err)
		}
	}
	if err := st.RecordDailyLLMTokenUsage(
		ctx, "2026-12-26", 42, LLMUsageFeatureKeywordProfiler,
		"GEMINI", "gemini-1.5-pro", LLMTokenUsage{},
	); err != nil {
		t.Fatalf("RecordDailyLLMTokenUsage(unreported): %v", err)
	}

	global, err := st.ListDailyLLMTokenUsage(ctx, "2026-12-26", 0)
	if err != nil {
		t.Fatalf("ListDailyLLMTokenUsage(global): %v", err)
	}
	if len(global) != 2 {
		t.Fatalf("global entries = %d, want 2", len(global))
	}
	if global[0].Feature != LLMUsageFeatureKeywordProfiler ||
		global[0].Requests != 1 || global[0].ReportedRequests != 0 ||
		global[0].TotalTokens != 0 {
		t.Errorf("unreported global usage = %+v", global[0])
	}
	judgeGlobal := global[1]
	if judgeGlobal.Feature != LLMUsageFeatureRelevanceJudge ||
		judgeGlobal.GuildID != 0 || judgeGlobal.Requests != 3 ||
		judgeGlobal.ReportedRequests != 3 || judgeGlobal.PromptTokens != 300 ||
		judgeGlobal.CompletionTokens != 75 || judgeGlobal.TotalTokens != 375 {
		t.Errorf("reported global usage = %+v", judgeGlobal)
	}

	guild, err := st.ListDailyLLMTokenUsage(ctx, "2026-12-26", 42)
	if err != nil {
		t.Fatalf("ListDailyLLMTokenUsage(guild): %v", err)
	}
	if len(guild) != 2 {
		t.Fatalf("guild entries = %d, want 2", len(guild))
	}
	if guild[1].GuildID != 42 || guild[1].Requests != 2 ||
		guild[1].PromptTokens != 200 || guild[1].TotalTokens != 250 {
		t.Errorf("guild reported usage = %+v", guild[1])
	}
	nextDay, err := st.ListDailyLLMTokenUsage(ctx, "2026-12-27", 0)
	if err != nil {
		t.Fatalf("ListDailyLLMTokenUsage(next day): %v", err)
	}
	if len(nextDay) != 0 {
		t.Fatalf("next-day usage = %+v, want empty", nextDay)
	}
}

func TestRelevanceJudgeCache(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	store.now = fixedClock(now)

	verdict, err := store.GetRelevanceCache(ctx, "job-1", "keys-1")
	if err != nil {
		t.Fatalf("GetRelevanceCache() unexpected error: %v", err)
	}
	if verdict != nil {
		t.Fatalf("GetRelevanceCache() = %+v, want nil when not cached", verdict)
	}

	want := RelevanceVerdict{
		JobHash:      "job-1",
		KeywordsHash: "keys-1",
		Relevant:     true,
		Confidence:   0.82,
		Reason:       "coincidencia clara en titulo",
		Provider:     "claude-3-opus",
		CreatedAt:    now,
	}
	if err := store.PutRelevanceCache(ctx, want); err != nil {
		t.Fatalf("PutRelevanceCache() unexpected error: %v", err)
	}
	stored, err := store.GetRelevanceCache(ctx, "job-1", "keys-1")
	if err != nil {
		t.Fatalf("GetRelevanceCache() unexpected error: %v", err)
	}
	if !equalVerdict(*stored, want) {
		t.Fatalf("GetRelevanceCache() = %+v, want %+v", *stored, want)
	}

	// A different keyword set is a different cache key.
	if stored, err := store.GetRelevanceCache(ctx, "job-1", "keys-2"); err != nil || stored != nil {
		t.Fatalf("GetRelevanceCache(other keywords hash) = %+v, %v, want nil, nil", stored, err)
	}

	// Overwrite refreshes the verdict and the timestamp.
	refreshed := RelevanceVerdict{
		JobHash:      "job-1",
		KeywordsHash: "keys-1",
		Relevant:     false,
		Confidence:   0.4,
		Reason:       "boilerplate",
		Provider:     "gemini-1.5-pro",
		CreatedAt:    now.Add(time.Hour),
	}
	if err := store.PutRelevanceCache(ctx, refreshed); err != nil {
		t.Fatalf("PutRelevanceCache() overwrite unexpected error: %v", err)
	}
	stored, err = store.GetRelevanceCache(ctx, "job-1", "keys-1")
	if err != nil {
		t.Fatalf("GetRelevanceCache() after overwrite unexpected error: %v", err)
	}
	if !equalVerdict(*stored, refreshed) {
		t.Fatalf("GetRelevanceCache() after overwrite = %+v, want %+v", *stored, refreshed)
	}

	if stored, err := store.GetRelevanceCache(ctx, "", "keys-1"); err != nil || stored != nil {
		t.Fatalf("GetRelevanceCache(empty hash) = %+v, %v, want nil, nil", stored, err)
	}
	if err := store.PutRelevanceCache(ctx, RelevanceVerdict{
		JobHash: "job-2", KeywordsHash: "keys-2", Confidence: 1.5,
	}); err == nil {
		t.Fatal("PutRelevanceCache(confidence > 1) error = nil, want an error")
	}
	if err := store.PutRelevanceCache(ctx, RelevanceVerdict{
		JobHash: "", KeywordsHash: "keys-2",
	}); err == nil {
		t.Fatal("PutRelevanceCache(empty job hash) error = nil, want an error")
	}
}

func TestRelevanceCachePurgeByAge(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	store.now = fixedClock(now)

	old := RelevanceVerdict{
		JobHash:      "old-job",
		KeywordsHash: "keys-1",
		Relevant:     true,
		CreatedAt:    now.Add(-8 * 24 * time.Hour),
	}
	fresh := RelevanceVerdict{
		JobHash:      "fresh-job",
		KeywordsHash: "keys-1",
		Relevant:     false,
		CreatedAt:    now.Add(-90 * time.Minute),
	}
	if err := store.PutRelevanceCache(ctx, old); err != nil {
		t.Fatalf("PutRelevanceCache() unexpected error: %v", err)
	}
	if err := store.PutRelevanceCache(ctx, fresh); err != nil {
		t.Fatalf("PutRelevanceCache() unexpected error: %v", err)
	}

	// Default retention (7 days) removes only the stale entry.
	removed, err := store.CleanupRelevanceCache(ctx)
	if err != nil || removed != 1 {
		t.Fatalf("CleanupRelevanceCache() = %d, %v, want 1, nil", removed, err)
	}
	stored, err := store.GetRelevanceCache(ctx, "old-job", "keys-1")
	if err != nil {
		t.Fatalf("GetRelevanceCache() unexpected error: %v", err)
	}
	if stored != nil {
		t.Fatalf("GetRelevanceCache(old) = %+v, want purged", stored)
	}
	stored, err = store.GetRelevanceCache(ctx, "fresh-job", "keys-1")
	if err != nil {
		t.Fatalf("GetRelevanceCache() unexpected error: %v", err)
	}
	if stored == nil {
		t.Fatal("GetRelevanceCache(fresh) = nil, want the fresh entry kept")
	}

	// An explicit window can purge everything older than the given hours.
	removed, err = store.CleanupRelevanceCache(ctx, 1.0)
	if err != nil || removed != 1 {
		t.Fatalf("CleanupRelevanceCache(1h) = %d, %v, want 1, nil", removed, err)
	}
	if _, err := store.CleanupRelevanceCache(ctx, 1.0, 2.0); err == nil {
		t.Fatal("CleanupRelevanceCache() with two hours arguments error = nil, want an error")
	}
	if RelevanceCacheRetentionHours != 168 {
		t.Fatalf("RelevanceCacheRetentionHours = %v, want 168", RelevanceCacheRetentionHours)
	}
}

func TestRelevanceRowsCascadeOnGuildDelete(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	store.now = fixedClock(now)

	if err := store.MarkGuildProfileDirty(ctx, guild, "hash-a", now.Add(time.Hour)); err != nil {
		t.Fatalf("MarkGuildProfileDirty() unexpected error: %v", err)
	}
	term := testTermScore("backend")
	term.UpdatedAt = now
	if err := store.PutGuildProfileTerm(ctx, guild, term); err != nil {
		t.Fatalf("PutGuildProfileTerm() unexpected error: %v", err)
	}

	if _, err := store.db.ExecContext(ctx,
		"DELETE FROM guild_configs WHERE guild_id = ?", guild,
	); err != nil {
		t.Fatalf("delete guild config: %v", err)
	}

	profile, err := store.GetGuildKeywordProfile(ctx, guild)
	if err != nil {
		t.Fatalf("GetGuildKeywordProfile() unexpected error: %v", err)
	}
	if profile != nil {
		t.Fatalf("profile after guild delete = %+v, want cascade delete", profile)
	}
	terms, err := store.GetGuildProfileTerms(ctx, guild)
	if err != nil {
		t.Fatalf("GetGuildProfileTerms() unexpected error: %v", err)
	}
	if len(terms) != 0 {
		t.Fatalf("terms after guild delete = %+v, want cascade delete", terms)
	}
}
