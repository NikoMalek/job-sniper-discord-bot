package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var memoryStoreSeq atomic.Int64

// newMemoryStore opens a Store on a shared-cache in-memory SQLite database so
// the writer and reader pools see the same data without touching disk.
func newMemoryStore(t *testing.T) *Store {
	t.Helper()
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			return r
		default:
			return '_'
		}
	}, t.Name())
	name += "_" + strconv.FormatInt(memoryStoreSeq.Add(1), 10)
	dsn := "file:" + name +
		"?mode=memory&cache=shared&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"

	writePool, err := openPool(dsn, 1, 1)
	if err != nil {
		t.Fatalf("openPool(writer) unexpected error: %v", err)
	}
	readPool, err := openPool(dsn, ReadPoolSize, ReadPoolSize)
	if err != nil {
		writePool.Close()
		t.Fatalf("openPool(reader) unexpected error: %v", err)
	}
	st := &Store{
		db:  &database{read: readPool, write: writePool},
		now: func() time.Time { return time.Now().UTC() },
	}
	if err := st.Initialize(context.Background()); err != nil {
		st.db.Close()
		t.Fatalf("Initialize(in-memory) unexpected error: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close() unexpected error: %v", err)
		}
	})
	return st
}

func TestMatchingSchemaIsIdempotent(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore(t)

	cv, err := st.SaveUserCV(ctx, UserCV{
		DiscordUserID: 10,
		CVHash:        "cv-hash-1",
		ProfileJSON:   `{"rol":"backend"}`,
		ProfileLine:   "rol:backend|exp:3a|nivel:senior",
		KeywordsJSON:  `{"rol":["backend"],"skills":["go"]}`,
		PromptVersion: "1",
		Pages:         2,
	})
	if err != nil {
		t.Fatalf("SaveUserCV() unexpected error: %v", err)
	}
	if err := st.SaveEvalScore(ctx, "offer-1", "cv-hash-1", "1", 4, "model-x"); err != nil {
		t.Fatalf("SaveEvalScore() unexpected error: %v", err)
	}

	// Re-running the full migration (schema + matching tables) must not fail
	// nor lose existing rows.
	if err := st.Initialize(ctx); err != nil {
		t.Fatalf("second Initialize() unexpected error: %v", err)
	}

	for _, table := range []string{
		"user_cv", "guild_cv", "guild_plan", "eval_cache", "alerts_sent",
		"usage_log", "provider_state", "daily_counters", "byok_key",
	} {
		var name string
		err := st.db.QueryRowContext(ctx,
			"SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?", table,
		).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			t.Errorf("table %s is missing after migration", table)
			continue
		}
		if err != nil {
			t.Fatalf("lookup table %s: %v", table, err)
		}
	}

	stored, err := st.GetUserCV(ctx, 10)
	if err != nil {
		t.Fatalf("GetUserCV() after re-init unexpected error: %v", err)
	}
	if stored == nil || stored.CVID != cv.CVID {
		t.Fatalf("GetUserCV() after re-init = %+v, want cv_id %q", stored, cv.CVID)
	}
	score, err := st.GetEvalScore(ctx, "offer-1", "cv-hash-1", "1")
	if err != nil {
		t.Fatalf("GetEvalScore() after re-init unexpected error: %v", err)
	}
	if score == nil || score.Score != 4 {
		t.Fatalf("GetEvalScore() after re-init = %+v, want score 4", score)
	}
}

func TestUserCVUpsertKeepsIDAndCounter(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore(t)
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return base }

	first, err := st.SaveUserCV(ctx, UserCV{
		DiscordUserID: 42,
		CVHash:        "hash-old",
		ProfileJSON:   `{"rol":"qa"}`,
		ProfileLine:   "rol:qa|skills:testing",
		KeywordsJSON:  `{"rol":["qa"],"skills":["testing"]}`,
		PromptVersion: "1",
		Pages:         1,
	})
	if err != nil {
		t.Fatalf("SaveUserCV() unexpected error: %v", err)
	}
	if first.CVID == "" {
		t.Fatal("SaveUserCV() generated an empty cv_id")
	}

	if _, err := st.IncrementCVUploads(ctx, 42, "2026-12-20", 3); err != nil {
		t.Fatalf("IncrementCVUploads() unexpected error: %v", err)
	}

	st.now = func() time.Time { return base.Add(2 * time.Hour) }
	second, err := st.SaveUserCV(ctx, UserCV{
		DiscordUserID: 42,
		CVHash:        "hash-new",
		ProfileJSON:   `{"rol":"sre"}`,
		ProfileLine:   "rol:sre|skills:linux",
		KeywordsJSON:  `{"rol":["sre"],"skills":["linux"]}`,
		PromptVersion: "1",
		Pages:         2,
	})
	if err != nil {
		t.Fatalf("SaveUserCV(update) unexpected error: %v", err)
	}
	if second.CVID != first.CVID {
		t.Errorf("cv_id changed on update = %q, want %q", second.CVID, first.CVID)
	}
	if second.CVHash != "hash-new" || second.ProfileLine != "rol:sre|skills:linux" {
		t.Errorf("updated CV = %+v, want new hash and profile", second)
	}
	if !second.CreatedAt.Equal(first.CreatedAt) {
		t.Errorf("CreatedAt = %v, want %v", second.CreatedAt, first.CreatedAt)
	}
	if !second.UpdatedAt.Equal(base.Add(2 * time.Hour)) {
		t.Errorf("UpdatedAt = %v, want %v", second.UpdatedAt, base.Add(2*time.Hour))
	}
	if second.UploadsToday != 1 || second.UploadsDay != "2026-12-20" {
		t.Errorf("upload counter = (%q, %d), want (2026-12-20, 1)",
			second.UploadsDay, second.UploadsToday)
	}

	var rows int
	if err := st.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM user_cv WHERE discord_user_id = 42",
	).Scan(&rows); err != nil {
		t.Fatalf("count user_cv: %v", err)
	}
	if rows != 1 {
		t.Errorf("user_cv rows = %d, want 1", rows)
	}

	missing, err := st.GetUserCV(ctx, 999)
	if err != nil {
		t.Fatalf("GetUserCV(unknown) unexpected error: %v", err)
	}
	if missing != nil {
		t.Errorf("GetUserCV(unknown) = %+v, want nil", missing)
	}

	deleted, err := st.DeleteUserCV(ctx, 42)
	if err != nil || !deleted {
		t.Fatalf("DeleteUserCV() = %v, %v, want true, nil", deleted, err)
	}
	after, err := st.GetUserCV(ctx, 42)
	if err != nil || after != nil {
		t.Fatalf("GetUserCV() after delete = %+v, %v, want nil, nil", after, err)
	}
}

func TestCVUploadCounterLimitsAndResetsByDay(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore(t)

	if _, err := st.IncrementCVUploads(ctx, 7, "2026-12-20", 3); !errors.Is(err, ErrNoUserCV) {
		t.Fatalf("IncrementCVUploads(no cv) error = %v, want ErrNoUserCV", err)
	}

	if _, err := st.SaveUserCV(ctx, UserCV{
		DiscordUserID: 7,
		CVHash:        "hash-7",
		ProfileLine:   "rol:dev|skills:go",
		PromptVersion: "1",
	}); err != nil {
		t.Fatalf("SaveUserCV() unexpected error: %v", err)
	}

	for want := 1; want <= 3; want++ {
		got, err := st.IncrementCVUploads(ctx, 7, "2026-12-20", 3)
		if err != nil {
			t.Fatalf("IncrementCVUploads() call %d unexpected error: %v", want, err)
		}
		if got != want {
			t.Errorf("IncrementCVUploads() = %d, want %d", got, want)
		}
	}
	got, err := st.IncrementCVUploads(ctx, 7, "2026-12-20", 3)
	if !errors.Is(err, ErrCVUploadLimit) {
		t.Fatalf("IncrementCVUploads() over limit error = %v, want ErrCVUploadLimit", err)
	}
	if got != 3 {
		t.Errorf("IncrementCVUploads() over limit count = %d, want 3", got)
	}

	today, err := st.GetCVUploadsToday(ctx, 7, "2026-12-20")
	if err != nil || today != 3 {
		t.Fatalf("GetCVUploadsToday() = %d, %v, want 3, nil", today, err)
	}

	nextDay, err := st.IncrementCVUploads(ctx, 7, "2026-12-21", 3)
	if err != nil || nextDay != 1 {
		t.Fatalf("IncrementCVUploads(next day) = %d, %v, want 1, nil", nextDay, err)
	}
	stale, err := st.GetCVUploadsToday(ctx, 7, "2026-12-20")
	if err != nil || stale != 0 {
		t.Fatalf("GetCVUploadsToday(old day) = %d, %v, want 0, nil", stale, err)
	}

	if _, err := st.IncrementCVUploads(ctx, 7, "2026-12-22", 0); err != nil {
		t.Fatalf("IncrementCVUploads(unlimited) unexpected error: %v", err)
	}
}

func TestEvalScoreCacheAndCleanup(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore(t)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	st.now = func() time.Time { return base }

	if err := st.SaveEvalScore(ctx, "offer-a", "cv-a", "1", 4, "model-one"); err != nil {
		t.Fatalf("SaveEvalScore() unexpected error: %v", err)
	}
	entry, err := st.GetEvalScore(ctx, "offer-a", "cv-a", "1")
	if err != nil {
		t.Fatalf("GetEvalScore() unexpected error: %v", err)
	}
	if entry == nil || entry.Score != 4 || entry.Model != "model-one" {
		t.Fatalf("GetEvalScore() = %+v, want score 4 / model-one", entry)
	}
	if !entry.CreatedAt.Equal(base) {
		t.Errorf("CreatedAt = %v, want %v", entry.CreatedAt, base)
	}

	// Same key overwrites the score; other prompt versions stay independent.
	if err := st.SaveEvalScore(ctx, "offer-a", "cv-a", "1", 2, "model-two"); err != nil {
		t.Fatalf("SaveEvalScore(overwrite) unexpected error: %v", err)
	}
	entry, err = st.GetEvalScore(ctx, "offer-a", "cv-a", "1")
	if err != nil {
		t.Fatalf("GetEvalScore(overwrite) unexpected error: %v", err)
	}
	if entry == nil || entry.Score != 2 || entry.Model != "model-two" {
		t.Fatalf("GetEvalScore(overwrite) = %+v, want score 2 / model-two", entry)
	}
	other, err := st.GetEvalScore(ctx, "offer-a", "cv-a", "2")
	if err != nil || other != nil {
		t.Fatalf("GetEvalScore(other version) = %+v, %v, want nil, nil", other, err)
	}

	if _, err := st.CleanupEvalCache(ctx, 0); err == nil {
		t.Fatal("CleanupEvalCache(0) error = nil, want an error")
	}

	st.now = func() time.Time { return base.Add(73 * time.Hour) }
	if err := st.SaveEvalScore(ctx, "offer-b", "cv-b", "1", 5, "model-one"); err != nil {
		t.Fatalf("SaveEvalScore(fresh) unexpected error: %v", err)
	}
	removed, err := st.CleanupEvalCache(ctx, 72)
	if err != nil {
		t.Fatalf("CleanupEvalCache() unexpected error: %v", err)
	}
	if removed != 1 {
		t.Errorf("CleanupEvalCache() removed = %d, want 1", removed)
	}
	expired, err := st.GetEvalScore(ctx, "offer-a", "cv-a", "1")
	if err != nil || expired != nil {
		t.Fatalf("GetEvalScore(expired) = %+v, %v, want nil, nil", expired, err)
	}
	fresh, err := st.GetEvalScore(ctx, "offer-b", "cv-b", "1")
	if err != nil || fresh == nil {
		t.Fatalf("GetEvalScore(fresh) = %+v, %v, want present", fresh, err)
	}
}

func TestDailyCounters(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore(t)
	const day = "2026-12-20"

	first, err := st.IncrementDailyOffers(ctx, guild, day)
	if err != nil || first != 1 {
		t.Fatalf("IncrementDailyOffers() = %d, %v, want 1, nil", first, err)
	}
	second, err := st.IncrementDailyOffers(ctx, guild, day)
	if err != nil || second != 2 {
		t.Fatalf("IncrementDailyOffers() = %d, %v, want 2, nil", second, err)
	}
	count, err := st.DailyOffers(ctx, guild, day)
	if err != nil || count != 2 {
		t.Fatalf("DailyOffers() = %d, %v, want 2, nil", count, err)
	}

	other, err := st.IncrementDailyOffers(ctx, otherGuild, day)
	if err != nil || other != 1 {
		t.Fatalf("IncrementDailyOffers(other guild) = %d, %v, want 1, nil", other, err)
	}
	nextDay, err := st.IncrementDailyOffers(ctx, guild, "2026-12-21")
	if err != nil || nextDay != 1 {
		t.Fatalf("IncrementDailyOffers(next day) = %d, %v, want 1, nil", nextDay, err)
	}
	oldDay, err := st.DailyOffers(ctx, guild, day)
	if err != nil || oldDay != 2 {
		t.Fatalf("DailyOffers(old day) = %d, %v, want 2, nil", oldDay, err)
	}
	unknown, err := st.DailyOffers(ctx, 999, day)
	if err != nil || unknown != 0 {
		t.Fatalf("DailyOffers(unknown guild) = %d, %v, want 0, nil", unknown, err)
	}
}

func TestSantiagoDay(t *testing.T) {
	cases := []struct {
		name string
		utc  time.Time
		want string
	}{
		{
			name: "summer midnight boundary",
			utc:  time.Date(2026, 1, 15, 2, 30, 0, 0, time.UTC),
			want: "2026-01-14",
		},
		{
			name: "winter midnight boundary",
			utc:  time.Date(2026, 6, 15, 3, 30, 0, 0, time.UTC),
			want: "2026-06-14",
		},
		{
			name: "midday",
			utc:  time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC),
			want: "2026-12-20",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SantiagoDay(tc.utc); got != tc.want {
				t.Errorf("SantiagoDay(%v) = %q, want %q", tc.utc, got, tc.want)
			}
		})
	}
}

func TestMonthlyCostByGuild(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore(t)
	const (
		guildA = int64(1)
		guildB = int64(2)
	)
	guildAID := guildA

	entries := []UsageEntry{
		{
			TS:   time.Date(2025, 12, 15, 12, 0, 0, 0, time.UTC),
			Kind: "eval", Provider: "gemini_free", GuildID: &guildAID,
			TokensIn: 100, TokensCachedIn: 20, TokensOut: 10,
			CostUSD: 0.01, OK: true, LatencyMS: 800,
		},
		{
			TS:   time.Date(2025, 12, 16, 12, 0, 0, 0, time.UTC),
			Kind: "eval", Provider: "gemini_free", GuildID: ptrInt64(guildB),
			TokensIn: 50, CostUSD: 0.02, OK: true,
		},
		{
			// 2026-01-01T02:00Z is still 2025-12-31 23:00 in America/Santiago.
			TS:   time.Date(2026, 1, 1, 2, 0, 0, 0, time.UTC),
			Kind: "eval", Provider: "haiku", GuildID: &guildAID,
			TokensIn: 70, TokensOut: 5, CostUSD: 0.03, OK: false,
		},
		{
			TS:   time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC),
			Kind: "eval", Provider: "gemini_free", GuildID: ptrInt64(guildA),
			TokensIn: 200, CostUSD: 0.10, OK: true,
		},
		{
			TS:   time.Date(2026, 1, 11, 12, 0, 0, 0, time.UTC),
			Kind: "eval", Provider: "haiku", GuildID: ptrInt64(guildB),
			TokensIn: 300, CostUSD: 0.20, OK: true,
		},
		{
			TS:   time.Date(2026, 1, 12, 12, 0, 0, 0, time.UTC),
			Kind: "eval", Provider: "haiku", GuildID: nil,
			TokensIn: 40, CostUSD: 0.05, OK: true,
		},
	}
	for _, entry := range entries {
		if err := st.RecordUsage(ctx, entry); err != nil {
			t.Fatalf("RecordUsage(%+v) unexpected error: %v", entry, err)
		}
	}

	janA, err := st.MonthlyCostByGuild(ctx, guildA, "2026-01")
	if err != nil {
		t.Fatalf("MonthlyCostByGuild(A, Jan) unexpected error: %v", err)
	}
	assertFloat(t, "guild A Jan cost", janA, 0.10)

	janB, err := st.MonthlyCostByGuild(ctx, guildB, "2026-01")
	if err != nil {
		t.Fatalf("MonthlyCostByGuild(B, Jan) unexpected error: %v", err)
	}
	assertFloat(t, "guild B Jan cost", janB, 0.20)

	janTotal, err := st.MonthlyCostTotal(ctx, "2026-01")
	if err != nil {
		t.Fatalf("MonthlyCostTotal(Jan) unexpected error: %v", err)
	}
	assertFloat(t, "total Jan cost", janTotal, 0.35)

	decA, err := st.MonthlyCostByGuild(ctx, guildA, "2025-12")
	if err != nil {
		t.Fatalf("MonthlyCostByGuild(A, Dec) unexpected error: %v", err)
	}
	assertFloat(t, "guild A Dec cost", decA, 0.04)

	febA, err := st.MonthlyCostByGuild(ctx, guildA, "2026-02")
	if err != nil {
		t.Fatalf("MonthlyCostByGuild(A, Feb) unexpected error: %v", err)
	}
	assertFloat(t, "guild A Feb cost", febA, 0)

	summary, err := st.MonthlyUsage(ctx, &guildAID, "2026-01")
	if err != nil {
		t.Fatalf("MonthlyUsage(A, Jan) unexpected error: %v", err)
	}
	if summary.Calls != 1 || summary.TokensIn != 200 {
		t.Errorf("MonthlyUsage(A, Jan) = %+v, want 1 call and 200 input tokens", summary)
	}

	if _, err := st.MonthlyCostByGuild(ctx, guildA, "invalid"); err == nil {
		t.Error("MonthlyCostByGuild(invalid month) error = nil, want an error")
	}
}

func TestGuildCVLifecycleAndLimits(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore(t)

	saveCV := func(t *testing.T, userID int64, hash, line string) *UserCV {
		t.Helper()
		cv, err := st.SaveUserCV(ctx, UserCV{
			DiscordUserID: userID,
			CVHash:        hash,
			ProfileJSON:   `{}`,
			ProfileLine:   line,
			KeywordsJSON:  `{"rol":["dev"],"skills":["go"]}`,
			PromptVersion: "1",
		})
		if err != nil {
			t.Fatalf("SaveUserCV(%d) unexpected error: %v", userID, err)
		}
		return cv
	}
	first := saveCV(t, 100, "hash-100", "rol:dev|skills:go")
	saveCV(t, 200, "hash-200", "rol:qa|skills:testing")

	link, err := st.ActivateGuildCV(ctx, guild, 100, 1, 0)
	if err != nil {
		t.Fatalf("ActivateGuildCV() unexpected error: %v", err)
	}
	if link.MinMatch != DefaultMinMatch {
		t.Errorf("default MinMatch = %d, want %d", link.MinMatch, DefaultMinMatch)
	}

	if _, err := st.ActivateGuildCV(ctx, guild, 200, 1, 0); !errors.Is(err, ErrLimitReached) {
		t.Fatalf("ActivateGuildCV(over max_cvs) error = %v, want ErrLimitReached", err)
	}
	if _, err := st.ActivateGuildCV(ctx, otherGuild, 200, 1, 3); err != nil {
		t.Fatalf("ActivateGuildCV(other guild) unexpected error: %v", err)
	}

	active, err := st.ListGuildCVs(ctx, guild, true)
	if err != nil {
		t.Fatalf("ListGuildCVs() unexpected error: %v", err)
	}
	if len(active) != 1 || active[0].CVID != first.CVID || active[0].ProfileLine != "rol:dev|skills:go" {
		t.Fatalf("ListGuildCVs(active) = %+v, want the first CV profile", active)
	}

	if changed, err := st.SetGuildCVMinMatch(ctx, guild, 100, 5); err != nil || !changed {
		t.Fatalf("SetGuildCVMinMatch(5) = %v, %v, want true, nil", changed, err)
	}
	if _, err := st.SetGuildCVMinMatch(ctx, guild, 100, 6); err == nil {
		t.Error("SetGuildCVMinMatch(6) error = nil, want validation error")
	}
	if changed, err := st.SetGuildCVMinMatch(ctx, guild, 999, 3); err != nil || changed {
		t.Fatalf("SetGuildCVMinMatch(unknown) = %v, %v, want false, nil", changed, err)
	}

	all, err := st.ListGuildCVs(ctx, guild, false)
	if err != nil {
		t.Fatalf("ListGuildCVs(all) unexpected error: %v", err)
	}
	if len(all) != 1 || all[0].MinMatch != 5 {
		t.Fatalf("ListGuildCVs(all) = %+v, want min_match 5", all)
	}

	if changed, err := st.DeactivateGuildCV(ctx, guild, 100); err != nil || !changed {
		t.Fatalf("DeactivateGuildCV() = %v, %v, want true, nil", changed, err)
	}
	if changed, err := st.DeactivateGuildCV(ctx, guild, 100); err != nil || changed {
		t.Fatalf("DeactivateGuildCV(already inactive) = %v, %v, want false, nil", changed, err)
	}
	if count, err := st.CountActiveGuildCVs(ctx, guild); err != nil || count != 0 {
		t.Fatalf("CountActiveGuildCVs() = %d, %v, want 0, nil", count, err)
	}

	if _, err := st.ActivateGuildCV(ctx, guild, 200, 1, 0); err != nil {
		t.Fatalf("ActivateGuildCV(freed slot) unexpected error: %v", err)
	}
	all, err = st.ListGuildCVs(ctx, guild, false)
	if err != nil {
		t.Fatalf("ListGuildCVs(all) unexpected error: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("ListGuildCVs(all) = %d entries, want 2", len(all))
	}

	// Deleting the CV cascades its guild links.
	if _, err := st.DeleteUserCV(ctx, 100); err != nil {
		t.Fatalf("DeleteUserCV() unexpected error: %v", err)
	}
	all, err = st.ListGuildCVs(ctx, guild, false)
	if err != nil {
		t.Fatalf("ListGuildCVs(after delete) unexpected error: %v", err)
	}
	if len(all) != 1 || all[0].DiscordUserID != 200 {
		t.Fatalf("ListGuildCVs(after delete) = %+v, want only user 200", all)
	}
}

func TestAlertsSentDedupAndCascade(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore(t)

	cv, err := st.SaveUserCV(ctx, UserCV{
		DiscordUserID: 55,
		CVHash:        "hash-55",
		ProfileLine:   "rol:dev|skills:go",
		PromptVersion: "1",
	})
	if err != nil {
		t.Fatalf("SaveUserCV() unexpected error: %v", err)
	}

	if _, err := st.MarkAlertSent(ctx, guild, cv.CVID, "offer-1", 0); err == nil {
		t.Fatal("MarkAlertSent(score 0) error = nil, want validation error")
	}
	fresh, err := st.MarkAlertSent(ctx, guild, cv.CVID, "offer-1", 4)
	if err != nil || !fresh {
		t.Fatalf("MarkAlertSent() = %v, %v, want true, nil", fresh, err)
	}
	again, err := st.MarkAlertSent(ctx, guild, cv.CVID, "offer-1", 4)
	if err != nil || again {
		t.Fatalf("MarkAlertSent(duplicate) = %v, %v, want false, nil", again, err)
	}
	sent, err := st.WasAlertSent(ctx, guild, cv.CVID, "offer-1")
	if err != nil || !sent {
		t.Fatalf("WasAlertSent() = %v, %v, want true, nil", sent, err)
	}
	otherOffer, err := st.WasAlertSent(ctx, guild, cv.CVID, "offer-2")
	if err != nil || otherOffer {
		t.Fatalf("WasAlertSent(other offer) = %v, %v, want false, nil", otherOffer, err)
	}

	if _, err := st.DeleteUserCV(ctx, 55); err != nil {
		t.Fatalf("DeleteUserCV() unexpected error: %v", err)
	}
	sent, err = st.WasAlertSent(ctx, guild, cv.CVID, "offer-1")
	if err != nil || sent {
		t.Fatalf("WasAlertSent(after delete) = %v, %v, want false, nil", sent, err)
	}
}

func TestGuildPlanStorage(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore(t)

	plan, err := st.GetGuildPlan(ctx, guild)
	if err != nil || plan != nil {
		t.Fatalf("GetGuildPlan(unknown) = %+v, %v, want nil, nil", plan, err)
	}

	if err := st.SaveGuildPlan(ctx, GuildPlan{
		GuildID:          guild,
		Plan:             "pequeno",
		MaxCVs:           5,
		MaxOffersDay:     500,
		MonthlyBudgetUSD: 3,
	}); err != nil {
		t.Fatalf("SaveGuildPlan() unexpected error: %v", err)
	}
	plan, err = st.GetGuildPlan(ctx, guild)
	if err != nil || plan == nil {
		t.Fatalf("GetGuildPlan() = %+v, %v, want row", plan, err)
	}
	if plan.Mode != PlanModeAI {
		t.Errorf("default Mode = %q, want %q", plan.Mode, PlanModeAI)
	}
	if plan.Plan != "pequeno" || plan.MaxCVs != 5 || plan.MaxOffersDay != 500 ||
		plan.MonthlyBudgetUSD != 3 {
		t.Errorf("GetGuildPlan() = %+v, want stored plan values", plan)
	}

	if err := st.SetGuildMode(ctx, guild, PlanModeKeywordsOnly); err != nil {
		t.Fatalf("SetGuildMode() unexpected error: %v", err)
	}
	plan, err = st.GetGuildPlan(ctx, guild)
	if err != nil || plan.Mode != PlanModeKeywordsOnly {
		t.Fatalf("GetGuildPlan(after mode change) = %+v, %v", plan, err)
	}
	if err := st.SetGuildMode(ctx, guild, "unknown"); err == nil {
		t.Error("SetGuildMode(unknown) error = nil, want validation error")
	}

	if err := st.SaveGuildPlan(ctx, GuildPlan{
		GuildID: guild, Plan: "medio", MaxCVs: -1,
	}); err == nil {
		t.Error("SaveGuildPlan(negative max_cvs) error = nil, want validation error")
	}
}

func TestProviderStateCooldown(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore(t)

	state, err := st.GetProviderState(ctx, "gemini_free")
	if err != nil || state != nil {
		t.Fatalf("GetProviderState(unknown) = %+v, %v, want nil, nil", state, err)
	}

	until := time.Date(2026, 12, 20, 18, 0, 0, 0, time.UTC)
	if err := st.RecordProviderFailure(ctx, "gemini_free", until, "401 unauthorized"); err != nil {
		t.Fatalf("RecordProviderFailure() unexpected error: %v", err)
	}
	later := until.Add(24 * time.Hour)
	if err := st.RecordProviderFailure(ctx, "gemini_free", later, "429 rate limited"); err != nil {
		t.Fatalf("RecordProviderFailure(second) unexpected error: %v", err)
	}

	state, err = st.GetProviderState(ctx, "gemini_free")
	if err != nil || state == nil {
		t.Fatalf("GetProviderState() = %+v, %v, want row", state, err)
	}
	if state.FailCount != 2 {
		t.Errorf("FailCount = %d, want 2", state.FailCount)
	}
	if state.CooldownUntil == nil || !state.CooldownUntil.Equal(later) {
		t.Errorf("CooldownUntil = %v, want %v", state.CooldownUntil, later)
	}
	if state.LastError != "429 rate limited" {
		t.Errorf("LastError = %q, want latest error", state.LastError)
	}

	if err := st.ClearProviderFailure(ctx, "gemini_free"); err != nil {
		t.Fatalf("ClearProviderFailure() unexpected error: %v", err)
	}
	state, err = st.GetProviderState(ctx, "gemini_free")
	if err != nil || state == nil {
		t.Fatalf("GetProviderState(after clear) = %+v, %v, want row", state, err)
	}
	if state.FailCount != 0 || state.CooldownUntil != nil || state.LastError != "" {
		t.Errorf("state after clear = %+v, want reset state", state)
	}
}

func TestBYOKKeyLifecycle(t *testing.T) {
	ctx := context.Background()
	st := newMemoryStore(t)

	key, err := st.GetBYOKKey(ctx, 300)
	if err != nil || key != nil {
		t.Fatalf("GetBYOKKey(unknown) = %+v, %v, want nil, nil", key, err)
	}

	baseURL := "https://api.deepseek.com"
	entry := BYOKKey{
		DiscordUserID: 300,
		Provider:      BYOKProviderDeepSeek,
		BaseURL:       &baseURL,
		Model:         "deepseek-flash",
		SupportsPDF:   false,
		KeyEnc:        []byte{1, 2, 3, 4},
		Nonce:         []byte{5, 6, 7, 8, 9, 10, 11, 12},
	}
	if err := st.SaveBYOKKey(ctx, entry); err != nil {
		t.Fatalf("SaveBYOKKey() unexpected error: %v", err)
	}
	stored, err := st.GetBYOKKey(ctx, 300)
	if err != nil || stored == nil {
		t.Fatalf("GetBYOKKey() = %+v, %v, want row", stored, err)
	}
	if stored.Provider != BYOKProviderDeepSeek || stored.Model != "deepseek-flash" ||
		stored.BaseURL == nil || *stored.BaseURL != baseURL || stored.SupportsPDF {
		t.Errorf("GetBYOKKey() = %+v, want stored preset", stored)
	}
	if string(stored.KeyEnc) != string(entry.KeyEnc) || string(stored.Nonce) != string(entry.Nonce) {
		t.Errorf("ciphertext or nonce changed on roundtrip")
	}
	if stored.CreatedAt.IsZero() {
		t.Error("CreatedAt is zero after save")
	}

	// Preset without base_url and custom provider validation.
	if err := st.SaveBYOKKey(ctx, BYOKKey{
		DiscordUserID: 301,
		Provider:      BYOKProviderGemini,
		Model:         "gemini-3.1-flash-lite",
		SupportsPDF:   true,
		KeyEnc:        []byte{1}, Nonce: []byte{2},
	}); err != nil {
		t.Fatalf("SaveBYOKKey(preset without base_url) unexpected error: %v", err)
	}
	if err := st.SaveBYOKKey(ctx, BYOKKey{
		DiscordUserID: 302,
		Provider:      BYOKProviderCustom,
		Model:         "my-model",
		KeyEnc:        []byte{1}, Nonce: []byte{2},
	}); err == nil {
		t.Error("SaveBYOKKey(custom without base_url) error = nil, want validation error")
	}
	if err := st.SaveBYOKKey(ctx, BYOKKey{
		DiscordUserID: 303,
		Provider:      "unknown",
		Model:         "my-model",
		KeyEnc:        []byte{1}, Nonce: []byte{2},
	}); err == nil {
		t.Error("SaveBYOKKey(unknown provider) error = nil, want validation error")
	}
	if err := st.SaveBYOKKey(ctx, BYOKKey{
		DiscordUserID: 304,
		Provider:      BYOKProviderOpenAI,
		Model:         "gpt-x",
		Nonce:         []byte{2},
	}); err == nil {
		t.Error("SaveBYOKKey(empty key_enc) error = nil, want validation error")
	}

	deleted, err := st.DeleteBYOKKey(ctx, 300)
	if err != nil || !deleted {
		t.Fatalf("DeleteBYOKKey() = %v, %v, want true, nil", deleted, err)
	}
	deleted, err = st.DeleteBYOKKey(ctx, 300)
	if err != nil || deleted {
		t.Fatalf("DeleteBYOKKey(again) = %v, %v, want false, nil", deleted, err)
	}
	key, err = st.GetBYOKKey(ctx, 300)
	if err != nil || key != nil {
		t.Fatalf("GetBYOKKey(after delete) = %+v, %v, want nil, nil", key, err)
	}
}

func ptrInt64(value int64) *int64 {
	return &value
}

func assertFloat(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}
