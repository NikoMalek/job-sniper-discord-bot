package profiler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/llm"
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

func (c *fakeClock) Set(at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = at.UTC()
}

type fakeStore struct {
	mu         sync.Mutex
	clock      *fakeClock
	configs    map[int64]store.GuildMonitorConfig
	profiles   map[int64]store.KeywordProfile
	terms      map[string]store.TermScore
	guildTerms map[int64]map[string]store.TermScore
	usage      map[string]int64
	tokenUsage []store.DailyLLMTokenUsage
}

func newFakeStore(clock *fakeClock) *fakeStore {
	return &fakeStore{
		clock:      clock,
		configs:    make(map[int64]store.GuildMonitorConfig),
		profiles:   make(map[int64]store.KeywordProfile),
		terms:      make(map[string]store.TermScore),
		guildTerms: make(map[int64]map[string]store.TermScore),
		usage:      make(map[string]int64),
	}
}

func (s *fakeStore) now() time.Time {
	if s.clock == nil {
		return time.Now().UTC()
	}
	return s.clock.Now().UTC()
}

func (s *fakeStore) setConfig(guildID int64, keywords ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	configs := append([]string(nil), keywords...)
	s.configs[guildID] = store.GuildMonitorConfig{GuildID: guildID, Keywords: configs}
}

func (s *fakeStore) getProfile(guildID int64) (store.KeywordProfile, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	profile, ok := s.profiles[guildID]
	return profile, ok
}

func (s *fakeStore) getGuildTerms(guildID int64) map[string]store.TermScore {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]store.TermScore)
	for term, score := range s.guildTerms[guildID] {
		result[term] = score
	}
	return result
}

func (s *fakeStore) getTerm(term string) (store.TermScore, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	score, ok := s.terms[strings.ToLower(strings.TrimSpace(term))]
	return score, ok
}

func (s *fakeStore) putTerm(score store.TermScore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	score.Term = strings.ToLower(strings.TrimSpace(score.Term))
	s.terms[score.Term] = score
}

func (s *fakeStore) usageCount(day, scope string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usage[day+"|"+scope]
}

func (s *fakeStore) tokenUsageRecords() []store.DailyLLMTokenUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]store.DailyLLMTokenUsage(nil), s.tokenUsage...)
}

func (s *fakeStore) GetMonitorConfigs(ctx context.Context) ([]store.GuildMonitorConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]int64, 0, len(s.configs))
	for id, cfg := range s.configs {
		if len(cfg.Keywords) == 0 {
			continue
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	result := make([]store.GuildMonitorConfig, 0, len(ids))
	for _, id := range ids {
		cfg := s.configs[id]
		cfg.Keywords = append([]string(nil), cfg.Keywords...)
		result = append(result, cfg)
	}
	return result, nil
}

func (s *fakeStore) GetGuildConfig(ctx context.Context, guildID int64) (store.GuildMonitorConfig, error) {
	if err := ctx.Err(); err != nil {
		return store.GuildMonitorConfig{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg, ok := s.configs[guildID]
	if !ok {
		return store.GuildMonitorConfig{GuildID: guildID}, nil
	}
	cfg.Keywords = append([]string(nil), cfg.Keywords...)
	return cfg, nil
}

func (s *fakeStore) GetGuildKeywordProfile(ctx context.Context, guildID int64) (*store.KeywordProfile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	profile, ok := s.profiles[guildID]
	if !ok {
		return nil, nil
	}
	copied := profile
	return &copied, nil
}

func (s *fakeStore) SaveGuildKeywordProfile(ctx context.Context, profile store.KeywordProfile) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if profile.UpdatedAt.IsZero() {
		profile.UpdatedAt = s.now()
	}
	s.profiles[profile.GuildID] = profile
	return nil
}

func (s *fakeStore) MarkGuildProfileDirty(
	ctx context.Context, guildID int64, keywordsHash string, recomputeAfter time.Time,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	profile, ok := s.profiles[guildID]
	if !ok {
		profile = store.KeywordProfile{GuildID: guildID}
	}
	profile.KeywordsHash = keywordsHash
	profile.Status = store.ProfileStatusPending
	profile.RecomputeAfter = recomputeAfter
	profile.UpdatedAt = s.now()
	s.profiles[guildID] = profile
	return nil
}

func (s *fakeStore) MarkGuildProfileFailed(
	ctx context.Context, guildID int64, lastError string, recomputeAfter time.Time,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	profile, ok := s.profiles[guildID]
	if !ok {
		return store.ErrNotFound
	}
	profile.Status = store.ProfileStatusFailed
	profile.LastError = lastError
	profile.Attempts++
	profile.RecomputeAfter = recomputeAfter
	profile.UpdatedAt = s.now()
	s.profiles[guildID] = profile
	return nil
}

func (s *fakeStore) ListDueKeywordProfiles(
	ctx context.Context, now time.Time, limit int,
) ([]store.KeywordProfile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit < 1 {
		return nil, errors.New("limit must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	due := make([]store.KeywordProfile, 0)
	for _, profile := range s.profiles {
		if profile.Status != store.ProfileStatusPending && profile.Status != store.ProfileStatusFailed {
			continue
		}
		if !profile.RecomputeAfter.IsZero() && profile.RecomputeAfter.After(now) {
			continue
		}
		due = append(due, profile)
	}
	sort.Slice(due, func(i, j int) bool {
		leftZero := due[i].RecomputeAfter.IsZero()
		rightZero := due[j].RecomputeAfter.IsZero()
		if leftZero != rightZero {
			return leftZero
		}
		if !due[i].RecomputeAfter.Equal(due[j].RecomputeAfter) {
			return due[i].RecomputeAfter.Before(due[j].RecomputeAfter)
		}
		return due[i].GuildID < due[j].GuildID
	})
	if len(due) > limit {
		due = due[:limit]
	}
	return due, nil
}

func (s *fakeStore) RequeueProfilesForNewDay(
	ctx context.Context, newDayStart time.Time,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int64
	for id, profile := range s.profiles {
		if profile.Status != store.ProfileStatusPending && profile.Status != store.ProfileStatusFailed {
			continue
		}
		if !profile.RecomputeAfter.IsZero() && !profile.RecomputeAfter.Before(newDayStart) {
			continue
		}
		profile.RecomputeAfter = newDayStart
		profile.UpdatedAt = newDayStart
		s.profiles[id] = profile
		count++
	}
	return count, nil
}

func (s *fakeStore) GetTermScores(
	ctx context.Context, terms []string,
) (map[string]store.TermScore, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make(map[string]store.TermScore)
	for _, term := range terms {
		key := strings.ToLower(strings.TrimSpace(term))
		if score, ok := s.terms[key]; ok {
			result[key] = score
		}
	}
	return result, nil
}

func (s *fakeStore) PutTermScore(ctx context.Context, score store.TermScore) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := strings.ToLower(strings.TrimSpace(score.Term))
	score.Term = key
	if score.UpdatedAt.IsZero() {
		score.UpdatedAt = s.now()
	}
	s.terms[key] = score
	return nil
}

func (s *fakeStore) GetGuildProfileTerms(
	ctx context.Context, guildID int64,
) ([]store.TermScore, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	terms := s.guildTerms[guildID]
	result := make([]store.TermScore, 0, len(terms))
	for _, score := range terms {
		result = append(result, score)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Term < result[j].Term })
	return result, nil
}

func (s *fakeStore) ReplaceGuildProfileTerms(
	ctx context.Context, guildID int64, scores []store.TermScore,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	replacement := make(map[string]store.TermScore, len(scores))
	for _, score := range scores {
		key := strings.ToLower(strings.TrimSpace(score.Term))
		score.Term = key
		replacement[key] = score
	}
	s.guildTerms[guildID] = replacement
	return nil
}

func (s *fakeStore) GetDailyUsage(ctx context.Context, dayUTC, scope string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usage[dayUTC+"|"+scope], nil
}

func (s *fakeStore) IncrementDailyUsage(
	ctx context.Context, dayUTC, scope string, delta int,
) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := dayUTC + "|" + scope
	s.usage[key] += int64(delta)
	return s.usage[key], nil
}

func (s *fakeStore) RecordDailyLLMTokenUsage(
	ctx context.Context,
	dayUTC string,
	guildID int64,
	feature, provider, model string,
	usage store.LLMTokenUsage,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	reported := int64(0)
	if usage.Reported {
		reported = 1
	}
	s.tokenUsage = append(s.tokenUsage, store.DailyLLMTokenUsage{
		DayUTC:           dayUTC,
		GuildID:          guildID,
		Feature:          feature,
		Provider:         provider,
		Model:            model,
		Requests:         1,
		ReportedRequests: reported,
		PromptTokens:     usage.PromptTokens,
		CompletionTokens: usage.CompletionTokens,
		TotalTokens:      usage.TotalTokens,
	})
	return nil
}

type fakeLLM struct {
	mu      sync.Mutex
	enabled bool
	calls   []llm.Request
	handler func(req llm.Request, callIndex int) (llm.Response, error)
}

func newFakeLLM(handler func(req llm.Request, callIndex int) (llm.Response, error)) *fakeLLM {
	return &fakeLLM{enabled: true, handler: handler}
}

func (f *fakeLLM) Enabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled
}

func (f *fakeLLM) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	f.mu.Lock()
	f.calls = append(f.calls, req)
	callIndex := len(f.calls)
	handler := f.handler
	f.mu.Unlock()
	if handler != nil {
		return handler(req, callIndex)
	}
	payload := decodePromptRequest(nil, req)
	terms := make(map[string]promptTerm, len(payload.NewTerms))
	for _, term := range payload.NewTerms {
		terms[term] = promptTerm{Weight: "high", Policy: "normal", Reason: "score llm"}
	}
	body, _ := json.Marshal(profileResponse{
		Summary: "Perfil LLM para " + strings.Join(payload.Keywords, ", "),
		Terms:   terms,
	})
	return llm.Response{
		Text:     string(body),
		Provider: "fake",
		Model:    "fake-model",
		Usage:    llm.TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, Reported: true},
	}, nil
}

func (f *fakeLLM) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeLLM) request(index int) llm.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[index]
}

func makeLLMResponse(t *testing.T, summary string, terms map[string]promptTerm) llm.Response {
	t.Helper()
	body, err := json.Marshal(profileResponse{Summary: summary, Terms: terms})
	if err != nil {
		t.Fatalf("marshal fake llm response: %v", err)
	}
	return llm.Response{Text: string(body), Provider: "fake", Model: "fake-model"}
}

func decodePromptRequest(t *testing.T, req llm.Request) profilePrompt {
	if t != nil {
		t.Helper()
	}
	var payload profilePrompt
	if err := json.Unmarshal([]byte(req.UserPrompt), &payload); err != nil {
		if t != nil {
			t.Fatalf("decode prompt request %q: %v", req.UserPrompt, err)
		}
		return profilePrompt{}
	}
	return payload
}

func markDirty(
	t *testing.T, p *KeywordProfiler, st *fakeStore, guildID int64, keywords ...string,
) {
	t.Helper()
	st.setConfig(guildID, keywords...)
	if err := p.MarkDirty(context.Background(), guildID, keywords); err != nil {
		t.Fatalf("MarkDirty() unexpected error: %v", err)
	}
}

func TestComputeKeywordsHashNormalizesSortsAndDeduplicates(t *testing.T) {
	first := ComputeKeywordsHash([]string{" Backend ", "CLOUD", "backend", "dev ops"})
	second := ComputeKeywordsHash([]string{"cloud", "dev ops", "backend"})
	if first != second {
		t.Fatalf("hashes differ for equivalent keyword sets: %q vs %q", first, second)
	}
	if len(first) != 64 {
		t.Fatalf("hash length = %d, want 64 hex chars", len(first))
	}
	different := ComputeKeywordsHash([]string{"backend", "cloud"})
	if first == different {
		t.Fatal("different keyword sets produced the same hash")
	}
	if ComputeKeywordsHash(nil) == "" || ComputeKeywordsHash([]string{"  ", "***"}) == "" {
		t.Fatal("empty keyword sets should still produce a stable non-empty hash")
	}
}

func TestHeuristicTermScoreAndSummary(t *testing.T) {
	titleOnly := map[string]struct{}{
		"it": {}, "ti": {}, "qa": {}, "go": {}, "ia": {},
	}
	contextRequired := map[string]struct{}{
		"desarrollo": {},
	}
	normal := map[string]struct{}{
		"backend": {},
	}
	cases := []struct {
		term       string
		wantWeight string
		wantPolicy string
	}{
		{term: "backend", wantWeight: store.TermWeightMedium, wantPolicy: store.TermPolicyNormal},
		{term: "IT", wantWeight: store.TermWeightLow, wantPolicy: store.TermPolicyTitleOnly},
		{term: "qa", wantWeight: store.TermWeightLow, wantPolicy: store.TermPolicyTitleOnly},
		{term: "desarrollo", wantWeight: store.TermWeightLow, wantPolicy: store.TermPolicyContextRequired},
		{term: "ingeniero backend", wantWeight: store.TermWeightHigh, wantPolicy: store.TermPolicyNormal},
	}
	for _, testCase := range cases {
		score := HeuristicTermScore(testCase.term, titleOnly, contextRequired, normal)
		if score.Weight != testCase.wantWeight || score.Policy != testCase.wantPolicy {
			t.Errorf("HeuristicTermScore(%q) = %s/%s, want %s/%s",
				testCase.term, score.Weight, score.Policy, testCase.wantWeight, testCase.wantPolicy)
		}
		if score.Source != store.TermSourceHeuristic {
			t.Errorf("HeuristicTermScore(%q).Source = %q, want heuristic", testCase.term, score.Source)
		}
	}

	summaryA := HeuristicSummary([]string{"backend", "cloud", "backend"})
	summaryB := HeuristicSummary([]string{"cloud", "backend"})
	if summaryA == "" || summaryA != summaryB {
		t.Fatalf("HeuristicSummary not deterministic/non-empty: %q vs %q", summaryA, summaryB)
	}
	if !strings.Contains(summaryA, "backend") || !strings.Contains(summaryA, "cloud") {
		t.Fatalf("HeuristicSummary = %q, want keyword names", summaryA)
	}
	if utf8.RuneCountInString(summaryA) > maxSummaryRunes {
		t.Fatalf("HeuristicSummary length = %d, want <= %d", utf8.RuneCountInString(summaryA), maxSummaryRunes)
	}
	if HeuristicSummary(nil) == "" {
		t.Fatal("HeuristicSummary(nil) should not be empty")
	}
}

func TestMarkDirtyDebouncesRapidEdits(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	st := newFakeStore(clock)
	client := newFakeLLM(nil)
	p := NewKeywordProfiler(st, client, Config{Clock: clock, Debounce: 90 * time.Second}, nil, nil, nil)

	markDirty(t, p, st, 1, "backend")
	profile, ok := st.getProfile(1)
	if !ok || profile.Status != store.ProfileStatusPending {
		t.Fatalf("profile after first MarkDirty = %+v (ok=%t), want pending", profile, ok)
	}
	wantFirst := start.Add(90 * time.Second)
	if !profile.RecomputeAfter.Equal(wantFirst) {
		t.Fatalf("first recompute_after = %v, want %v", profile.RecomputeAfter, wantFirst)
	}

	clock.Advance(30 * time.Second)
	markDirty(t, p, st, 1, "backend", "cloud")
	profile, _ = st.getProfile(1)
	wantSecond := start.Add(30*time.Second + 90*time.Second)
	if profile.Status != store.ProfileStatusPending || !profile.RecomputeAfter.Equal(wantSecond) {
		t.Fatalf("profile after second MarkDirty = %+v, want pending at %v", profile, wantSecond)
	}
	if profile.KeywordsHash != ComputeKeywordsHash([]string{"backend", "cloud"}) {
		t.Fatalf("profile hash = %q, want latest keywords hash", profile.KeywordsHash)
	}

	clock.Advance(60 * time.Second) // start+90s, still inside debounce of latest edit.
	processed, err := p.ProcessPending(ctx, 5)
	if err != nil {
		t.Fatalf("ProcessPending() unexpected error: %v", err)
	}
	if processed != 0 || client.callCount() != 0 {
		t.Fatalf("inside debounce processed=%d calls=%d, want 0/0", processed, client.callCount())
	}

	clock.Advance(30 * time.Second) // start+120s.
	processed, err = p.ProcessPending(ctx, 5)
	if err != nil {
		t.Fatalf("ProcessPending() after debounce unexpected error: %v", err)
	}
	if processed != 1 || client.callCount() != 1 {
		t.Fatalf("after debounce processed=%d calls=%d, want 1/1", processed, client.callCount())
	}
	payload := decodePromptRequest(t, client.request(0))
	if strings.Join(payload.Keywords, ",") != "backend,cloud" {
		t.Fatalf("LLM prompt keywords = %v, want latest backend,cloud", payload.Keywords)
	}
	profile, _ = st.getProfile(1)
	if profile.Status != store.ProfileStatusLLMReady {
		t.Fatalf("profile status = %q, want llm_ready", profile.Status)
	}
	usage := st.tokenUsageRecords()
	if len(usage) != 1 || usage[0].GuildID != 1 ||
		usage[0].Feature != store.LLMUsageFeatureKeywordProfiler {
		t.Fatalf("token usage records = %+v, want one per-guild profiler record", usage)
	}
	if !profile.RecomputeAfter.IsZero() {
		t.Fatalf("llm_ready profile recompute_after = %v, want zero", profile.RecomputeAfter)
	}
}

func TestMarkDirtyAppliesGlobalCacheAndHeuristicImmediately(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	st := newFakeStore(clock)
	st.putTerm(store.TermScore{
		Term:           "backend",
		Weight:         store.TermWeightHigh,
		Policy:         store.TermPolicyNormal,
		Reason:         "cache global",
		Source:         store.TermSourceLLM,
		ProfileVersion: 1,
		UpdatedAt:      start,
	})
	client := newFakeLLM(nil)
	p := NewKeywordProfiler(st, client, Config{Clock: clock}, nil, nil, nil)

	markDirty(t, p, st, 10, "backend", "cloud")
	terms := st.getGuildTerms(10)
	if terms["backend"].Weight != store.TermWeightHigh || terms["backend"].Reason != "cache global" {
		t.Fatalf("backend base term = %+v, want global cache score", terms["backend"])
	}
	if terms["cloud"].Weight != store.TermWeightMedium ||
		terms["cloud"].Source != store.TermSourceHeuristic {
		t.Fatalf("cloud base term = %+v, want Go heuristic base", terms["cloud"])
	}
	cachedCloud, ok := st.getTerm("cloud")
	if !ok || cachedCloud.Source != store.TermSourceHeuristic {
		t.Fatalf("heuristic cloud score was not cached globally: %+v (ok=%t)", cachedCloud, ok)
	}

	rules, summary := p.BuildRules(ctx, 10, []string{"backend", "cloud"})
	if len(rules) != 2 || rules[0].Weight != "high" || rules[1].Weight != "medium" {
		t.Fatalf("BuildRules() rules = %+v, want cached high + heuristic medium", rules)
	}
	if summary != HeuristicSummary([]string{"backend", "cloud"}) {
		t.Fatalf("summary while pending = %q, want heuristic fallback", summary)
	}
	if client.callCount() != 0 {
		t.Fatalf("MarkDirty/BuildRules made %d LLM calls, want 0", client.callCount())
	}
}

func TestProcessPendingCachesByKeywordsHashAndProfileVersion(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	st := newFakeStore(clock)
	client := newFakeLLM(nil)
	p := NewKeywordProfiler(st, client, Config{
		Clock:    clock,
		Debounce: 10 * time.Second,
	}, nil, nil, nil)

	markDirty(t, p, st, 1, "backend", "cloud")
	clock.Advance(11 * time.Second)
	processed, err := p.ProcessPending(ctx, 5)
	if err != nil || processed != 1 {
		t.Fatalf("ProcessPending() = %d, %v; want 1, nil", processed, err)
	}
	profile, _ := st.getProfile(1)
	firstSummary := profile.Summary
	if client.callCount() != 1 || profile.Status != store.ProfileStatusLLMReady {
		t.Fatalf("initial profile = %+v, calls = %d", profile, client.callCount())
	}

	// Reordering/casing yields the same keywords_hash: MarkDirty is a no-op.
	markDirty(t, p, st, 1, "CLOUD", " Backend ")
	if client.callCount() != 1 {
		t.Fatalf("MarkDirty same hash called LLM; calls = %d", client.callCount())
	}
	clock.Advance(time.Minute)
	processed, err = p.ProcessPending(ctx, 5)
	if err != nil || processed != 0 || client.callCount() != 1 {
		t.Fatalf("repeated hash ProcessPending = %d, %v, calls=%d; want 0, nil, 1",
			processed, err, client.callCount())
	}
	profile, _ = st.getProfile(1)
	if profile.Summary != firstSummary || profile.Status != store.ProfileStatusLLMReady {
		t.Fatalf("profile changed on cached hash: %+v", profile)
	}

	// Bumping profile_version invalidates the cached profile.
	pNewVersion := NewKeywordProfiler(st, client, Config{
		Clock:          clock,
		Debounce:       10 * time.Second,
		ProfileVersion: 2,
	}, nil, nil, nil)
	markDirty(t, pNewVersion, st, 1, "backend", "cloud")
	profile, _ = st.getProfile(1)
	if profile.Status != store.ProfileStatusPending {
		t.Fatalf("version bump profile status = %q, want pending", profile.Status)
	}
	clock.Advance(11 * time.Second)
	processed, err = pNewVersion.ProcessPending(ctx, 5)
	if err != nil || processed != 1 || client.callCount() != 2 {
		t.Fatalf("version bump ProcessPending = %d, %v, calls=%d; want 1, nil, 2",
			processed, err, client.callCount())
	}
	profile, _ = st.getProfile(1)
	if profile.ProfileVersion != 2 || profile.Status != store.ProfileStatusLLMReady {
		t.Fatalf("profile after version bump = %+v, want llm_ready v2", profile)
	}
}

func TestGlobalTermCacheAvoidsReevaluatingTermInSecondGuild(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	st := newFakeStore(clock)
	client := newFakeLLM(func(req llm.Request, callIndex int) (llm.Response, error) {
		payload := decodePromptRequest(t, req)
		terms := make(map[string]promptTerm)
		for _, term := range payload.NewTerms {
			weight := "medium"
			reason := "score " + term
			if term == "backend" {
				weight = "high"
				reason = "backend cacheado"
			}
			terms[term] = promptTerm{Weight: weight, Policy: "normal", Reason: reason}
		}
		return makeLLMResponse(t, "Resumen "+strings.Join(payload.Keywords, "+"), terms), nil
	})
	p := NewKeywordProfiler(st, client, Config{
		Clock:    clock,
		Debounce: 10 * time.Second,
	}, nil, nil, nil)

	markDirty(t, p, st, 1, "backend")
	clock.Advance(11 * time.Second)
	if _, err := p.ProcessPending(ctx, 5); err != nil {
		t.Fatalf("ProcessPending guild 1 unexpected error: %v", err)
	}
	globalBackend, ok := st.getTerm("backend")
	if !ok || globalBackend.Source != store.TermSourceLLM || globalBackend.Weight != store.TermWeightHigh {
		t.Fatalf("global backend cache = %+v (ok=%t), want llm high", globalBackend, ok)
	}

	markDirty(t, p, st, 2, "backend", "cloud")
	clock.Advance(11 * time.Second)
	if _, err := p.ProcessPending(ctx, 5); err != nil {
		t.Fatalf("ProcessPending guild 2 unexpected error: %v", err)
	}
	if client.callCount() != 2 {
		t.Fatalf("LLM calls = %d, want 2 (one per guild summary)", client.callCount())
	}
	secondPayload := decodePromptRequest(t, client.request(1))
	if strings.Join(secondPayload.NewTerms, ",") != "cloud" {
		t.Fatalf("guild 2 new_terms = %v, want only cloud (backend from global cache)", secondPayload.NewTerms)
	}
	if _, present := secondPayload.CachedTerms["backend"]; !present {
		t.Fatalf("guild 2 cached_terms = %+v, want backend present", secondPayload.CachedTerms)
	}

	terms := st.getGuildTerms(2)
	if terms["backend"].Weight != store.TermWeightHigh || terms["backend"].Reason != "backend cacheado" {
		t.Fatalf("guild 2 backend term = %+v, want cached global score", terms["backend"])
	}
	if terms["cloud"].Weight != store.TermWeightMedium || terms["cloud"].Reason != "score cloud" {
		t.Fatalf("guild 2 cloud term = %+v, want new LLM score", terms["cloud"])
	}
	rules, summary := p.BuildRules(ctx, 2, []string{"backend", "cloud"})
	if summary != "Resumen backend+cloud" {
		t.Fatalf("summary = %q, want LLM summary", summary)
	}
	if len(rules) != 2 || rules[0].Weight != "high" || rules[1].Weight != "medium" {
		t.Fatalf("rules = %+v, want high backend and medium cloud", rules)
	}
}

func TestGuildHourlyLimitUsesHeuristicAndRetriesAfterWindow(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	st := newFakeStore(clock)
	client := newFakeLLM(nil)
	p := NewKeywordProfiler(st, client, Config{
		Clock:            clock,
		Debounce:         10 * time.Second,
		GuildHourlyLimit: 2,
		DailyBudget:      10,
	}, nil, nil, nil)

	firstCallAt := start.Add(11 * time.Second)
	for index := 1; index <= 2; index++ {
		markDirty(t, p, st, 7, fmt.Sprintf("rol%d", index))
		clock.Advance(11 * time.Second)
		processed, err := p.ProcessPending(ctx, 5)
		if err != nil || processed != 1 {
			t.Fatalf("call %d ProcessPending() = %d, %v; want 1, nil", index, processed, err)
		}
	}
	if client.callCount() != 2 {
		t.Fatalf("LLM calls after limit = %d, want 2", client.callCount())
	}

	markDirty(t, p, st, 7, "rol3")
	clock.Advance(11 * time.Second)
	processed, err := p.ProcessPending(ctx, 5)
	if err != nil {
		t.Fatalf("blocked ProcessPending() unexpected error: %v", err)
	}
	if processed != 0 || client.callCount() != 2 {
		t.Fatalf("blocked ProcessPending() = %d, calls=%d; want 0, 2", processed, client.callCount())
	}
	profile, _ := st.getProfile(7)
	wantRetry := firstCallAt.Add(time.Hour)
	if profile.Status != store.ProfileStatusPending || !profile.RecomputeAfter.Equal(wantRetry) {
		t.Fatalf("blocked profile = %+v, want pending until %v", profile, wantRetry)
	}
	rules, summary := p.BuildRules(ctx, 7, []string{"rol3"})
	if len(rules) != 1 || rules[0].Weight != "medium" || summary != HeuristicSummary([]string{"rol3"}) {
		t.Fatalf("blocked BuildRules() = %+v, %q; want heuristic fallback", rules, summary)
	}

	clock.Set(wantRetry)
	processed, err = p.ProcessPending(ctx, 5)
	if err != nil || processed != 1 || client.callCount() != 3 {
		t.Fatalf("after hourly window ProcessPending() = %d, %v, calls=%d; want 1, nil, 3",
			processed, err, client.callCount())
	}
	profile, _ = st.getProfile(7)
	if profile.Status != store.ProfileStatusLLMReady || !profile.RecomputeAfter.IsZero() {
		t.Fatalf("profile after retry = %+v, want llm_ready", profile)
	}
}

func TestDailyBudgetExhaustedDefersToNextUTCMidnightAndRetries(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	nextDay := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	st := newFakeStore(clock)
	client := newFakeLLM(nil)
	p := NewKeywordProfiler(st, client, Config{
		Clock:       clock,
		Debounce:    10 * time.Second,
		DailyBudget: 1,
	}, nil, nil, nil)

	markDirty(t, p, st, 1, "backend")
	markDirty(t, p, st, 2, "cloud")
	clock.Advance(11 * time.Second)
	processed, err := p.ProcessPending(ctx, 10)
	if err != nil {
		t.Fatalf("ProcessPending() unexpected error: %v", err)
	}
	if processed != 1 || client.callCount() != 1 {
		t.Fatalf("first ProcessPending() = %d, calls=%d; want 1, 1", processed, client.callCount())
	}
	first, _ := st.getProfile(1)
	second, _ := st.getProfile(2)
	if first.Status != store.ProfileStatusLLMReady {
		t.Fatalf("guild 1 profile = %+v, want llm_ready", first)
	}
	if second.Status != store.ProfileStatusPending || !second.RecomputeAfter.Equal(nextDay) {
		t.Fatalf("guild 2 profile = %+v, want pending until next UTC day %v", second, nextDay)
	}
	if !strings.Contains(second.LastError, "budget") {
		t.Fatalf("guild 2 last_error = %q, want budget exhaustion detail", second.LastError)
	}
	_, summary := p.BuildRules(ctx, 2, []string{"cloud"})
	if summary != HeuristicSummary([]string{"cloud"}) {
		t.Fatalf("deferred summary = %q, want heuristic fallback", summary)
	}

	clock.Set(nextDay.Add(-time.Minute))
	processed, err = p.ProcessPending(ctx, 10)
	if err != nil || processed != 0 || client.callCount() != 1 {
		t.Fatalf("before midnight ProcessPending() = %d, %v, calls=%d; want 0, nil, 1",
			processed, err, client.callCount())
	}

	clock.Set(nextDay)
	processed, err = p.ProcessPending(ctx, 10)
	if err != nil {
		t.Fatalf("new day ProcessPending() unexpected error: %v", err)
	}
	if processed != 1 || client.callCount() != 2 {
		t.Fatalf("new day ProcessPending() = %d, calls=%d; want 1, 2", processed, client.callCount())
	}
	second, _ = st.getProfile(2)
	if second.Status != store.ProfileStatusLLMReady || !second.RecomputeAfter.IsZero() {
		t.Fatalf("guild 2 after daily reset = %+v, want llm_ready", second)
	}
	if !strings.Contains(second.Summary, "cloud") {
		t.Fatalf("guild 2 summary = %q, want LLM summary after retry", second.Summary)
	}
}

func TestProviderDailyQuotaExhaustedDefersPendingAndRetriesNextDay(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	nextDay := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	st := newFakeStore(clock)
	client := newFakeLLM(func(req llm.Request, callIndex int) (llm.Response, error) {
		if callIndex == 1 {
			return llm.Response{}, fmt.Errorf("%w: provider quota", llm.ErrDailyQuotaExhausted)
		}
		payload := decodePromptRequest(t, req)
		terms := make(map[string]promptTerm)
		for _, term := range payload.NewTerms {
			terms[term] = promptTerm{Weight: "high", Policy: "normal", Reason: "retry ok"}
		}
		return makeLLMResponse(t, "Resumen tras reset diario", terms), nil
	})
	p := NewKeywordProfiler(st, client, Config{
		Clock:    clock,
		Debounce: 10 * time.Second,
	}, nil, nil, nil)

	markDirty(t, p, st, 5, "backend")
	clock.Advance(11 * time.Second)
	processed, err := p.ProcessPending(ctx, 5)
	if err != nil {
		t.Fatalf("ProcessPending() quota error unexpected: %v", err)
	}
	if processed != 0 || client.callCount() != 1 {
		t.Fatalf("ProcessPending() quota = %d, calls=%d; want 0, 1", processed, client.callCount())
	}
	profile, _ := st.getProfile(5)
	if profile.Status != store.ProfileStatusPending || !profile.RecomputeAfter.Equal(nextDay) {
		t.Fatalf("quota profile = %+v, want pending until %v", profile, nextDay)
	}
	if profile.Attempts != 1 {
		t.Fatalf("quota profile attempts = %d, want 1", profile.Attempts)
	}
	rules, summary := p.BuildRules(ctx, 5, []string{"backend"})
	if len(rules) != 1 || rules[0].Weight != "medium" || summary != HeuristicSummary([]string{"backend"}) {
		t.Fatalf("quota BuildRules() = %+v, %q; want heuristic fallback", rules, summary)
	}

	clock.Set(nextDay)
	processed, err = p.ProcessPending(ctx, 5)
	if err != nil || processed != 1 || client.callCount() != 2 {
		t.Fatalf("new day ProcessPending() = %d, %v, calls=%d; want 1, nil, 2",
			processed, err, client.callCount())
	}
	profile, _ = st.getProfile(5)
	if profile.Status != store.ProfileStatusLLMReady || profile.Summary != "Resumen tras reset diario" {
		t.Fatalf("profile after daily retry = %+v, want llm_ready with LLM summary", profile)
	}
}

func TestNoLLMOrInvalidJSONFallsBackToHeuristic(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	t.Run("disabled llm", func(t *testing.T) {
		clock := newFakeClock(start)
		st := newFakeStore(clock)
		client := newFakeLLM(nil)
		client.enabled = false
		p := NewKeywordProfiler(st, client, Config{Clock: clock, Debounce: 10 * time.Second}, nil, nil, nil)

		markDirty(t, p, st, 1, "backend", "cloud")
		clock.Advance(11 * time.Second)
		processed, err := p.ProcessPending(ctx, 5)
		if err != nil || processed != 1 {
			t.Fatalf("ProcessPending() = %d, %v; want 1, nil", processed, err)
		}
		if client.callCount() != 0 {
			t.Fatalf("disabled LLM called %d times, want 0", client.callCount())
		}
		profile, _ := st.getProfile(1)
		if profile.Status != store.ProfileStatusHeuristic ||
			profile.Summary != HeuristicSummary([]string{"backend", "cloud"}) {
			t.Fatalf("profile = %+v, want heuristic with heuristic summary", profile)
		}
		rules, summary := p.BuildRules(ctx, 1, []string{"backend", "cloud"})
		if len(rules) != 2 || summary != HeuristicSummary([]string{"backend", "cloud"}) {
			t.Fatalf("BuildRules() = %+v, %q; want heuristic rules and summary", rules, summary)
		}
	})

	t.Run("nil client", func(t *testing.T) {
		clock := newFakeClock(start)
		st := newFakeStore(clock)
		p := NewKeywordProfiler(st, nil, Config{Clock: clock, Debounce: 10 * time.Second}, nil, nil, nil)
		markDirty(t, p, st, 1, "backend")
		clock.Advance(11 * time.Second)
		processed, err := p.ProcessPending(ctx, 5)
		if err != nil || processed != 1 {
			t.Fatalf("ProcessPending() = %d, %v; want 1, nil", processed, err)
		}
		profile, _ := st.getProfile(1)
		if profile.Status != store.ProfileStatusHeuristic {
			t.Fatalf("profile status = %q, want heuristic", profile.Status)
		}
	})

	t.Run("invalid json", func(t *testing.T) {
		clock := newFakeClock(start)
		st := newFakeStore(clock)
		client := newFakeLLM(func(req llm.Request, callIndex int) (llm.Response, error) {
			return llm.Response{Text: "esto no es un json", Provider: "fake"}, nil
		})
		p := NewKeywordProfiler(st, client, Config{Clock: clock, Debounce: 10 * time.Second}, nil, nil, nil)

		markDirty(t, p, st, 2, "backend", "cloud")
		clock.Advance(11 * time.Second)
		processed, err := p.ProcessPending(ctx, 5)
		if err != nil || processed != 1 || client.callCount() != 1 {
			t.Fatalf("ProcessPending() = %d, %v, calls=%d; want 1, nil, 1",
				processed, err, client.callCount())
		}
		profile, _ := st.getProfile(2)
		if profile.Status != store.ProfileStatusHeuristic {
			t.Fatalf("profile status = %q, want heuristic fallback", profile.Status)
		}
		if profile.Summary != HeuristicSummary([]string{"backend", "cloud"}) {
			t.Fatalf("summary = %q, want heuristic summary", profile.Summary)
		}
		if !strings.Contains(profile.LastError, "invalid LLM JSON") {
			t.Fatalf("last_error = %q, want invalid JSON detail", profile.LastError)
		}
		_, summary := p.BuildRules(ctx, 2, []string{"backend", "cloud"})
		if summary != HeuristicSummary([]string{"backend", "cloud"}) {
			t.Fatalf("BuildRules summary = %q, want heuristic fallback", summary)
		}
		clock.Advance(time.Minute)
		processed, err = p.ProcessPending(ctx, 5)
		if err != nil || processed != 0 || client.callCount() != 1 {
			t.Fatalf("retry after invalid JSON = %d, %v, calls=%d; want 0, nil, 1 (settled heuristic)",
				processed, err, client.callCount())
		}
	})

	t.Run("sanitizes llm values", func(t *testing.T) {
		clock := newFakeClock(start)
		st := newFakeStore(clock)
		longSummary := strings.Repeat("resumen ", 100)
		longReason := strings.Repeat("motivo ", 100)
		client := newFakeLLM(func(req llm.Request, callIndex int) (llm.Response, error) {
			return makeLLMResponse(t, longSummary, map[string]promptTerm{
				"backend": {Weight: "extreme", Policy: "normal", Reason: "inválido"},
				"cloud":   {Weight: "HIGH", Policy: "title_only", Reason: longReason},
			}), nil
		})
		p := NewKeywordProfiler(st, client, Config{Clock: clock, Debounce: 10 * time.Second}, nil, nil, nil)

		markDirty(t, p, st, 3, "backend", "cloud")
		clock.Advance(11 * time.Second)
		if _, err := p.ProcessPending(ctx, 5); err != nil {
			t.Fatalf("ProcessPending() unexpected error: %v", err)
		}
		profile, _ := st.getProfile(3)
		if utf8.RuneCountInString(profile.Summary) > maxSummaryRunes {
			t.Fatalf("summary length = %d, want <= %d", utf8.RuneCountInString(profile.Summary), maxSummaryRunes)
		}
		terms := st.getGuildTerms(3)
		if terms["backend"].Weight != store.TermWeightMedium ||
			terms["backend"].Policy != store.TermPolicyNormal {
			t.Fatalf("invalid backend values applied: %+v, want heuristic fallback medium/normal", terms["backend"])
		}
		if terms["cloud"].Weight != store.TermWeightHigh ||
			terms["cloud"].Policy != store.TermPolicyTitleOnly {
			t.Fatalf("cloud sanitized score = %+v, want high/title_only", terms["cloud"])
		}
		if utf8.RuneCountInString(terms["cloud"].Reason) > maxReasonRunes {
			t.Fatalf("reason length = %d, want <= %d",
				utf8.RuneCountInString(terms["cloud"].Reason), maxReasonRunes)
		}
	})

	t.Run("provider failure schedules retry with heuristic base", func(t *testing.T) {
		clock := newFakeClock(start)
		st := newFakeStore(clock)
		client := newFakeLLM(func(req llm.Request, callIndex int) (llm.Response, error) {
			if callIndex == 1 {
				return llm.Response{}, fmt.Errorf("%w: circuit open", llm.ErrAllProvidersFailed)
			}
			payload := decodePromptRequest(t, req)
			terms := make(map[string]promptTerm)
			for _, term := range payload.NewTerms {
				terms[term] = promptTerm{Weight: "high", Policy: "normal", Reason: "recovered"}
			}
			return makeLLMResponse(t, "Resumen recuperado", terms), nil
		})
		p := NewKeywordProfiler(st, client, Config{Clock: clock, Debounce: 10 * time.Second}, nil, nil, nil)

		markDirty(t, p, st, 4, "backend")
		clock.Advance(11 * time.Second)
		processed, err := p.ProcessPending(ctx, 5)
		if err != nil || processed != 0 || client.callCount() != 1 {
			t.Fatalf("failed ProcessPending() = %d, %v, calls=%d; want 0, nil, 1",
				processed, err, client.callCount())
		}
		profile, _ := st.getProfile(4)
		wantRetry := start.Add(11*time.Second + 10*time.Second)
		if profile.Status != store.ProfileStatusFailed || !profile.RecomputeAfter.Equal(wantRetry) {
			t.Fatalf("failed profile = %+v, want failed retry at %v", profile, wantRetry)
		}
		rules, summary := p.BuildRules(ctx, 4, []string{"backend"})
		if len(rules) != 1 || rules[0].Weight != "medium" || summary != HeuristicSummary([]string{"backend"}) {
			t.Fatalf("failed BuildRules() = %+v, %q; want heuristic fallback", rules, summary)
		}

		clock.Set(wantRetry)
		processed, err = p.ProcessPending(ctx, 5)
		if err != nil || processed != 1 || client.callCount() != 2 {
			t.Fatalf("retry ProcessPending() = %d, %v, calls=%d; want 1, nil, 2",
				processed, err, client.callCount())
		}
		profile, _ = st.getProfile(4)
		if profile.Status != store.ProfileStatusLLMReady || profile.Summary != "Resumen recuperado" {
			t.Fatalf("profile after retry = %+v, want llm_ready", profile)
		}
	})
}

func TestEnqueueMissingGuildsStaggersBackfill(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	st := newFakeStore(clock)
	st.setConfig(1, "backend")
	st.setConfig(2, "frontend", "react")
	st.setConfig(3, "java")
	st.setConfig(4, "python")

	// Guild 3 is up to date and must stay untouched.
	if err := st.SaveGuildKeywordProfile(ctx, store.KeywordProfile{
		GuildID:        3,
		KeywordsHash:   ComputeKeywordsHash([]string{"java"}),
		ProfileVersion: DefaultProfileVersion,
		Summary:        "perfil existente",
		Status:         store.ProfileStatusLLMReady,
		UpdatedAt:      start,
	}); err != nil {
		t.Fatalf("SaveGuildKeywordProfile() unexpected error: %v", err)
	}
	// Guild 4 has an old profile_version and must be requeued.
	if err := st.SaveGuildKeywordProfile(ctx, store.KeywordProfile{
		GuildID:        4,
		KeywordsHash:   ComputeKeywordsHash([]string{"python"}),
		ProfileVersion: 0,
		Status:         store.ProfileStatusHeuristic,
		UpdatedAt:      start,
	}); err != nil {
		t.Fatalf("SaveGuildKeywordProfile() guild 4 unexpected error: %v", err)
	}

	client := newFakeLLM(nil)
	p := NewKeywordProfiler(st, client, Config{
		Clock:       clock,
		Debounce:    90 * time.Second,
		DailyBudget: 20,
	}, nil, nil, nil)

	queued, err := p.EnqueueMissingGuilds(ctx)
	if err != nil {
		t.Fatalf("EnqueueMissingGuilds() unexpected error: %v", err)
	}
	if queued != 3 {
		t.Fatalf("EnqueueMissingGuilds() = %d, want 3 queued guilds", queued)
	}
	for _, id := range []int64{1, 2, 4} {
		profile, ok := st.getProfile(id)
		if !ok || profile.Status != store.ProfileStatusPending || !profile.RecomputeAfter.Equal(start) {
			t.Fatalf("guild %d profile after enqueue = %+v (ok=%t), want pending due now", id, profile, ok)
		}
	}
	untouched, _ := st.getProfile(3)
	if untouched.Status != store.ProfileStatusLLMReady || untouched.Summary != "perfil existente" {
		t.Fatalf("up-to-date guild 3 was modified: %+v", untouched)
	}

	for tick, wantCalls := range []int{1, 2, 3} {
		processed, err := p.ProcessPending(ctx, 1)
		if err != nil {
			t.Fatalf("tick %d ProcessPending() unexpected error: %v", tick, err)
		}
		if processed != 1 || client.callCount() != wantCalls {
			t.Fatalf("tick %d processed=%d calls=%d, want 1/%d", tick, processed, client.callCount(), wantCalls)
		}
	}
	processed, err := p.ProcessPending(ctx, 1)
	if err != nil || processed != 0 || client.callCount() != 3 {
		t.Fatalf("final tick processed=%d, %v, calls=%d; want 0, nil, 3",
			processed, err, client.callCount())
	}
	for _, id := range []int64{1, 2, 4} {
		profile, _ := st.getProfile(id)
		if profile.Status != store.ProfileStatusLLMReady {
			t.Fatalf("guild %d profile = %+v, want llm_ready after backfill", id, profile)
		}
	}
	untouched, _ = st.getProfile(3)
	if untouched.Status != store.ProfileStatusLLMReady || untouched.Summary != "perfil existente" {
		t.Fatalf("up-to-date guild 3 changed during backfill: %+v", untouched)
	}
}

func TestBuildRulesPrecedenceGuildOverrideGlobalCacheHeuristic(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	st := newFakeStore(clock)

	if err := st.ReplaceGuildProfileTerms(ctx, 9, []store.TermScore{{
		Term:           "backend",
		Weight:         store.TermWeightLow,
		Policy:         store.TermPolicyContextRequired,
		Reason:         "override servidor",
		Source:         store.TermSourceLLM,
		ProfileVersion: 1,
		UpdatedAt:      start,
	}}); err != nil {
		t.Fatalf("ReplaceGuildProfileTerms() unexpected error: %v", err)
	}
	st.putTerm(store.TermScore{
		Term:           "backend",
		Weight:         store.TermWeightHigh,
		Policy:         store.TermPolicyNormal,
		Reason:         "caché global",
		Source:         store.TermSourceLLM,
		ProfileVersion: 1,
		UpdatedAt:      start,
	})
	st.putTerm(store.TermScore{
		Term:           "cloud",
		Weight:         store.TermWeightHigh,
		Policy:         store.TermPolicyNormal,
		Reason:         "caché global",
		Source:         store.TermSourceLLM,
		ProfileVersion: 1,
		UpdatedAt:      start,
	})

	p := NewKeywordProfiler(st, nil, Config{Clock: clock}, nil, nil, nil)
	rules, summary := p.BuildRules(ctx, 9, []string{"backend", "cloud", "desarrollo"})
	if len(rules) != 3 {
		t.Fatalf("BuildRules() returned %d rules, want 3", len(rules))
	}
	if rules[0].Keyword != "backend" || rules[0].Weight != "low" || rules[0].Policy != "context_required" {
		t.Fatalf("backend rule = %+v, want guild override low/context_required", rules[0])
	}
	if rules[1].Keyword != "cloud" || rules[1].Weight != "high" || rules[1].Policy != "normal" {
		t.Fatalf("cloud rule = %+v, want global cache high/normal", rules[1])
	}
	if rules[2].Keyword != "desarrollo" || rules[2].Weight != "low" ||
		rules[2].Policy != "context_required" {
		t.Fatalf("desarrollo rule = %+v, want heuristic low/context_required", rules[2])
	}
	if summary != HeuristicSummary([]string{"backend", "cloud", "desarrollo"}) {
		t.Fatalf("summary = %q, want heuristic fallback without profile", summary)
	}
}

func TestProfileViewReturnsHeuristicRulesWithoutProfile(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	st := newFakeStore(clock)
	st.setConfig(7, "backend", "it")
	p := NewKeywordProfiler(st, nil, Config{Clock: clock}, nil, nil, nil)

	view, err := p.ProfileView(ctx, 7, []string{"backend", "it"})
	if err != nil {
		t.Fatalf("ProfileView() unexpected error: %v", err)
	}
	if len(view.Rules) != 2 {
		t.Fatalf("ProfileView() returned %d rules, want 2", len(view.Rules))
	}
	if view.Rules[0].Keyword != "backend" || view.Rules[0].Weight != "medium" ||
		view.Rules[0].Policy != "normal" {
		t.Fatalf("backend rule = %+v, want heuristic medium/normal", view.Rules[0])
	}
	if view.Rules[1].Keyword != "it" || view.Rules[1].Weight != "low" ||
		view.Rules[1].Policy != "context_required" {
		t.Fatalf("it rule = %+v, want heuristic low/context_required", view.Rules[1])
	}
	if view.Summary != "" {
		t.Fatalf("ProfileView() summary = %q, want empty without profile", view.Summary)
	}
	if view.Pending {
		t.Fatal("ProfileView() pending = true, want false without profile")
	}
}

func TestProfileViewReportsPendingAfterMarkDirty(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	st := newFakeStore(clock)
	st.setConfig(7, "backend")
	p := NewKeywordProfiler(st, nil, Config{Clock: clock}, nil, nil, nil)

	if err := p.MarkDirty(ctx, 7, []string{"backend"}); err != nil {
		t.Fatalf("MarkDirty() unexpected error: %v", err)
	}
	view, err := p.ProfileView(ctx, 7, []string{"backend"})
	if err != nil {
		t.Fatalf("ProfileView() unexpected error: %v", err)
	}
	if !view.Pending {
		t.Fatal("ProfileView() pending = false, want true after MarkDirty")
	}
	if view.Summary != "" {
		t.Fatalf("ProfileView() summary = %q, want empty while pending", view.Summary)
	}
	if len(view.Rules) != 1 || view.Rules[0].Keyword != "backend" {
		t.Fatalf("ProfileView() rules = %+v, want one backend rule", view.Rules)
	}
}

func TestProfileViewShowsSummaryWhenHeuristicProfileSettles(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	st := newFakeStore(clock)
	st.setConfig(7, "backend")
	p := NewKeywordProfiler(st, nil, Config{Clock: clock}, nil, nil, nil)

	queued, err := p.EnqueueMissingGuilds(ctx)
	if err != nil || queued != 1 {
		t.Fatalf("EnqueueMissingGuilds() = %d, %v; want 1, nil", queued, err)
	}
	processed, err := p.ProcessPending(ctx, 5)
	if err != nil || processed != 1 {
		t.Fatalf("ProcessPending() = %d, %v; want 1, nil", processed, err)
	}

	view, err := p.ProfileView(ctx, 7, []string{"backend"})
	if err != nil {
		t.Fatalf("ProfileView() unexpected error: %v", err)
	}
	if view.Pending {
		t.Fatal("ProfileView() pending = true, want false after heuristic fallback")
	}
	if want := HeuristicSummary([]string{"backend"}); view.Summary != want {
		t.Fatalf("ProfileView() summary = %q, want %q", view.Summary, want)
	}
}

func TestProfileViewIgnoresProfileForDifferentKeywords(t *testing.T) {
	ctx := context.Background()
	clock := newFakeClock(time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC))
	st := newFakeStore(clock)
	st.setConfig(7, "backend")
	p := NewKeywordProfiler(st, nil, Config{Clock: clock}, nil, nil, nil)

	if _, err := p.EnqueueMissingGuilds(ctx); err != nil {
		t.Fatalf("EnqueueMissingGuilds() unexpected error: %v", err)
	}
	if _, err := p.ProcessPending(ctx, 5); err != nil {
		t.Fatalf("ProcessPending() unexpected error: %v", err)
	}

	view, err := p.ProfileView(ctx, 7, []string{"backend", "cloud"})
	if err != nil {
		t.Fatalf("ProfileView() unexpected error: %v", err)
	}
	if view.Pending {
		t.Fatal("ProfileView() pending = true, want false for a changed keyword list")
	}
	if view.Summary != "" {
		t.Fatalf("ProfileView() summary = %q, want empty for a changed keyword list", view.Summary)
	}
	if len(view.Rules) != 2 {
		t.Fatalf("ProfileView() returned %d rules, want 2", len(view.Rules))
	}
}

func TestConcurrentMarkDirtyAndProcessPendingPreservesDebounce(t *testing.T) {
	ctx := context.Background()
	start := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	st := newFakeStore(clock)
	client := newFakeLLM(nil)
	p := NewKeywordProfiler(st, client, Config{Clock: clock, Debounce: 10 * time.Second}, nil, nil, nil)

	const guild = int64(1)
	const rounds = 15

	var wg sync.WaitGroup
	for i := 0; i < rounds; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			st.setConfig(guild, "backend", "cloud")
			_ = p.MarkDirty(ctx, guild, []string{"backend", "cloud"})
		}()
		go func() {
			defer wg.Done()
			_, _ = p.ProcessPending(ctx, 5)
		}()
	}
	wg.Wait()

	profile, ok := st.getProfile(guild)
	if !ok {
		t.Fatal("profile missing after concurrent MarkDirty/ProcessPending")
	}
	switch profile.Status {
	case store.ProfileStatusLLMReady:
		if !profile.RecomputeAfter.IsZero() {
			t.Fatalf("llm_ready profile must not keep recompute_after: %v", profile.RecomputeAfter)
		}
	case store.ProfileStatusPending:
		if profile.RecomputeAfter.IsZero() || !profile.RecomputeAfter.After(clock.Now()) {
			t.Fatalf("pending profile must keep a future recompute_after: %v", profile.RecomputeAfter)
		}
	default:
		t.Fatalf("unexpected status %q", profile.Status)
	}
}
