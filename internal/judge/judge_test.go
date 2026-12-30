package judge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/llm"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(at time.Time) *fakeClock {
	return &fakeClock{now: at.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(duration time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(duration)
}

type fakeLLM struct {
	mu      sync.Mutex
	enabled bool
	calls   int
	reqs    []llm.Request
	handler func(req llm.Request, call int) (llm.Response, error)
}

func (f *fakeLLM) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.reqs = append(f.reqs, req)
	handler := f.handler
	f.mu.Unlock()
	return handler(req, call)
}

func (f *fakeLLM) Enabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled
}

func (f *fakeLLM) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeLLM) requests() []llm.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]llm.Request(nil), f.reqs...)
}

type promptDecoded struct {
	Summary  string `json:"summary"`
	Keywords []struct {
		Keyword string `json:"keyword"`
		Weight  string `json:"weight"`
	} `json:"keywords"`
	Jobs []struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		Excerpt string `json:"excerpt"`
	} `json:"jobs"`
}

func decodePrompt(t *testing.T, req llm.Request) promptDecoded {
	t.Helper()
	var decoded promptDecoded
	if err := json.Unmarshal([]byte(req.UserPrompt), &decoded); err != nil {
		t.Fatalf("decode prompt: %v\n%s", err, req.UserPrompt)
	}
	return decoded
}

func resultJSON(t *testing.T, results []map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"results": results})
	if err != nil {
		t.Fatalf("marshal results: %v", err)
	}
	return string(payload)
}

func openJudgeStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "judge.db"))
	if err != nil {
		t.Fatalf("store.Open() error = %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close() error = %v", err)
		}
	})
	return st
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func judgeRules() []matching.KeywordRule {
	return []matching.KeywordRule{{
		Keyword: "backend",
		Weight:  matching.WeightMedium,
		Policy:  matching.PolicyNormal,
	}}
}

func grayJob(id, title, description string) GrayJob {
	record := job.Job{
		ID:          id,
		Source:      "LinkedIn",
		Title:       title,
		Company:     "Acme",
		Location:    "Santiago",
		URL:         "https://example.com/" + id,
		Description: description,
	}
	return GrayJob{
		Job: record,
		Match: matching.MatchResult{
			Matched: true,
			Keyword: "backend",
			Field:   matching.FieldDescription,
			Snippet: "backend",
			Zone:    matching.ZoneGray,
			Reason:  "low-weight keyword alone in description",
		},
	}
}

func TestEvaluateGrayBatchBatchesJobsAndCachesVerdicts(t *testing.T) {
	ctx := context.Background()
	st := openJudgeStore(t)
	clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	filler := strings.Repeat("relleno ", 2500)
	client := &fakeLLM{enabled: true}
	client.handler = func(req llm.Request, _ int) (llm.Response, error) {
		decoded := decodePrompt(t, req)
		results := make([]map[string]any, 0, len(decoded.Jobs))
		for _, item := range decoded.Jobs {
			results = append(results, map[string]any{
				"id":         item.ID,
				"relevant":   strings.Contains(item.Title, "Backend"),
				"confidence": 0.9,
				"reason":     "coincide con el perfil",
			})
		}
		return llm.Response{
			Text:     resultJSON(t, results),
			Provider: "fake-provider",
			Model:    "fake-model",
			Usage:    llm.TokenUsage{PromptTokens: 100, CompletionTokens: 20, TotalTokens: 120, Reported: true},
		}, nil
	}
	j := New(st, client, Config{
		MaxBatch:    10,
		DailyBudget: 40,
		Clock:       clock,
		Logger:      discardLogger(),
	})

	jobs := []GrayJob{
		grayJob("1", "Backend Developer", "MARCA_INICIO "+filler+" backend "+filler+" MARCA_FIN"),
		grayJob("2", "Analista de Datos", "Descripcion general con backend mencionado."),
		grayJob("3", "Soporte TI", "Otro texto que menciona backend de pasada."),
	}
	verdicts, err := j.EvaluateGrayBatch(ctx, 1, "Servidor enfocado en backend.", judgeRules(), jobs)
	if err != nil {
		t.Fatalf("EvaluateGrayBatch() error = %v", err)
	}
	if len(verdicts) != 3 {
		t.Fatalf("verdicts len = %d, want 3", len(verdicts))
	}
	if got := client.callCount(); got != 1 {
		t.Fatalf("LLM calls = %d, want 1 batched call", got)
	}
	for _, verdict := range verdicts {
		if verdict.FromCache || verdict.Provider != "fake-provider" {
			t.Fatalf("verdict = %+v, want fresh fake-provider verdict", verdict)
		}
		if verdict.JobID == "" || verdict.Source != "LinkedIn" {
			t.Fatalf("verdict identity = %+v", verdict)
		}
	}

	requests := client.requests()
	if len(requests) != 1 {
		t.Fatalf("requests len = %d, want 1", len(requests))
	}
	decoded := decodePrompt(t, requests[0])
	if decoded.Summary != "Servidor enfocado en backend." {
		t.Fatalf("summary = %q", decoded.Summary)
	}
	if len(decoded.Keywords) != 1 || decoded.Keywords[0].Keyword != "backend" ||
		decoded.Keywords[0].Weight != "media" {
		t.Fatalf("keywords prompt = %+v", decoded.Keywords)
	}
	if len(decoded.Jobs) != 3 {
		t.Fatalf("prompt jobs = %d, want 3", len(decoded.Jobs))
	}
	excerpt := decoded.Jobs[0].Excerpt
	if !strings.Contains(excerpt, "backend") {
		t.Fatalf("excerpt does not contain matched keyword: %q", excerpt)
	}
	if len([]rune(excerpt)) > maxExcerptRunes {
		t.Fatalf("excerpt runes = %d, want <= %d", len([]rune(excerpt)), maxExcerptRunes)
	}
	if strings.Contains(requests[0].UserPrompt, "MARCA_INICIO") ||
		strings.Contains(requests[0].UserPrompt, "MARCA_FIN") {
		t.Fatalf("prompt leaked full description instead of compact excerpt")
	}

	// Same batch again: every verdict comes from the SQLite cache, 0 LLM calls.
	second, err := j.EvaluateGrayBatch(ctx, 1, "Servidor enfocado en backend.", judgeRules(), jobs)
	if err != nil {
		t.Fatalf("second EvaluateGrayBatch() error = %v", err)
	}
	if got := client.callCount(); got != 1 {
		t.Fatalf("LLM calls after cache hit = %d, want 1", got)
	}
	for _, verdict := range second {
		if !verdict.FromCache {
			t.Fatalf("second verdict = %+v, want FromCache=true", verdict)
		}
		if verdict.Provider != "fake-provider" {
			t.Fatalf("cached provider = %q, want fake-provider", verdict.Provider)
		}
	}

	// A repost with a different portal ID and URL but identical content hits
	// the same cache entry.
	repost := jobs[0]
	repost.Job.ID = "repost-999"
	repost.Job.Source = "Get on Board"
	repost.Job.URL = "https://example.com/getonboard/repost-999"
	third, err := j.EvaluateGrayBatch(ctx, 2, "Servidor enfocado en backend.", judgeRules(), []GrayJob{repost})
	if err != nil {
		t.Fatalf("repost EvaluateGrayBatch() error = %v", err)
	}
	if got := client.callCount(); got != 1 {
		t.Fatalf("LLM calls after repost cache hit = %d, want 1", got)
	}
	if len(third) != 1 || !third[0].FromCache || third[0].JobID != "repost-999" {
		t.Fatalf("repost verdicts = %+v", third)
	}
	globalUsage, err := st.ListDailyLLMTokenUsage(ctx, "2026-12-26", 0)
	if err != nil {
		t.Fatalf("ListDailyLLMTokenUsage(global): %v", err)
	}
	guildUsage, err := st.ListDailyLLMTokenUsage(ctx, "2026-12-26", 1)
	if err != nil {
		t.Fatalf("ListDailyLLMTokenUsage(guild): %v", err)
	}
	if len(globalUsage) != 1 || globalUsage[0].Requests != 1 ||
		globalUsage[0].TotalTokens != 120 || globalUsage[0].ReportedRequests != 1 {
		t.Fatalf("global token usage = %+v", globalUsage)
	}
	if len(guildUsage) != 1 || guildUsage[0].GuildID != 1 ||
		guildUsage[0].TotalTokens != 120 {
		t.Fatalf("guild token usage = %+v", guildUsage)
	}
}

func TestEvaluateGrayBatchRespectsDailyBudgetAndResetsNextDay(t *testing.T) {
	ctx := context.Background()
	st := openJudgeStore(t)
	clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	client := &fakeLLM{enabled: true}
	client.handler = func(req llm.Request, _ int) (llm.Response, error) {
		decoded := decodePrompt(t, req)
		results := make([]map[string]any, 0, len(decoded.Jobs))
		for _, item := range decoded.Jobs {
			results = append(results, map[string]any{
				"id":         item.ID,
				"relevant":   true,
				"confidence": 0.8,
				"reason":     "ok",
			})
		}
		return llm.Response{Text: resultJSON(t, results), Provider: "fake"}, nil
	}
	j := New(st, client, Config{
		MaxBatch:          2,
		DailyBudget:       10,
		GlobalDailyBudget: 1,
		Clock:             clock,
		Logger:            discardLogger(),
	})
	jobs := []GrayJob{
		grayJob("1", "Backend 1", "backend uno"),
		grayJob("2", "Backend 2", "backend dos"),
		grayJob("3", "Backend 3", "backend tres"),
	}

	verdicts, err := j.EvaluateGrayBatch(ctx, 1, "resumen", judgeRules(), jobs)
	if !errors.Is(err, ErrDailyBudgetExhausted) {
		t.Fatalf("EvaluateGrayBatch() error = %v, want ErrDailyBudgetExhausted", err)
	}
	if got := client.callCount(); got != 1 {
		t.Fatalf("LLM calls = %d, want 1 (daily budget)", got)
	}
	if len(verdicts) != 2 {
		t.Fatalf("verdicts len = %d, want 2 from the first batch", len(verdicts))
	}
	usage, err := st.GetDailyUsage(ctx, "2026-12-26", store.UsageScopeRelevanceJudge)
	if err != nil {
		t.Fatalf("GetDailyUsage() error = %v", err)
	}
	if usage != 1 {
		t.Fatalf("daily usage = %d, want 1", usage)
	}

	// Next UTC day: budget resets, the two cached jobs cost 0 calls and the
	// third one is finally evaluated by the LLM.
	clock.Advance(24 * time.Hour)
	verdicts, err = j.EvaluateGrayBatch(ctx, 1, "resumen", judgeRules(), jobs)
	if err != nil {
		t.Fatalf("next day EvaluateGrayBatch() error = %v", err)
	}
	if got := client.callCount(); got != 2 {
		t.Fatalf("LLM calls next day = %d, want 2", got)
	}
	if len(verdicts) != 3 {
		t.Fatalf("next day verdicts len = %d, want 3", len(verdicts))
	}
	cached := 0
	for _, verdict := range verdicts {
		if verdict.FromCache {
			cached++
		}
	}
	if cached != 2 {
		t.Fatalf("cached verdicts = %d, want 2", cached)
	}
}

func TestEvaluateGrayBatchEnforcesPerGuildAndGlobalBudgets(t *testing.T) {
	ctx := context.Background()
	st := openJudgeStore(t)
	clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	client := &fakeLLM{enabled: true}
	client.handler = func(req llm.Request, _ int) (llm.Response, error) {
		decoded := decodePrompt(t, req)
		results := make([]map[string]any, 0, len(decoded.Jobs))
		for _, item := range decoded.Jobs {
			results = append(results, map[string]any{
				"id":         item.ID,
				"relevant":   true,
				"confidence": 0.8,
				"reason":     "ok",
			})
		}
		return llm.Response{Text: resultJSON(t, results), Provider: "fake"}, nil
	}
	j := New(st, client, Config{
		DailyBudget:       1,
		GlobalDailyBudget: 2,
		Clock:             clock,
		Logger:            discardLogger(),
	})

	first := []GrayJob{grayJob("1", "Backend 1", "backend uno")}
	second := []GrayJob{grayJob("2", "Backend 2", "backend dos")}
	third := []GrayJob{grayJob("3", "Backend 3", "backend tres")}
	if _, err := j.EvaluateGrayBatch(ctx, 10, "resumen", judgeRules(), first); err != nil {
		t.Fatalf("first guild 10 call: %v", err)
	}
	if _, err := j.EvaluateGrayBatch(ctx, 10, "resumen", judgeRules(), second); !errors.Is(err, ErrDailyBudgetExhausted) {
		t.Fatalf("second guild 10 call error = %v, want per-guild daily budget exhausted", err)
	}
	if _, err := j.EvaluateGrayBatch(ctx, 20, "resumen", judgeRules(), second); err != nil {
		t.Fatalf("first guild 20 call: %v", err)
	}
	if _, err := j.EvaluateGrayBatch(ctx, 30, "resumen", judgeRules(), third); !errors.Is(err, ErrDailyBudgetExhausted) {
		t.Fatalf("guild 30 call error = %v, want global daily budget exhausted", err)
	}
	if got := client.callCount(); got != 2 {
		t.Fatalf("LLM calls = %d, want 2", got)
	}

	for _, scope := range []struct {
		name string
		want int64
	}{
		{name: store.UsageScopeRelevanceJudge, want: 2},
		{name: store.GuildRelevanceJudgeUsageScope(10), want: 1},
		{name: store.GuildRelevanceJudgeUsageScope(20), want: 1},
		{name: store.GuildRelevanceJudgeUsageScope(30), want: 0},
	} {
		usage, err := st.GetDailyUsage(ctx, "2026-12-26", scope.name)
		if err != nil {
			t.Fatalf("GetDailyUsage(%q): %v", scope.name, err)
		}
		if usage != scope.want {
			t.Errorf("daily usage %q = %d, want %d", scope.name, usage, scope.want)
		}
	}
}

func TestEvaluateGrayBatchFallsBackOnInvalidResponseAndErrors(t *testing.T) {
	tests := []struct {
		name     string
		response string
		callErr  error
	}{
		{name: "empty", response: ""},
		{name: "not json", response: "esto no es json"},
		{name: "missing relevant", response: `{"results":[{"id":"1","confidence":0.5,"reason":"ok"}]}`},
		{name: "unknown field", response: `{"results":[{"id":"1","relevant":true,"confidence":0.5,"reason":"ok","extra":1}]}`},
		{name: "confidence out of range", response: `{"results":[{"id":"1","relevant":true,"confidence":1.5,"reason":"ok"}]}`},
		{name: "missing id", response: `{"results":[{"id":"1","relevant":true,"confidence":0.5,"reason":"ok"}]}`},
		{name: "duplicate id", response: `{"results":[{"id":"1","relevant":true,"confidence":0.5,"reason":"ok"},{"id":"1","relevant":false,"confidence":0.4,"reason":"no"}]}`},
		{name: "llm error", callErr: errors.New("timeout")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			st := openJudgeStore(t)
			clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
			client := &fakeLLM{enabled: true}
			client.handler = func(llm.Request, int) (llm.Response, error) {
				if tt.callErr != nil {
					return llm.Response{}, tt.callErr
				}
				return llm.Response{Text: tt.response, Provider: "fake"}, nil
			}
			j := New(st, client, Config{Clock: clock, Logger: discardLogger()})
			jobs := []GrayJob{
				grayJob("1", "Backend 1", "backend uno"),
				grayJob("2", "Backend 2", "backend dos"),
			}
			verdicts, err := j.EvaluateGrayBatch(ctx, 1, "resumen", judgeRules(), jobs)
			if err == nil {
				t.Fatal("EvaluateGrayBatch() error = nil, want fallback error")
			}
			if len(verdicts) != 0 {
				t.Fatalf("verdicts = %+v, want none on failed batch", verdicts)
			}
			if tt.callErr == nil && !errors.Is(err, ErrInvalidResponse) {
				t.Fatalf("error = %v, want ErrInvalidResponse", err)
			}
			cached, cacheErr := st.GetRelevanceCache(
				ctx, ComputeJobHash(jobs[0].Job), ComputeKeywordsHash([]string{"backend"}),
			)
			if cacheErr != nil {
				t.Fatalf("GetRelevanceCache() error = %v", cacheErr)
			}
			if cached != nil {
				t.Fatalf("cache entry = %+v, want none after invalid response", cached)
			}
		})
	}
}

func TestEvaluateGrayBatchWithoutLLMIsCacheOnly(t *testing.T) {
	ctx := context.Background()
	st := openJudgeStore(t)
	client := &fakeLLM{enabled: false}
	j := New(st, client, Config{Logger: discardLogger()})
	verdicts, err := j.EvaluateGrayBatch(
		ctx, 1, "resumen", judgeRules(), []GrayJob{grayJob("1", "Backend", "backend")},
	)
	if err != nil {
		t.Fatalf("EvaluateGrayBatch() error = %v", err)
	}
	if len(verdicts) != 0 {
		t.Fatalf("verdicts = %+v, want none without LLM", verdicts)
	}
	if got := client.callCount(); got != 0 {
		t.Fatalf("LLM calls = %d, want 0", got)
	}
}
