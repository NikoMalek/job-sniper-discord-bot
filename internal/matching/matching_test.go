package matching

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/data"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
)

func newTestMatcher(t *testing.T) *Matcher {
	t.Helper()
	catalog, err := data.Load(context.Background())
	if err != nil {
		t.Fatalf("data.Load() unexpected error: %v", err)
	}
	return NewWithCatalog(catalog, nil)
}

func makeJob(title, description string) job.Job {
	return job.Job{
		ID:          "1",
		Title:       title,
		Company:     "Acme",
		Location:    "Santiago, Chile",
		URL:         "https://example.com/jobs/1",
		Source:      "LinkedIn",
		PublishedAt: "hace 1 hora",
		Description: description,
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestNormalize(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  string
	}{
		{name: "accents and case", value: "  Ingeniería   de Software ", want: "ingenieria de software"},
		{name: "sharp s", value: "Straße", want: "strasse"},
		{name: "punctuation preserved", value: "Front-End", want: "front-end"},
		{name: "empty", value: "   ", want: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := Normalize(test.value); got != test.want {
				t.Fatalf("Normalize(%q) = %q, want %q", test.value, got, test.want)
			}
		})
	}
}

func TestKeywordVariants(t *testing.T) {
	matcher := newTestMatcher(t)
	for _, test := range []struct {
		keyword string
		want    []string
	}{
		{keyword: "Ingeniero de Software", want: []string{"ingeniero de software", "software engineer"}},
		{keyword: "Frontend", want: []string{"frontend", "front-end", "front end"}},
		{keyword: "   ", want: nil},
	} {
		got := matcher.KeywordVariants(test.keyword)
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("KeywordVariants(%q) = %v, want %v", test.keyword, got, test.want)
		}
	}
}

func TestContainsTerm(t *testing.T) {
	for _, test := range []struct {
		text string
		term string
		want bool
	}{
		{text: "Alumno en Práctica Desarrollador", term: "practica", want: true},
		{text: "Ingeniero de Software Internals", term: "intern", want: false},
		{text: "Desarrollador frontend", term: "front-end", want: false},
		{text: "Desarrollador front-end", term: "front-end", want: true},
	} {
		if got := ContainsTerm(test.text, test.term); got != test.want {
			t.Errorf("ContainsTerm(%q, %q) = %v, want %v", test.text, test.term, got, test.want)
		}
	}
}

func TestMatchesKeyword(t *testing.T) {
	matcher := newTestMatcher(t)
	for _, test := range []struct {
		name    string
		job     job.Job
		keyword string
		want    bool
	}{
		{
			name:    "title term",
			job:     makeJob("Desarrollador Python", ""),
			keyword: "python",
			want:    true,
		},
		{
			name:    "partial alias overlap with title is rejected",
			job:     makeJob("We need an engineer", ""),
			keyword: "ingeniero de software",
			want:    false,
		},
		{
			name:    "full alias phrase in title matches",
			job:     makeJob("Senior Software Engineer", ""),
			keyword: "ingeniero de software",
			want:    true,
		},
		{
			name:    "all alias words in title match regardless of order",
			job:     makeJob("Engineer, Software (Remote)", ""),
			keyword: "ingeniero de software",
			want:    true,
		},
		{
			name:    "single word in description",
			job:     makeJob("Backend Developer", "Python required"),
			keyword: "python",
			want:    true,
		},
		{
			name:    "multiword description is ignored",
			job:     makeJob("Backend Developer", "software engineer"),
			keyword: "ingeniero de software",
			want:    false,
		},
		{
			name:    "unrelated",
			job:     makeJob("Diseñador gráfico", "Trabajo con Photoshop"),
			keyword: "python",
			want:    false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := matcher.MatchesKeyword(test.job, test.keyword); got != test.want {
				t.Fatalf("MatchesKeyword() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestEvaluateKeyword(t *testing.T) {
	matcher := newTestMatcher(t)
	for _, test := range []struct {
		name            string
		job             job.Job
		keyword         string
		wantMatched     bool
		wantField       MatchField
		wantZone        MatchZone
		wantKeyword     string
		snippetContains string
	}{
		{
			name:            "keyword in title",
			job:             makeJob("Desarrollador Python", ""),
			keyword:         "python",
			wantMatched:     true,
			wantField:       FieldTitle,
			wantZone:        ZoneGreen,
			wantKeyword:     "python",
			snippetContains: "python",
		},
		{
			name:            "alias in title",
			job:             makeJob("Desarrollador Front-End", ""),
			keyword:         "frontend",
			wantMatched:     true,
			wantField:       FieldTitleAlias,
			wantZone:        ZoneGreen,
			wantKeyword:     "frontend",
			snippetContains: "front-end",
		},
		{
			name:        "partial alias overlap is rejected",
			job:         makeJob("We need an engineer", ""),
			keyword:     "ingeniero de software",
			wantMatched: false,
			wantField:   FieldNone,
			wantZone:    ZoneRed,
		},
		{
			name:            "full alias words in title match",
			job:             makeJob("Software Platform Engineer", ""),
			keyword:         "ingeniero de software",
			wantMatched:     true,
			wantField:       FieldTitleAlias,
			wantZone:        ZoneGreen,
			wantKeyword:     "ingeniero de software",
			snippetContains: "software platform engineer",
		},
		{
			name:            "single word in description",
			job:             makeJob("Backend Developer", "Buscamos python en el equipo de datos"),
			keyword:         "python",
			wantMatched:     true,
			wantField:       FieldDescription,
			wantZone:        ZoneGreen,
			wantKeyword:     "python",
			snippetContains: "python",
		},
		{
			name:        "unrelated",
			job:         makeJob("Diseñador gráfico", "Trabajo con Photoshop"),
			keyword:     "python",
			wantMatched: false,
			wantField:   FieldNone,
			wantZone:    ZoneRed,
		},
		{
			name:        "empty keyword",
			job:         makeJob("Cualquier cosa", "Descripción cualquiera"),
			keyword:     "   ",
			wantMatched: false,
			wantField:   FieldNone,
			wantZone:    ZoneRed,
		},
		{
			name:        "negated description does not match",
			job:         makeJob("Ingeniero", "No buscamos necesariamente un experto, sino una persona curiosa."),
			keyword:     "experto",
			wantMatched: false,
			wantField:   FieldNone,
			wantZone:    ZoneRed,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := matcher.EvaluateKeyword(test.job, test.keyword)
			if result.Matched != test.wantMatched {
				t.Errorf("EvaluateKeyword().Matched = %v, want %v", result.Matched, test.wantMatched)
			}
			if result.Field != test.wantField {
				t.Errorf("EvaluateKeyword().Field = %q, want %q", result.Field, test.wantField)
			}
			if result.Zone != test.wantZone {
				t.Errorf("EvaluateKeyword().Zone = %q, want %q", result.Zone, test.wantZone)
			}
			if result.Keyword != test.wantKeyword {
				t.Errorf("EvaluateKeyword().Keyword = %q, want %q", result.Keyword, test.wantKeyword)
			}
			if !strings.Contains(result.Snippet, test.snippetContains) {
				t.Errorf("EvaluateKeyword().Snippet = %q, want it to contain %q", result.Snippet, test.snippetContains)
			}
			if result.Matched && result.Reason == "" {
				t.Error("EvaluateKeyword().Reason must not be empty for a match")
			}
			if !result.Matched && result.Reason == "" {
				t.Error("EvaluateKeyword().Reason must not be empty without a match")
			}
			if got := matcher.MatchesKeyword(test.job, test.keyword); got != result.Matched {
				t.Errorf(
					"MatchesKeyword() = %v but EvaluateKeyword().Matched = %v; they must agree",
					got, result.Matched,
				)
			}
		})
	}
}

func TestEvaluateKeywords(t *testing.T) {
	matcher := newTestMatcher(t)
	j := makeJob("Desarrollador Python", "Trabajamos con backend y cloud")

	result := matcher.EvaluateKeywords(j, []string{"ruby", "python"})
	if !result.Matched {
		t.Fatal("EvaluateKeywords() = no match, want the python title match")
	}
	if result.Keyword != "python" || result.Field != FieldTitle {
		t.Errorf("EvaluateKeywords() = %q/%q, want python/title", result.Keyword, result.Field)
	}

	result = matcher.EvaluateKeywords(j, nil)
	if result.Matched || result.Zone != ZoneRed || result.Field != FieldNone {
		t.Errorf("EvaluateKeywords(nil) = %#v, want a red non-match", result)
	}

	result = matcher.EvaluateKeywords(j, []string{"", "  ", "backend"})
	if !result.Matched {
		t.Fatal("EvaluateKeywords() = no match, want the backend description match")
	}
	if result.Keyword != "backend" || result.Field != FieldDescription {
		t.Errorf("EvaluateKeywords() = %q/%q, want backend/description", result.Keyword, result.Field)
	}

	result = matcher.EvaluateKeywords(makeJob("Analista", "Buscamos experto en Power BI"), []string{"experto"})
	if !result.Matched || result.Field != FieldDescription {
		t.Errorf("EvaluateKeywords() = %#v, want a description match", result)
	}
}

func TestEvaluateKeywordSnippetIsSingleLineAndBounded(t *testing.T) {
	matcher := newTestMatcher(t)
	description := strings.Repeat("long text about the role. ", 20) +
		"python" + strings.Repeat(" more text here.", 20)
	result := matcher.EvaluateKeyword(makeJob("Backend Developer", description), "python")
	if !result.Matched || result.Field != FieldDescription {
		t.Fatalf("EvaluateKeyword() = %#v, want a description match", result)
	}
	if strings.ContainsAny(result.Snippet, "\n\r") {
		t.Fatalf("snippet must be a single line: %q", result.Snippet)
	}
	if runes := utf8.RuneCountInString(result.Snippet); runes > snippetMaxRunes+10 {
		t.Fatalf("snippet has %d runes, want at most ~%d", runes, snippetMaxRunes)
	}
	if !strings.Contains(result.Snippet, "python") {
		t.Fatalf("snippet %q must contain the matched keyword", result.Snippet)
	}
}

func TestMatchesBlacklistedKeywordInTitleWithAccentsAndCase(t *testing.T) {
	matcher := newTestMatcher(t)
	j := makeJob("Alumno en Práctica Desarrollador Python", "")

	if got := matcher.MatchesBlacklistedKeyword(j, []string{"practica"}); got != "practica" {
		t.Fatalf("MatchesBlacklistedKeyword(practica) = %q, want practica", got)
	}
	if got := matcher.MatchesBlacklistedKeyword(j, []string{"PRÁCTICA"}); got != "PRÁCTICA" {
		t.Fatalf("MatchesBlacklistedKeyword(PRÁCTICA) = %q, want PRÁCTICA", got)
	}
}

func TestBlacklistedKeywordIgnoresDescriptionOnly(t *testing.T) {
	matcher := newTestMatcher(t)
	j := makeJob(
		"Desarrollador Backend Python",
		"Trabajarás junto a un docente y apoyarás a un practicante.",
	)
	if got := matcher.MatchesBlacklistedKeyword(j, []string{"docente", "practicante"}); got != "" {
		t.Fatalf("MatchesBlacklistedKeyword() = %q, want no match", got)
	}
}

func TestBlacklistedKeywordRespectsWordBoundaries(t *testing.T) {
	matcher := newTestMatcher(t)
	j := makeJob("Ingeniero de Software Internals", "")
	if got := matcher.MatchesBlacklistedKeyword(j, []string{"intern"}); got != "" {
		t.Fatalf("MatchesBlacklistedKeyword(intern) = %q, want no match", got)
	}
}

func TestExpandBlacklistKeywordsWithoutAliases(t *testing.T) {
	matcher := newTestMatcher(t)
	expanded, autoAliases := matcher.ExpandBlacklistKeywords(
		[]string{"Práctica", "docente", "práctica"}, false,
	)
	if !reflect.DeepEqual(expanded, []string{"Práctica", "docente"}) {
		t.Fatalf("expanded = %v, want [Práctica docente]", expanded)
	}
	if len(autoAliases) != 0 {
		t.Fatalf("autoAliases = %v, want empty", autoAliases)
	}
}

func TestExpandBlacklistKeywordsWithAliases(t *testing.T) {
	matcher := newTestMatcher(t)
	expanded, autoAliases := matcher.ExpandBlacklistKeywords([]string{"Práctica", "docente"}, true)
	if !reflect.DeepEqual(expanded[:2], []string{"Práctica", "docente"}) {
		t.Fatalf("expanded prefix = %v, want [Práctica docente]", expanded[:2])
	}
	for _, alias := range []string{"practicante", "pasante", "intern", "profesor", "relator"} {
		if !containsString(autoAliases, alias) {
			t.Errorf("autoAliases = %v, want %q", autoAliases, alias)
		}
	}
	for _, base := range []string{"practica", "docente"} {
		if containsString(autoAliases, base) {
			t.Errorf("autoAliases = %v, must not contain %q", autoAliases, base)
		}
	}
}

func TestMatchesCompanyBlacklist(t *testing.T) {
	for _, test := range []struct {
		company   string
		blacklist []string
		want      bool
	}{
		{company: "Acme Corporation", blacklist: []string{"corp"}, want: true},
		{company: "ACME S.A.", blacklist: []string{"acme"}, want: true},
		{company: "Globex", blacklist: []string{"acme"}, want: false},
		{company: "Globex", blacklist: nil, want: false},
	} {
		if got := MatchesCompanyBlacklist(test.company, test.blacklist); got != test.want {
			t.Errorf("MatchesCompanyBlacklist(%q, %v) = %v, want %v", test.company, test.blacklist, got, test.want)
		}
	}
}

func TestMatchesOriginBlacklist(t *testing.T) {
	for _, test := range []struct {
		origin    string
		blacklist []string
		want      bool
	}{
		{origin: "🌐 WhatJobs", blacklist: []string{"whatjobs"}, want: true},
		{origin: "🌐 WhatJobs", blacklist: []string{"🌐 WhatJobs"}, want: true},
		{origin: "🌐 WhatJobs", blacklist: []string{"what🌐jobs"}, want: true},
		{origin: "what👨‍👩‍👧‍👦jobs", blacklist: []string{"whatjobs"}, want: true},
		{origin: "🌐WhatJobs", blacklist: []string{"whatjobs"}, want: true},
		{origin: "🏢 Pandapé (ATS)", blacklist: []string{"pandape"}, want: true},
		{origin: "💬 Reddit (Social)", blacklist: []string{"social"}, want: true},
		{origin: "🏢 Greenhouse (ATS)", blacklist: []string{"ats"}, want: true},
		{origin: "💼 Acme (Sitio de empresa)", blacklist: []string{"sitio de empresa"}, want: true},
		{origin: "🏢 Greenhouse (ATS)", blacklist: []string{"whatjobs"}, want: false},
		{origin: "", blacklist: []string{"whatjobs"}, want: false},
		{origin: "🏢 Greenhouse (ATS)", blacklist: []string{"🌐", "   "}, want: false},
		{origin: "🌐 WhatJobs", blacklist: nil, want: false},
	} {
		if got := MatchesOriginBlacklist(test.origin, test.blacklist); got != test.want {
			t.Errorf("MatchesOriginBlacklist(%q, %v) = %v, want %v", test.origin, test.blacklist, got, test.want)
		}
	}
}

func TestNewHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New(ctx); err == nil {
		t.Fatal("New(canceled) error = nil, want an error")
	}
}

func TestNegationHandlesLongUnpunctuatedDescriptions(t *testing.T) {
	matcher := newTestMatcher(t)
	longNegated := strings.Repeat("no python ", 3000)
	if matcher.MatchesKeyword(job.Job{Title: "Ingeniero", Description: longNegated}, "python") {
		t.Fatal("MatchesKeyword() = true for all-negated long description, want false")
	}
	truncatedPositive := strings.Repeat("word ", 6000) + "python"
	if matcher.MatchesKeyword(job.Job{Title: "Ingeniero", Description: truncatedPositive}, "python") {
		t.Fatal("MatchesKeyword() matched past maxMatchDescriptionRunes cap")
	}
	splitWord := strings.Repeat("x ", 9997) + "pythonista"
	if matcher.MatchesKeyword(job.Job{Title: "Ingeniero", Description: splitWord}, "python") {
		t.Fatal("MatchesKeyword() created false match by truncating 'pythonista' into 'python'")
	}
	splitCombining := strings.Repeat("x ", 9997) + "cafe\u0301teria"
	if matcher.MatchesKeyword(job.Job{Title: "Ingeniero", Description: splitCombining}, "cafe") {
		t.Fatal("MatchesKeyword() created false match across combining mark at truncation boundary")
	}
	punctInWindow := strings.Repeat("x", 1024) + ".no python"
	if matcher.MatchesKeyword(job.Job{Title: "Ingeniero", Description: punctInWindow}, "python") {
		t.Fatal("MatchesKeyword() missed negation after punctuation within lookback window")
	}
}

func TestMatchesKeywordRequiresWholePhrase(t *testing.T) {
	matcher := newTestMatcher(t)
	for _, test := range []struct {
		name    string
		job     job.Job
		keyword string
		want    bool
	}{
		{
			name:    "senior does not match semi senior in title",
			job:     makeJob("Ingenieros/as de Desarrollo Digital - Data IA Semi Senior", ""),
			keyword: "senior",
			want:    false,
		},
		{
			name:    "senior matches senior title",
			job:     makeJob("Desarrollador Senior Backend", ""),
			keyword: "senior",
			want:    true,
		},
		{
			name:    "phrase requires all words present",
			job:     makeJob("Desarrollador Backend", "Buscamos desarrollador con experiencia"),
			keyword: "desarrollador senior",
			want:    false,
		},
		{
			name:    "phrase matches when full phrase is in title",
			job:     makeJob("Desarrollador Senior Backend", ""),
			keyword: "desarrollador senior",
			want:    true,
		},
		{
			name:    "phrase does not match scattered words in title and description",
			job:     makeJob("Desarrollador Backend", "Rol senior para equipo de plataforma"),
			keyword: "desarrollador senior",
			want:    false,
		},
		{
			name:    "semi senior in description does not satisfy senior",
			job:     makeJob("Ingeniero de Datos", "Perfil semi senior"),
			keyword: "senior",
			want:    false,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := matcher.MatchesKeyword(test.job, test.keyword); got != test.want {
				t.Fatalf("MatchesKeyword() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestMatchesKeywordIgnoresNegatedDescription(t *testing.T) {
	matcher := newTestMatcher(t)
	for _, test := range []struct {
		name        string
		description string
		keyword     string
		want        bool
	}{
		{
			name:        "spanish negated expert",
			description: "No buscamos necesariamente un experto, sino una persona curiosa.",
			keyword:     "experto",
			want:        false,
		},
		{
			name:        "spanish negated expert with slash",
			description: "No buscamos necesariamente un/a experto/a, sino una persona curiosa.",
			keyword:     "experto",
			want:        false,
		},
		{
			name: "negated expert after an earlier sentence",
			description: "La oportunidad de desarrollar un proyecto digital con aplicación real " +
				"en la fábrica, fortaleciendo tus conocimientos en Power BI, Excel, " +
				"visualización de datos y desarrollo de soluciones digitales. " +
				"No buscamos necesariamente un/a experto/a, sino una persona con energía, " +
				"curiosidad y ganas de aprender.",
			keyword: "experto",
			want:    false,
		},
		{
			name:        "negated junior does not hide positive expert",
			description: "No es un puesto junior, buscamos un experto.",
			keyword:     "experto",
			want:        true,
		},
		{
			name:        "negated junior after no es",
			description: "No es un puesto junior, buscamos un experto.",
			keyword:     "junior",
			want:        false,
		},
		{
			name:        "reset after negated senior",
			description: "No buscamos un senior, buscamos un experto.",
			keyword:     "experto",
			want:        true,
		},
		{
			name:        "negative requirement then positive expert",
			description: "No requiere experiencia, buscamos experto en Power BI.",
			keyword:     "experto",
			want:        true,
		},
		{
			name:        "positive expert",
			description: "Buscamos experto en Power BI para el equipo de datos.",
			keyword:     "experto",
			want:        true,
		},
		{
			name:        "without experience blocks senior",
			description: "Sin experiencia en senior.",
			keyword:     "senior",
			want:        false,
		},
		{
			name:        "english negated senior",
			description: "We are not looking for a senior.",
			keyword:     "senior",
			want:        false,
		},
		{
			name:        "english reset after negation",
			description: "We are not looking for a senior, but an expert.",
			keyword:     "expert",
			want:        true,
		},
		{
			name:        "portuguese reset after negation",
			description: "Não buscamos um senior, mas procuramos um senior.",
			keyword:     "senior",
			want:        true,
		},
		{
			name:        "french negated senior",
			description: "Nous ne cherchons pas un senior.",
			keyword:     "senior",
			want:        false,
		},
		{
			name:        "german negative direct cue",
			description: "Wir suchen einen senior, aber keinen junior.",
			keyword:     "junior",
			want:        false,
		},
		{
			name:        "german positive senior",
			description: "Wir suchen einen senior, aber keinen junior.",
			keyword:     "senior",
			want:        true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			job := makeJob("Práctica Profesional en Digitalización", test.description)
			if got := matcher.MatchesKeyword(job, test.keyword); got != test.want {
				t.Fatalf("MatchesKeyword() = %v, want %v", got, test.want)
			}
		})
	}
}
