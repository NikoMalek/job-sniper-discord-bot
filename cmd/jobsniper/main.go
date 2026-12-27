package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/bot"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/config"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/cv"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/data"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/eval"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/llm"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/monitor"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/notifier"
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

	// Cadenas de LLM (Partes 2 y 3). LLM_CV_CHAIN ya viene filtrada por
	// proveedores con SupportsPDF(); se usa exclusivamente para extraer CVs.
	chains, err := llm.LoadChains()
	if err != nil {
		return fmt.Errorf("load LLM chains: %w", err)
	}
	cvChain := llm.NewLLMChainProvider(chains, chains.CVAliases, database, llm.ChainOptions{
		UsageKind: "cv_extract",
	})

	// Motor de evaluación (Parte 5): una llamada por oferta compartida entre
	// servidores, caché de puntajes y validación estricta. La entrega de
	// alertas va detrás de un Notifier; por ahora es no-op (Parte 8 lo
	// implementa).
	promptVersion := strings.TrimSpace(os.Getenv("PROMPT_VERSION"))
	evalChain := llm.NewLLMChainProvider(chains, chains.EvalAliases, database, llm.ChainOptions{
		UsageKind: "eval",
	})
	evalPrice := func(tokensIn, tokensCachedIn, tokensOut int) float64 {
		if len(chains.EvalAliases) == 0 {
			return 0
		}
		return chains.Settings[chains.EvalAliases[0]].CostUSD(tokensIn, tokensCachedIn, tokensOut)
	}
	evaluator, err := eval.NewMotor(eval.Options{
		Store:         database,
		LLM:           evalChain,
		Notifier:      eval.NoopNotifier(),
		PromptVersion: promptVersion,
		PriceFunc:     evalPrice,
		Logger:        slog.Default(),
	})
	if err != nil {
		return fmt.Errorf("construir motor de evaluación: %w", err)
	}
	httpClient := &http.Client{Timeout: 20 * time.Second}
	cvService := cv.NewService(database, cvChain, httpClient, nil, "")

	catalog, err := data.Load(ctx)
	if err != nil {
		return fmt.Errorf("load catalogs: %w", err)
	}
	matcher := matching.NewWithCatalog(catalog, nil)
	registry := scrapers.DefaultRegistry()

	client, err := bot.NewClient(bot.ClientOptions{
		Token:             settings.DiscordBotToken,
		Settings:          settings,
		Store:             database,
		Registry:          registry,
		Catalog:           catalog,
		Matcher:           matcher,
		ExperimentalStore: database,
		CV:                cvService,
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
		Evaluator: evaluator,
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
