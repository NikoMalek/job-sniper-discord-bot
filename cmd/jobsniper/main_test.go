package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/config"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/judge"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/profiler"
)

type fakeRunner struct {
	err       error
	immediate bool
	canceled  chan struct{}
}

func (r *fakeRunner) Run(ctx context.Context) error {
	if r.immediate {
		return r.err
	}
	<-ctx.Done()
	if r.canceled != nil {
		close(r.canceled)
	}
	return r.err
}

func captureLogger(t *testing.T) (*bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	previous := slog.Default()
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	slog.SetDefault(slog.New(config.NewHandler(stdout, stderr, slog.LevelDebug, "test")))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return stdout, stderr
}

func TestLogStartupUsesSpecifiedText(t *testing.T) {
	stdout, _ := captureLogger(t)
	logStartup(config.Settings{DBPath: "data/jobs.db", CheckIntervalMinutes: 5})
	want := "Starting Job Sniper: database=data/jobs.db interval=5 min"
	if !strings.Contains(stdout.String(), want) {
		t.Fatalf("stdout = %q, want it to contain %q", stdout.String(), want)
	}
}

func TestIntervalDuration(t *testing.T) {
	tests := []struct {
		minutes float64
		want    time.Duration
	}{
		{5, 5 * time.Minute},
		{2.5, 150 * time.Second},
		{1.0 / 60.0, time.Second},
	}
	for _, tt := range tests {
		if got := intervalDuration(tt.minutes); got != tt.want {
			t.Errorf("intervalDuration(%v) = %v, want %v", tt.minutes, got, tt.want)
		}
	}
}

func TestRunServicesStopsOnSignal(t *testing.T) {
	stdout, _ := captureLogger(t)
	botCanceled := make(chan struct{})
	monitorCanceled := make(chan struct{})
	client := &fakeRunner{canceled: botCanceled}
	mon := &fakeRunner{canceled: monitorCanceled}
	signals := make(chan os.Signal, 1)
	signals <- syscall.SIGTERM

	if err := runServices(context.Background(), client, mon, signals); err != nil {
		t.Fatalf("runServices() error = %v", err)
	}
	assertClosed(t, botCanceled, "bot context")
	assertClosed(t, monitorCanceled, "monitor context")
	if !strings.Contains(stdout.String(), "Shutdown requested.") {
		t.Fatalf("stdout = %q, want shutdown log", stdout.String())
	}
}

func TestRunServicesReturnsServiceErrorAndCancelsPeer(t *testing.T) {
	_, _ = captureLogger(t)
	wantErr := errors.New("bot failed")
	client := &fakeRunner{err: wantErr, immediate: true}
	monitorCanceled := make(chan struct{})
	mon := &fakeRunner{canceled: monitorCanceled}

	err := runServices(context.Background(), client, mon, nil)
	if !errors.Is(err, wantErr) {
		t.Fatalf("runServices() error = %v, want %v", err, wantErr)
	}
	assertClosed(t, monitorCanceled, "monitor context")
}

func TestRunServicesParentCancellationIsSilent(t *testing.T) {
	stdout, _ := captureLogger(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runServices(ctx, &fakeRunner{}, &fakeRunner{}, nil); err != nil {
		t.Fatalf("runServices() error = %v", err)
	}
	if strings.Contains(stdout.String(), "Shutdown requested.") {
		t.Fatalf("stdout = %q, want no shutdown log", stdout.String())
	}
}

func assertClosed(t *testing.T, ch <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for %s cancellation", description)
	}
}

func TestLoadLLMClientEmptyChainIsHeuristic(t *testing.T) {
	_, _ = captureLogger(t)
	t.Setenv("LLM_CHAIN", "")
	client, err := loadLLMClient(context.Background())
	if err != nil {
		t.Fatalf("loadLLMClient() error = %v, want nil", err)
	}
	if client != nil {
		t.Fatalf("loadLLMClient() = %v, want nil client for an empty chain", client)
	}
}

func TestLoadLLMClientInvalidChainFails(t *testing.T) {
	_, _ = captureLogger(t)
	t.Setenv("LLM_CHAIN", "PRIMARY")
	if _, err := loadLLMClient(context.Background()); err == nil {
		t.Fatal("loadLLMClient() error = nil, want error for an incomplete chain")
	}
}

func TestKeywordProfilerConfigUsesDefaultsWhenEnvEmpty(t *testing.T) {
	t.Setenv("KEYWORD_PROFILE_DAILY_BUDGET", "")
	t.Setenv("KEYWORD_PROFILE_DEBOUNCE_SECONDS", "")
	t.Setenv("KEYWORD_PROFILE_GUILD_HOURLY_LIMIT", "")
	cfg, err := keywordProfilerConfig()
	if err != nil {
		t.Fatalf("keywordProfilerConfig() error = %v", err)
	}
	if cfg.DailyBudget != profiler.DefaultDailyBudget {
		t.Fatalf("DailyBudget = %d, want %d", cfg.DailyBudget, profiler.DefaultDailyBudget)
	}
	if cfg.Debounce != profiler.DefaultDebounce {
		t.Fatalf("Debounce = %v, want %v", cfg.Debounce, profiler.DefaultDebounce)
	}
	if cfg.GuildHourlyLimit != profiler.DefaultGuildHourlyLimit {
		t.Fatalf("GuildHourlyLimit = %d, want %d",
			cfg.GuildHourlyLimit, profiler.DefaultGuildHourlyLimit)
	}
}

func TestKeywordProfilerConfigReadsEnvironment(t *testing.T) {
	t.Setenv("KEYWORD_PROFILE_DAILY_BUDGET", "33")
	t.Setenv("KEYWORD_PROFILE_DEBOUNCE_SECONDS", "120")
	t.Setenv("KEYWORD_PROFILE_GUILD_HOURLY_LIMIT", "9")
	cfg, err := keywordProfilerConfig()
	if err != nil {
		t.Fatalf("keywordProfilerConfig() error = %v", err)
	}
	if cfg.DailyBudget != 33 || cfg.Debounce != 2*time.Minute || cfg.GuildHourlyLimit != 9 {
		t.Fatalf("keywordProfilerConfig() = %+v, want 33 / 2m / 9", cfg)
	}
}

func TestKeywordProfilerConfigRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		key   string
		value string
	}{
		{"KEYWORD_PROFILE_DAILY_BUDGET", "abc"},
		{"KEYWORD_PROFILE_DAILY_BUDGET", "0"},
		{"KEYWORD_PROFILE_DEBOUNCE_SECONDS", "-5"},
		{"KEYWORD_PROFILE_DEBOUNCE_SECONDS", "1.5"},
		{"KEYWORD_PROFILE_GUILD_HOURLY_LIMIT", "nope"},
	}
	for _, tt := range tests {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			t.Setenv("KEYWORD_PROFILE_DAILY_BUDGET", "")
			t.Setenv("KEYWORD_PROFILE_DEBOUNCE_SECONDS", "")
			t.Setenv("KEYWORD_PROFILE_GUILD_HOURLY_LIMIT", "")
			t.Setenv(tt.key, tt.value)
			if _, err := keywordProfilerConfig(); err == nil {
				t.Fatalf("keywordProfilerConfig() error = nil, want error for %s=%q", tt.key, tt.value)
			}
		})
	}
}

func TestRelevanceJudgeConfigUsesDefaultsWhenEnvEmpty(t *testing.T) {
	t.Setenv("RELEVANCE_JUDGE_MODE", "")
	t.Setenv("RELEVANCE_JUDGE_DAILY_BUDGET", "")
	t.Setenv("RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET", "")
	t.Setenv("RELEVANCE_JUDGE_MAX_BATCH", "")
	cfg, mode, err := relevanceJudgeConfig()
	if err != nil {
		t.Fatalf("relevanceJudgeConfig() error = %v", err)
	}
	if mode != judge.DefaultMode {
		t.Fatalf("mode = %q, want %q", mode, judge.DefaultMode)
	}
	if cfg.DailyBudget != judge.DefaultDailyBudget {
		t.Fatalf("DailyBudget = %d, want %d", cfg.DailyBudget, judge.DefaultDailyBudget)
	}
	if cfg.GlobalDailyBudget != judge.DefaultGlobalDailyBudget {
		t.Fatalf("GlobalDailyBudget = %d, want %d", cfg.GlobalDailyBudget, judge.DefaultGlobalDailyBudget)
	}
	if cfg.MaxBatch != judge.DefaultMaxBatch {
		t.Fatalf("MaxBatch = %d, want %d", cfg.MaxBatch, judge.DefaultMaxBatch)
	}
}

func TestRelevanceJudgeConfigReadsEnvironment(t *testing.T) {
	t.Setenv("RELEVANCE_JUDGE_MODE", "enforce")
	t.Setenv("RELEVANCE_JUDGE_DAILY_BUDGET", "7")
	t.Setenv("RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET", "99")
	t.Setenv("RELEVANCE_JUDGE_MAX_BATCH", "3")
	cfg, mode, err := relevanceJudgeConfig()
	if err != nil {
		t.Fatalf("relevanceJudgeConfig() error = %v", err)
	}
	if mode != judge.ModeEnforce || cfg.DailyBudget != 7 ||
		cfg.GlobalDailyBudget != 99 || cfg.MaxBatch != 3 {
		t.Fatalf("relevanceJudgeConfig() = %+v / %q, want enforce / 7 / 99 / 3", cfg, mode)
	}
}

func TestRelevanceJudgeConfigRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		key   string
		value string
	}{
		{"RELEVANCE_JUDGE_MODE", "invalid"},
		{"RELEVANCE_JUDGE_DAILY_BUDGET", "abc"},
		{"RELEVANCE_JUDGE_DAILY_BUDGET", "0"},
		{"RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET", "bad"},
		{"RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET", "0"},
		{"RELEVANCE_JUDGE_MAX_BATCH", "-1"},
	}
	for _, tt := range tests {
		t.Run(tt.key+"="+tt.value, func(t *testing.T) {
			t.Setenv("RELEVANCE_JUDGE_MODE", "")
			t.Setenv("RELEVANCE_JUDGE_DAILY_BUDGET", "")
			t.Setenv("RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET", "")
			t.Setenv("RELEVANCE_JUDGE_MAX_BATCH", "")
			t.Setenv(tt.key, tt.value)
			if _, _, err := relevanceJudgeConfig(); err == nil {
				t.Fatalf("relevanceJudgeConfig() error = nil, want error for %s=%q", tt.key, tt.value)
			}
		})
	}
}

func TestEnvIntLookup(t *testing.T) {
	values := map[string]string{
		"NUM":   " 42 ",
		"EMPTY": "   ",
		"BAD":   "abc",
		"ZERO":  "0",
		"NEG":   "-2",
	}
	lookup := func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
	if got, err := envIntLookup(lookup, "NUM", 5); err != nil || got != 42 {
		t.Fatalf("envIntLookup(NUM) = %d, %v; want 42, nil", got, err)
	}
	if got, err := envIntLookup(lookup, "EMPTY", 5); err != nil || got != 5 {
		t.Fatalf("envIntLookup(EMPTY) = %d, %v; want fallback 5, nil", got, err)
	}
	if got, err := envIntLookup(lookup, "MISSING", 7); err != nil || got != 7 {
		t.Fatalf("envIntLookup(MISSING) = %d, %v; want fallback 7, nil", got, err)
	}
	for _, key := range []string{"BAD", "ZERO", "NEG"} {
		if _, err := envIntLookup(lookup, key, 5); err == nil {
			t.Fatalf("envIntLookup(%s) error = nil, want error", key)
		}
	}
}

func TestEnvSecondsLookup(t *testing.T) {
	values := map[string]string{
		"NUM":   " 42 ",
		"EMPTY": "   ",
		"BAD":   "abc",
		"ZERO":  "0",
		"NEG":   "-2",
	}
	lookup := func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
	if got, err := envSecondsLookup(lookup, "NUM", time.Minute); err != nil || got != 42*time.Second {
		t.Fatalf("envSecondsLookup(NUM) = %v, %v; want 42s, nil", got, err)
	}
	if got, err := envSecondsLookup(lookup, "EMPTY", time.Minute); err != nil || got != time.Minute {
		t.Fatalf("envSecondsLookup(EMPTY) = %v, %v; want fallback 1m, nil", got, err)
	}
	if got, err := envSecondsLookup(lookup, "MISSING", 2*time.Minute); err != nil || got != 2*time.Minute {
		t.Fatalf("envSecondsLookup(MISSING) = %v, %v; want fallback 2m, nil", got, err)
	}
	for _, key := range []string{"BAD", "ZERO", "NEG"} {
		if _, err := envSecondsLookup(lookup, key, time.Minute); err == nil {
			t.Fatalf("envSecondsLookup(%s) error = nil, want error", key)
		}
	}
}
