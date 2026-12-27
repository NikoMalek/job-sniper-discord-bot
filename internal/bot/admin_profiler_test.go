package bot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/data"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/profiler"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

func newAdminWithProfiler(t *testing.T, st Store, profilerImpl KeywordProfiler) *Admin {
	t.Helper()
	ctx := context.Background()
	catalog, err := data.Load(ctx)
	if err != nil {
		t.Fatalf("data.Load() error = %v", err)
	}
	admin, err := NewAdmin(ctx, AdminOptions{
		Store:    st,
		Registry: basicRegistry(),
		Catalog:  catalog,
		Matcher:  matching.NewWithCatalog(catalog, nil),
		Profiler: profilerImpl,
	})
	if err != nil {
		t.Fatalf("NewAdmin() error = %v", err)
	}
	return admin
}

func TestAddKeywordMarksProfilerDirty(t *testing.T) {
	channelID := int64(555)
	st := &fakeStore{config: store.GuildMonitorConfig{
		ChannelID: &channelID,
		Portals:   []string{"linkedin"},
		Keywords:  []string{"python"},
	}}
	prof := &fakeKeywordProfiler{}
	admin := newAdminWithProfiler(t, st, prof)

	response, err := admin.AddKeyword(context.Background(), 1, " Backend , cloud ")
	if err != nil {
		t.Fatalf("AddKeyword() error = %v", err)
	}
	if got, want := responseContent(t, response), "Palabras clave agregadas: **Backend, cloud**."; got != want {
		t.Fatalf("AddKeyword() = %q, want %q", got, want)
	}
	if prof.markDirtyCount() != 1 {
		t.Fatalf("MarkDirty calls = %d, want 1", prof.markDirtyCount())
	}
	call, ok := prof.lastDirtyCall()
	if !ok {
		t.Fatal("MarkDirty was not recorded")
	}
	if call.guildID != 1 {
		t.Fatalf("MarkDirty guildID = %d, want 1", call.guildID)
	}
	want := []string{"python", "backend", "cloud"}
	if len(call.keywords) != len(want) {
		t.Fatalf("MarkDirty keywords = %#v, want %#v", call.keywords, want)
	}
	for index := range want {
		if call.keywords[index] != want[index] {
			t.Fatalf("MarkDirty keywords = %#v, want %#v", call.keywords, want)
		}
	}
}

func TestRemoveKeywordMarksProfilerDirty(t *testing.T) {
	channelID := int64(555)
	st := &fakeStore{config: store.GuildMonitorConfig{
		ChannelID: &channelID,
		Portals:   []string{"linkedin"},
		Keywords:  []string{"python", "backend"},
	}}
	prof := &fakeKeywordProfiler{}
	admin := newAdminWithProfiler(t, st, prof)

	response, err := admin.RemoveKeyword(context.Background(), 1, "python")
	if err != nil {
		t.Fatalf("RemoveKeyword() error = %v", err)
	}
	if got, want := responseContent(t, response), "Palabras clave eliminadas: **python**."; got != want {
		t.Fatalf("RemoveKeyword() = %q, want %q", got, want)
	}
	if prof.markDirtyCount() != 1 {
		t.Fatalf("MarkDirty calls = %d, want 1", prof.markDirtyCount())
	}
	call, ok := prof.lastDirtyCall()
	if !ok {
		t.Fatal("MarkDirty was not recorded")
	}
	if len(call.keywords) != 1 || call.keywords[0] != "backend" {
		t.Fatalf("MarkDirty keywords = %#v, want [backend]", call.keywords)
	}
}

func TestDuplicateKeywordDoesNotMarkProfilerDirty(t *testing.T) {
	channelID := int64(555)
	st := &fakeStore{config: store.GuildMonitorConfig{
		ChannelID: &channelID,
		Portals:   []string{"linkedin"},
		Keywords:  []string{"python"},
	}}
	prof := &fakeKeywordProfiler{}
	admin := newAdminWithProfiler(t, st, prof)

	response, err := admin.AddKeyword(context.Background(), 1, "python")
	if err != nil {
		t.Fatalf("AddKeyword() error = %v", err)
	}
	if got, want := responseContent(t, response), "Todas las palabras clave ya estaban configuradas."; got != want {
		t.Fatalf("AddKeyword() = %q, want %q", got, want)
	}
	if prof.markDirtyCount() != 0 {
		t.Fatalf("MarkDirty calls = %d, want 0 without real changes", prof.markDirtyCount())
	}
}

func TestAddKeywordSucceedsWhenMarkDirtyFails(t *testing.T) {
	channelID := int64(555)
	st := &fakeStore{config: store.GuildMonitorConfig{
		ChannelID: &channelID,
		Portals:   []string{"linkedin"},
	}}
	prof := &fakeKeywordProfiler{dirtyErr: errors.New("db locked")}
	admin := newAdminWithProfiler(t, st, prof)

	response, err := admin.AddKeyword(context.Background(), 1, "backend")
	if err != nil {
		t.Fatalf("AddKeyword() error = %v, want nil (profiling is best-effort)", err)
	}
	if got, want := responseContent(t, response), "Palabras clave agregadas: **backend**."; got != want {
		t.Fatalf("AddKeyword() = %q, want %q", got, want)
	}
}

func TestListKeywordsShowsProfileNotesAndSummary(t *testing.T) {
	channelID := int64(555)
	st := &fakeStore{config: store.GuildMonitorConfig{
		ChannelID: &channelID,
		Portals:   []string{"linkedin"},
		Keywords:  []string{"backend", "it", "desarrollo"},
	}}
	prof := &fakeKeywordProfiler{
		view: profiler.KeywordProfileView{
			Rules: []matching.KeywordRule{
				{Keyword: "backend", Weight: matching.WeightHigh, Policy: matching.PolicyNormal},
				{Keyword: "it", Weight: matching.WeightLow, Policy: matching.PolicyContextRequired},
				{Keyword: "desarrollo", Weight: matching.WeightLow, Policy: matching.PolicyContextRequired},
			},
			Summary: "Búsqueda enfocada en desarrollo, backend, it.",
			Pending: true,
		},
	}
	admin := newAdminWithProfiler(t, st, prof)

	response, err := admin.ListKeywords(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListKeywords() error = %v", err)
	}
	if prof.viewCalls != 1 {
		t.Fatalf("ProfileView calls = %d, want 1", prof.viewCalls)
	}
	content := responseContent(t, response)
	for _, want := range []string{
		"**Perfil detectado:** Búsqueda enfocada en desarrollo, backend, it.",
		"**Palabras clave (3/20):**",
		"• `backend` — *alta*",
		"• `it` — *baja · requiere contexto*",
		"• `desarrollo` — *baja · requiere contexto*",
		"Evaluación detallada pendiente",
		"**Palabras excluidas:** Ninguna",
		"**Idiomas:** Todos",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("ListKeywords() missing %q in %q", want, content)
		}
	}
	if utf8.RuneCountInString(content) > maxDiscordContentRunes {
		t.Fatalf("ListKeywords() content length = %d, want <= %d",
			utf8.RuneCountInString(content), maxDiscordContentRunes)
	}
}

func TestListKeywordsNotesWithoutSummaryOrPending(t *testing.T) {
	channelID := int64(555)
	st := &fakeStore{config: store.GuildMonitorConfig{
		ChannelID: &channelID,
		Portals:   []string{"linkedin"},
		Keywords:  []string{"ingeniero de software"},
	}}
	prof := &fakeKeywordProfiler{
		view: profiler.KeywordProfileView{
			Rules: []matching.KeywordRule{{
				Keyword: "ingeniero de software",
				Weight:  matching.WeightHigh,
				Policy:  matching.PolicyTitleOnly,
			}},
		},
	}
	admin := newAdminWithProfiler(t, st, prof)

	response, err := admin.ListKeywords(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListKeywords() error = %v", err)
	}
	content := responseContent(t, response)
	if strings.Contains(content, "Perfil detectado") {
		t.Errorf("ListKeywords() should not show a profile summary when none exists: %q", content)
	}
	if strings.Contains(content, "pendiente") {
		t.Errorf("ListKeywords() should not show the pending notice when settled: %q", content)
	}
	if !strings.Contains(content, "• `ingeniero de software` — *alta · solo en el título*") {
		t.Errorf("ListKeywords() missing the title-only note in %q", content)
	}
}

func TestListKeywordsAnnotatedContentRespectsDiscordLimit(t *testing.T) {
	channelID := int64(555)
	keywords := make([]string, 0, store.MaxKeywordsPerGuild)
	rules := make([]matching.KeywordRule, 0, store.MaxKeywordsPerGuild)
	for index := 0; index < store.MaxKeywordsPerGuild; index++ {
		keyword := fmt.Sprintf("especialista-%s-%02d-en-plataforma", strings.Repeat("x", 12), index)
		keywords = append(keywords, keyword)
		rules = append(rules, matching.KeywordRule{
			Keyword: keyword,
			Weight:  matching.WeightLow,
			Policy:  matching.PolicyContextRequired,
		})
	}
	companies := make([]string, 0, 20)
	for index := 0; index < 20; index++ {
		companies = append(companies, fmt.Sprintf("empresa-%s-%02d", strings.Repeat("y", 20), index))
	}
	st := &fakeStore{config: store.GuildMonitorConfig{
		ChannelID:            &channelID,
		Portals:              []string{"linkedin"},
		Keywords:             keywords,
		BlacklistedCompanies: companies,
	}}
	prof := &fakeKeywordProfiler{
		view: profiler.KeywordProfileView{
			Rules:   rules,
			Summary: strings.Repeat("perfil ", 80),
			Pending: true,
		},
	}
	admin := newAdminWithProfiler(t, st, prof)

	response, err := admin.ListKeywords(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListKeywords() error = %v", err)
	}
	if response.Pagination == nil {
		t.Fatalf("ListKeywords() = single message of %d runes, want pagination",
			utf8.RuneCountInString(response.Content))
	}
	joined := strings.Join(response.Pagination.Pages, "\n")
	for index, page := range response.Pagination.Pages {
		if utf8.RuneCountInString(page) > maxDiscordContentRunes {
			t.Fatalf("page %d length = %d, want <= %d",
				index, utf8.RuneCountInString(page), maxDiscordContentRunes)
		}
	}
	for _, keyword := range keywords {
		if !strings.Contains(joined, "• `"+keyword+"`") {
			t.Errorf("ListKeywords() pagination dropped keyword %q", keyword)
		}
	}
	for _, company := range companies[:3] {
		if !strings.Contains(joined, company) {
			t.Errorf("ListKeywords() pagination dropped company %q", company)
		}
	}
}

func TestListKeywordsWithoutProfilerKeepsClassicFormat(t *testing.T) {
	channelID := int64(555)
	st := &fakeStore{config: store.GuildMonitorConfig{
		ChannelID: &channelID,
		Portals:   []string{"linkedin"},
		Keywords:  []string{"python", "backend"},
	}}
	admin := newTestAdmin(t, st, basicRegistry())

	response, err := admin.ListKeywords(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListKeywords() error = %v", err)
	}
	content := responseContent(t, response)
	if !strings.Contains(content, "**Palabras clave:** python, backend") {
		t.Errorf("ListKeywords() missing classic keyword line: %q", content)
	}
	if strings.Contains(content, "Perfil detectado") || strings.Contains(content, "• `") {
		t.Errorf("ListKeywords() without profiler should keep the classic format: %q", content)
	}
}

func TestListKeywordsFallsBackWhenProfileViewFails(t *testing.T) {
	channelID := int64(555)
	st := &fakeStore{config: store.GuildMonitorConfig{
		ChannelID: &channelID,
		Portals:   []string{"linkedin"},
		Keywords:  []string{"python"},
	}}
	prof := &fakeKeywordProfiler{viewErr: errors.New("db locked")}
	admin := newAdminWithProfiler(t, st, prof)

	response, err := admin.ListKeywords(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListKeywords() error = %v, want nil (falls back to classic format)", err)
	}
	content := responseContent(t, response)
	if !strings.Contains(content, "**Palabras clave:** python") {
		t.Errorf("ListKeywords() fallback missing classic keyword line: %q", content)
	}
}
