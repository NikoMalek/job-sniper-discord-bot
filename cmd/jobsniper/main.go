package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/bot"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/config"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/data"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/judge"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/llm"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/monitor"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/notifier"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/profiler"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/scrapers"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

const shutdownTimeout = 10 * time.Second

type runner interface {
	Run(context.Context) error
}

type runnerResult struct {
	name string
	err  error
}

func main() {
	if err := run(context.Background()); err != nil {
		slog.Error("Job Sniper stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) (err error) {
	settings, err := config.LoadContext(ctx)
	if err != nil {
		return fmt.Errorf("load settings: %w", err)
	}
	if err := config.ConfigureLogging(ctx); err != nil {
		return fmt.Errorf("configure logging: %w", err)
	}
	logStartup(settings)

	database, err := store.Open(ctx, settings.DBPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if closeErr := database.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("close database: %w", closeErr)
		}
	}()

	catalog, err := data.Load(ctx)
	if err != nil {
		return fmt.Errorf("load catalogs: %w", err)
	}
	matcher := matching.NewWithCatalog(catalog, nil)
	registry := scrapers.DefaultRegistry()

	llmClient, err := loadLLMClient(ctx)
	if err != nil {
		return fmt.Errorf("load llm chain: %w", err)
	}
	profilerConfig, err := keywordProfilerConfig()
	if err != nil {
		return err
	}
	titleOnly, contextRequired, normal := catalog.KeywordPolicies().PolicySets()
	keywordProfiler := profiler.NewKeywordProfiler(database, llmClient, profilerConfig, titleOnly, contextRequired, normal)
	judgeConfig, judgeMode, err := relevanceJudgeConfig()
	if err != nil {
		return err
	}
	relevanceJudge := judge.New(database, llmClient, judgeConfig)
	llmEnabled := llmClient != nil && llmClient.Enabled()
	slog.Info(fmt.Sprintf(
		"Relevance judge configured: mode=%s guild_daily_budget=%d global_daily_budget=%d max_batch=%d llm_enabled=%t",
		judgeMode, judgeConfig.DailyBudget, judgeConfig.GlobalDailyBudget,
		judgeConfig.MaxBatch, llmEnabled,
	))
	queued, err := keywordProfiler.EnqueueMissingGuilds(ctx)
	if err != nil {
		slog.Warn("Could not enqueue missing keyword profiles", "error", err)
	} else if queued > 0 {
		slog.Info("Keyword profiles queued for background evaluation", "guilds", queued)
	}

	client, err := bot.NewClient(bot.ClientOptions{
		Token:             settings.DiscordBotToken,
		Settings:          settings,
		Store:             database,
		Registry:          registry,
		Catalog:           catalog,
		Matcher:           matcher,
		Profiler:          keywordProfiler,
		ExperimentalStore: database,
	})
	if err != nil {
		return fmt.Errorf("create Discord client: %w", err)
	}

	session := client.Session()
	messageSender := notifier.NewDiscordMessageSender(session)
	roleResolver := bot.NewDiscordRoleResolver(session)
	jobSender := notifier.NewSender(notifier.SenderOptions{
		Messages: messageSender,
		Tracking: database,
	})
	mon, err := monitor.New(ctx, monitor.Options{
		Store:     database,
		Portals:   monitor.NewRegistryPortals(registry),
		Channels:  bot.NewDiscordChannelResolver(session),
		Sender:    jobSender,
		Roles:     roleResolver,
		Matcher:   matcher,
		Profiler:  keywordProfiler,
		Judge:     relevanceJudge,
		JudgeMode: judgeMode,
		Interval:  intervalDuration(settings.CheckIntervalMinutes),
		Ready:     client.Ready(),
		Logger:    slog.Default(),
	})
	if err != nil {
		return fmt.Errorf("create monitor: %w", err)
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)

	err = runServices(ctx, client, mon, signals)
	if closeErr := client.Close(); closeErr != nil && err == nil {
		err = fmt.Errorf("close Discord client: %w", closeErr)
	}
	waitCtx, waitCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer waitCancel()
	if waitErr := mon.Wait(waitCtx); waitErr != nil && err == nil {
		err = fmt.Errorf("wait for monitor tasks: %w", waitErr)
	}
	return err
}

func logStartup(settings config.Settings) {
	slog.Info(fmt.Sprintf(
		"Starting Job Sniper: database=%s interval=%g min",
		settings.DBPath, settings.CheckIntervalMinutes,
	))
}

// loadLLMClient builds the shared LLM chain from LLM_CHAIN. An empty or
// missing chain yields a nil client so the bot runs in clean heuristic mode.
// Provider API keys are never logged.
func loadLLMClient(ctx context.Context) (llm.Client, error) {
	configs, err := llm.LoadChain(ctx, "LLM_CHAIN", os.LookupEnv)
	if err != nil {
		return nil, err
	}
	if len(configs) == 0 {
		slog.Info("LLM_CHAIN not configured; keyword profiling runs in heuristic mode")
		return nil, nil
	}
	chain, err := llm.NewChain(configs, llm.Options{Name: "LLM_CHAIN"})
	if err != nil {
		return nil, fmt.Errorf("build llm chain: %w", err)
	}
	slog.Info("LLM chain enabled for keyword profiling", "providers", len(configs))
	return chain, nil
}

// keywordProfilerConfig reads the optional KEYWORD_PROFILE_* environment
// variables to populate profiler.Config, falling back to the profiler
// defaults when a variable is empty or unset. Invalid values fail startup
// with a clear message, matching the CHECK_INTERVAL_MINUTES behavior.
func keywordProfilerConfig() (profiler.Config, error) {
	budget, err := envIntLookup(os.LookupEnv, "KEYWORD_PROFILE_DAILY_BUDGET", profiler.DefaultDailyBudget)
	if err != nil {
		return profiler.Config{}, err
	}
	debounce, err := envSecondsLookup(os.LookupEnv, "KEYWORD_PROFILE_DEBOUNCE_SECONDS", profiler.DefaultDebounce)
	if err != nil {
		return profiler.Config{}, err
	}
	limit, err := envIntLookup(os.LookupEnv, "KEYWORD_PROFILE_GUILD_HOURLY_LIMIT", profiler.DefaultGuildHourlyLimit)
	if err != nil {
		return profiler.Config{}, err
	}
	return profiler.Config{
		DailyBudget:      budget,
		Debounce:         debounce,
		GuildHourlyLimit: limit,
	}, nil
}

// relevanceJudgeConfig reads the optional RELEVANCE_JUDGE_* environment
// variables. An empty mode defaults to shadow; invalid values fail startup.
func relevanceJudgeConfig() (judge.Config, judge.Mode, error) {
	budget, err := envIntLookup(os.LookupEnv, "RELEVANCE_JUDGE_DAILY_BUDGET", judge.DefaultDailyBudget)
	if err != nil {
		return judge.Config{}, "", err
	}
	globalBudget, err := envIntLookup(
		os.LookupEnv, "RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET", judge.DefaultGlobalDailyBudget,
	)
	if err != nil {
		return judge.Config{}, "", err
	}
	maxBatch, err := envIntLookup(os.LookupEnv, "RELEVANCE_JUDGE_MAX_BATCH", judge.DefaultMaxBatch)
	if err != nil {
		return judge.Config{}, "", err
	}
	rawMode, _ := os.LookupEnv("RELEVANCE_JUDGE_MODE")
	mode, err := judge.ParseMode(rawMode)
	if err != nil {
		return judge.Config{}, "", fmt.Errorf("RELEVANCE_JUDGE_MODE: %w", err)
	}
	return judge.Config{
		DailyBudget:       budget,
		GlobalDailyBudget: globalBudget,
		MaxBatch:          maxBatch,
	}, mode, nil
}

// envIntLookup reads a positive integer environment variable, returning
// fallback when the variable is empty or unset.
func envIntLookup(lookup func(string) (string, bool), key string, fallback int) (int, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", key, err)
	}
	if value <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	return value, nil
}

// envSecondsLookup reads a positive whole number of seconds from an
// environment variable as a duration, returning fallback when the variable is
// empty or unset.
func envSecondsLookup(lookup func(string) (string, bool), key string, fallback time.Duration) (time.Duration, error) {
	raw, ok := lookup(key)
	if !ok || strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	seconds, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer number of seconds: %w", key, err)
	}
	if seconds <= 0 {
		return 0, fmt.Errorf("%s must be greater than zero", key)
	}
	return time.Duration(seconds) * time.Second, nil
}

func intervalDuration(minutes float64) time.Duration {
	return time.Duration(minutes * float64(time.Minute))
}

func runServices(
	ctx context.Context, client, mon runner, signals <-chan os.Signal,
) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan runnerResult, 2)
	go func() { results <- runnerResult{name: "bot", err: client.Run(runCtx)} }()
	go func() { results <- runnerResult{name: "monitor", err: mon.Run(runCtx)} }()

	parentDone := ctx.Done()
	remaining := 2
	var firstErr error
	for remaining > 0 {
		select {
		case received, ok := <-signals:
			if !ok {
				signals = nil
				continue
			}
			slog.Info("Shutdown requested.", "signal", received)
			signals = nil
			cancel()
		case <-parentDone:
			parentDone = nil
			cancel()
		case result := <-results:
			remaining--
			if result.err != nil && firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", result.name, result.err)
			}
			if remaining > 0 {
				cancel()
			}
		}
	}
	return firstErr
}
