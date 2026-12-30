package monitor

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/judge"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
	"github.com/pemistahl/lingua-go"
)

type fakeRelevanceJudge struct {
	mu       sync.Mutex
	calls    int
	batches  [][]judge.GrayJob
	verdicts map[string]judge.Verdict
	err      error
}

func (f *fakeRelevanceJudge) EvaluateGrayBatch(
	_ context.Context,
	_ int64,
	_ string,
	_ []matching.KeywordRule,
	jobs []judge.GrayJob,
) ([]judge.Verdict, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.batches = append(f.batches, append([]judge.GrayJob(nil), jobs...))
	if f.err != nil {
		return nil, f.err
	}
	verdicts := make([]judge.Verdict, 0, len(jobs))
	for _, grayJob := range jobs {
		key := jobVerdictKey(grayJob.Job.Source, grayJob.Job.ID)
		verdict, ok := f.verdicts[key]
		if !ok {
			verdict = judge.Verdict{
				Relevant:   true,
				Confidence: 0.7,
				Reason:     "coincide con el perfil",
				Provider:   "fake-judge",
			}
		}
		verdict.JobID = grayJob.Job.ID
		verdict.Source = grayJob.Job.Source
		verdicts = append(verdicts, verdict)
	}
	return verdicts, nil
}

func (f *fakeRelevanceJudge) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeRelevanceJudge) lastBatch() []judge.GrayJob {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.batches) == 0 {
		return nil
	}
	return append([]judge.GrayJob(nil), f.batches[len(f.batches)-1]...)
}

func judgeTestJobs() []job.Job {
	first := jobRecord("gray-a", "LinkedIn", "Analista de Operaciones", "Acme")
	first.Description = "Oportunidad de desarrollo profesional en el área."
	second := jobRecord("gray-b", "Get on Board", "Analista de Operaciones II", "Beta")
	second.Description = "Oportunidad de desarrollo profesional en el área."
	green := jobRecord("green-1", "LinkedIn", "Desarrollador Backend", "TechCo")
	green.Description = "API en Go."
	return []job.Job{first, second, green}
}

func judgeTestConfig() store.GuildMonitorConfig {
	config := channelConfig(1, 10)
	config.Keywords = []string{"desarrollo", "backend"}
	return config
}

func TestDeliverJudgeModeOffUsesDeterministicPolicy(t *testing.T) {
	relevanceJudge := &fakeRelevanceJudge{}
	monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
		options.Matcher = fullTestMatcher(t, lingua.Spanish)
		options.Judge = relevanceJudge
		options.JudgeMode = judge.ModeOff
		options.GrayZoneAction = GrayZoneSkip
	})
	if err := monitor.deliver(context.Background(), judgeTestConfig(), judgeTestJobs()); err != nil {
		t.Fatalf("deliver() error = %v", err)
	}
	if got := relevanceJudge.callCount(); got != 0 {
		t.Fatalf("judge calls = %d, want 0 in off mode", got)
	}
	_, groups := deps.sender.snapshot()
	if len(groups) != 1 || groups[0][0].ID != "green-1" {
		t.Fatalf("delivered groups = %#v, want only green-1 (gray skipped deterministically)", groups)
	}
	if strings.Contains(deps.logs.String(), "Shadow judge verdict") {
		t.Fatalf("logs contain shadow verdict in off mode:\n%s", deps.logs.String())
	}
}

func TestDeliverJudgeModeShadowBatchesAndNeverBlocks(t *testing.T) {
	relevanceJudge := &fakeRelevanceJudge{
		verdicts: map[string]judge.Verdict{
			jobVerdictKey("LinkedIn", "gray-a"): {
				Relevant:   false,
				Confidence: 0.91,
				Reason:     "no aplica al perfil",
				FromCache:  true,
				Provider:   "fake-provider",
			},
			jobVerdictKey("Get on Board", "gray-b"): {
				Relevant:   false,
				Confidence: 0.82,
				Reason:     "otro rubro",
				Provider:   "fake-provider",
			},
		},
	}
	monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
		options.Matcher = fullTestMatcher(t, lingua.Spanish)
		options.Judge = relevanceJudge
		options.JudgeMode = judge.ModeShadow
	})
	if err := monitor.deliver(context.Background(), judgeTestConfig(), judgeTestJobs()); err != nil {
		t.Fatalf("deliver() error = %v", err)
	}
	if got := relevanceJudge.callCount(); got != 1 {
		t.Fatalf("judge calls = %d, want 1 batch call per flush", got)
	}
	batch := relevanceJudge.lastBatch()
	if len(batch) != 2 {
		t.Fatalf("batch len = %d, want 2 gray jobs in one call", len(batch))
	}
	_, groups := deps.sender.snapshot()
	if len(groups) != 3 {
		t.Fatalf("delivered groups = %d, want 3 (shadow must not block gray jobs)", len(groups))
	}
	logs := deps.logs.String()
	for _, want := range []string{
		"Shadow judge verdict",
		"relevant=false",
		"confidence=0.91",
		"reason=",
		"no aplica al perfil",
		"from_cache=true",
		"provider=",
		"fake-provider",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs do not contain %q:\n%s", want, logs)
		}
	}
}

func TestDeliverJudgeModeEnforceDropsAndPublishesVerdicts(t *testing.T) {
	relevanceJudge := &fakeRelevanceJudge{
		verdicts: map[string]judge.Verdict{
			jobVerdictKey("LinkedIn", "gray-a"): {
				Relevant:   true,
				Confidence: 0.88,
				Reason:     "rol relacionado",
				Provider:   "fake-provider",
			},
			jobVerdictKey("Get on Board", "gray-b"): {
				Relevant:   false,
				Confidence: 0.93,
				Reason:     "no relacionado",
				Provider:   "fake-provider",
			},
		},
	}
	monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
		options.Matcher = fullTestMatcher(t, lingua.Spanish)
		options.Judge = relevanceJudge
		options.JudgeMode = judge.ModeEnforce
		options.GrayZoneAction = GrayZoneSkip
	})
	if err := monitor.deliver(context.Background(), judgeTestConfig(), judgeTestJobs()); err != nil {
		t.Fatalf("deliver() error = %v", err)
	}
	if got := relevanceJudge.callCount(); got != 1 {
		t.Fatalf("judge calls = %d, want 1 batch call per flush", got)
	}
	if batch := relevanceJudge.lastBatch(); len(batch) != 2 {
		t.Fatalf("batch len = %d, want 2 gray jobs", len(batch))
	}
	_, groups := deps.sender.snapshot()
	delivered := make(map[string]bool)
	for _, group := range groups {
		delivered[group[0].ID] = true
	}
	if !delivered["gray-a"] || !delivered["green-1"] {
		t.Fatalf("delivered = %v, want gray-a (relevant=true) and green-1", delivered)
	}
	if delivered["gray-b"] {
		t.Fatalf("delivered = %v, want gray-b dropped (relevant=false)", delivered)
	}
	logs := deps.logs.String()
	for _, want := range []string{
		"Allowing gray-zone job group",
		"Skipping gray-zone job group",
		"judge_relevant=false",
		"gray_zone_allowed=1",
		"gray_zone_skips=1",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("logs do not contain %q:\n%s", want, logs)
		}
	}
}

func TestDeliverJudgeFailureFallsBackToDeterministicPolicy(t *testing.T) {
	tests := []struct {
		name          string
		grayZone      GrayZoneAction
		wantGrayCount int
	}{
		{name: "default allow delivers gray", grayZone: GrayZoneAllow, wantGrayCount: 2},
		{name: "skip drops gray", grayZone: GrayZoneSkip, wantGrayCount: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			relevanceJudge := &fakeRelevanceJudge{err: errors.New("quota exhausted")}
			monitor, deps := setupMonitor(t, func(options *Options, _ *testDeps) {
				options.Matcher = fullTestMatcher(t, lingua.Spanish)
				options.Judge = relevanceJudge
				options.JudgeMode = judge.ModeEnforce
				options.GrayZoneAction = tt.grayZone
			})
			if err := monitor.deliver(context.Background(), judgeTestConfig(), judgeTestJobs()); err != nil {
				t.Fatalf("deliver() error = %v", err)
			}
			_, groups := deps.sender.snapshot()
			grayDelivered := 0
			greenDelivered := 0
			for _, group := range groups {
				switch group[0].ID {
				case "gray-a", "gray-b":
					grayDelivered++
				case "green-1":
					greenDelivered++
				}
			}
			if grayDelivered != tt.wantGrayCount {
				t.Fatalf("gray delivered = %d, want %d", grayDelivered, tt.wantGrayCount)
			}
			if greenDelivered != 1 {
				t.Fatalf("green delivered = %d, want 1", greenDelivered)
			}
			if !strings.Contains(deps.logs.String(), "Relevance judge failed") {
				t.Fatalf("logs do not mention judge failure:\n%s", deps.logs.String())
			}
		})
	}
}
