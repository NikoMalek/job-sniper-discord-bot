package monitor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
	"github.com/pemistahl/lingua-go"
)

func TestRunOnceProcessesPendingProfilesWithDefaultBatch(t *testing.T) {
	prof := &fakeKeywordProfiler{}
	monitor, _ := setupMonitor(t, func(options *Options, _ *testDeps) {
		options.Profiler = prof
	})
	monitor.RunOnce(context.Background())
	if got := prof.processCallCount(); got != 1 {
		t.Fatalf("ProcessPending calls = %d, want 1", got)
	}
	if got := prof.lastBatch(); got != DefaultProfilerBatch {
		t.Fatalf("ProcessPending batch = %d, want %d", got, DefaultProfilerBatch)
	}
}

func TestRunOnceProcessesPendingProfilesWithConfiguredBatch(t *testing.T) {
	prof := &fakeKeywordProfiler{}
	monitor, _ := setupMonitor(t, func(options *Options, _ *testDeps) {
		options.Profiler = prof
		options.ProfilerBatch = 2
	})
	monitor.RunOnce(context.Background())
	if got := prof.lastBatch(); got != 2 {
		t.Fatalf("ProcessPending batch = %d, want 2", got)
	}
}

func TestRunOnceWithoutProfilerNeverTouchesIt(t *testing.T) {
	monitor, _ := setupMonitor(t, nil)
	if monitor.profiler != nil {
		t.Fatal("monitor.profiler = non-nil, want nil")
	}
	// The cycle runs without a profiler and must not panic or block.
	monitor.RunOnce(context.Background())
}

func TestRunOnceProfilerErrorIsLoggedAndCycleContinues(t *testing.T) {
	prof := &fakeKeywordProfiler{processErr: errors.New("llm down")}
	var scheduledPortal *fakePortal
	monitor, deps := setupMonitor(t, func(options *Options, deps *testDeps) {
		options.Profiler = prof
		portal := newFakePortal("linkedin", "LinkedIn")
		portal.jobs["Worldwide"] = []job.Job{
			jobRecord("job-1", "LinkedIn", "Python engineer", "Acme"),
		}
		scheduledPortal = portal
		deps.portals.portals = []Portal{portal}
		deps.store.configs = []store.GuildMonitorConfig{channelConfig(1, 10)}
	})
	monitor.RunOnce(context.Background())
	if got := prof.processCallCount(); got != 1 {
		t.Fatalf("ProcessPending calls = %d, want 1", got)
	}
	logs := deps.logs.String()
	if !strings.Contains(logs, "Could not process pending keyword profiles") {
		t.Fatalf("logs do not contain the profiler warning:\n%s", logs)
	}
	// The cycle kept going: portals were scheduled and the cleanup ran.
	waitFor(t, "portal fetch despite profiler error", func() bool {
		return len(scheduledPortal.fetchCalls()) == 1
	})
	deps.store.mu.Lock()
	cleanupCalls := deps.store.cleanupCalls
	deps.store.mu.Unlock()
	if cleanupCalls == 0 {
		t.Fatal("cycle cleanup did not run after the profiler error")
	}
}

func TestRunOnceProfilerTimeoutBoundsPendingWork(t *testing.T) {
	prof := &fakeKeywordProfiler{blockUntilDone: true}
	monitor, _ := setupMonitor(t, func(options *Options, _ *testDeps) {
		options.Profiler = prof
		options.ProfilerTimeout = 10 * time.Millisecond
	})
	done := make(chan struct{})
	go func() {
		monitor.RunOnce(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunOnce did not return after the profiler timeout")
	}
}

func TestDeliverUsesProfilerRulesInsteadOfHeuristic(t *testing.T) {
	newJob := func() job.Job {
		return jobRecord("1", "LinkedIn", "Analista de datos", "Acme")
	}

	t.Run("without profiler the generic keyword stays in the gray zone", func(t *testing.T) {
		monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
			options.Matcher = fullTestMatcher(t, lingua.Spanish)
			options.GrayZoneAction = GrayZoneSkip
		})
		config := channelConfig(1, 10)
		config.Keywords = []string{"datos"}
		if err := monitor.deliver(context.Background(), config, []job.Job{newJob()}); err != nil {
			t.Fatalf("deliver() error = %v", err)
		}
		_, groups := deps.sender.snapshot()
		if len(groups) != 0 {
			t.Fatalf("delivered groups = %#v, want none (gray zone skipped)", groups)
		}
	})

	t.Run("with profiler the rule promotes the match to green", func(t *testing.T) {
		prof := &fakeKeywordProfiler{
			rules: []matching.KeywordRule{{
				Keyword: "datos",
				Weight:  matching.WeightHigh,
				Policy:  matching.PolicyNormal,
			}},
			summary: "Búsqueda enfocada en datos.",
		}
		monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
			options.Matcher = fullTestMatcher(t, lingua.Spanish)
			options.GrayZoneAction = GrayZoneSkip
			options.Profiler = prof
		})
		config := channelConfig(1, 10)
		config.Keywords = []string{"datos"}
		if err := monitor.deliver(context.Background(), config, []job.Job{newJob()}); err != nil {
			t.Fatalf("deliver() error = %v", err)
		}
		_, groups := deps.sender.snapshot()
		if len(groups) != 1 || groups[0][0].ID != "1" {
			t.Fatalf("delivered groups = %#v, want the job delivered via the profiler rule", groups)
		}
		call, ok := prof.firstBuildCall()
		if !ok {
			t.Fatal("BuildRules was not called")
		}
		if call.guildID != 1 || len(call.keywords) != 1 || call.keywords[0] != "datos" {
			t.Fatalf("BuildRules call = %#v, want guild 1 with [datos]", call)
		}
	})
}

func TestDeliverWithoutKeywordsDoesNotCallBuildRules(t *testing.T) {
	prof := &fakeKeywordProfiler{}
	monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
		options.Matcher = fullTestMatcher(t, lingua.Spanish)
		options.Profiler = prof
	})
	config := channelConfig(1, 10)
	config.Keywords = nil
	record := jobRecord("x", "LinkedIn", "Analista de datos", "Acme")
	if err := monitor.deliver(context.Background(), config, []job.Job{record}); err != nil {
		t.Fatalf("deliver() error = %v", err)
	}
	if prof.buildCallCount() != 0 {
		t.Fatalf("BuildRules calls = %d, want 0 without keywords", prof.buildCallCount())
	}
	if _, groups := deps.sender.snapshot(); len(groups) != 0 {
		t.Fatalf("delivered groups = %#v, want none without keywords", groups)
	}
}
