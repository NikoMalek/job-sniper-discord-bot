package matching

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/data"
	"github.com/pemistahl/lingua-go"
)

type fakeDetector struct {
	detect func(string) (lingua.Language, bool)
	calls  []string
}

func (f *fakeDetector) DetectLanguageOf(text string) (lingua.Language, bool) {
	f.calls = append(f.calls, text)
	return f.detect(text)
}

func newTestMatcherWithDetector(t *testing.T, detector Detector) *Matcher {
	t.Helper()
	catalog, err := data.Load(context.Background())
	if err != nil {
		t.Fatalf("data.Load() unexpected error: %v", err)
	}
	return NewWithCatalog(catalog, detector)
}

func always(language lingua.Language) func(string) (lingua.Language, bool) {
	return func(string) (lingua.Language, bool) { return language, true }
}

func TestMatchesLanguagePassesWithoutConfiguredLanguages(t *testing.T) {
	detector := &fakeDetector{detect: always(lingua.Spanish)}
	matcher := newTestMatcherWithDetector(t, detector)

	if !matcher.MatchesLanguage(makeJob("Oferta", "Descripción larga"), nil) {
		t.Fatal("MatchesLanguage(nil) = false, want true")
	}
	if !matcher.MatchesLanguage(makeJob("Oferta", "Descripción larga"), []string{"klingon"}) {
		t.Fatal("MatchesLanguage(unknown language) = false, want true")
	}
	if len(detector.calls) != 0 {
		t.Fatalf("detector calls = %v, want none", detector.calls)
	}
}

func TestMatchesLanguageUsesTitleFallbackWhenDescriptionEmpty(t *testing.T) {
	detector := &fakeDetector{detect: always(lingua.Spanish)}
	matcher := newTestMatcherWithDetector(t, detector)
	j := makeJob("  Esta es una oferta de trabajo con más de veinte caracteres  ", "")

	if !matcher.MatchesLanguage(j, []string{"spanish"}) {
		t.Fatal("MatchesLanguage() = false, want true")
	}
	want := []string{"Esta es una oferta de trabajo con más de veinte caracteres"}
	if !reflect.DeepEqual(detector.calls, want) {
		t.Fatalf("detector calls = %v, want %v", detector.calls, want)
	}
}

func TestMatchesLanguageRejectsDisallowedTitleWithoutDescription(t *testing.T) {
	detector := &fakeDetector{detect: always(lingua.English)}
	matcher := newTestMatcherWithDetector(t, detector)
	j := makeJob("Backend Engineer (PHP) - Remote Work", "")

	if matcher.MatchesLanguage(j, []string{"spanish"}) {
		t.Fatal("MatchesLanguage() = true, want false for disallowed title with empty description")
	}
}

func TestMatchesLanguageDescriptionOverridesTitle(t *testing.T) {
	engTitle := "Backend Engineer (PHP) - Remote Work"
	espTitle := "Ingeniero de Software Remoto en Santiago"
	engBody := "We are looking for an experienced backend engineer to design and maintain scalable services."
	espBody := "Buscamos un desarrollador backend con experiencia en sistemas distribuidos y bases de datos."

	detector := &fakeDetector{detect: func(text string) (lingua.Language, bool) {
		switch text {
		case engTitle, engBody:
			return lingua.English, true
		case espTitle, espBody:
			return lingua.Spanish, true
		default:
			return lingua.Unknown, false
		}
	}}
	matcher := newTestMatcherWithDetector(t, detector)

	if matcher.MatchesLanguage(makeJob(espTitle, engBody), []string{"spanish"}) {
		t.Fatal("Spanish title must not override an English description")
	}
	if !matcher.MatchesLanguage(makeJob(engTitle, espBody), []string{"spanish"}) {
		t.Fatal("English tech title must still pass when description is Spanish")
	}
}

func TestMatchesLanguageRequiresMinimumAllowedDescriptionShare(t *testing.T) {
	longEnglish1 := "We are looking for a skilled software engineer to join our distributed platform engineering team across the Americas."
	longEnglish2 := "You will design reliable APIs, collaborate with international product managers, and deploy cloud-native workloads."
	shortSpanish := "Postula hoy desde Chile o Latinoamérica."

	detector := &fakeDetector{detect: func(text string) (lingua.Language, bool) {
		if text == shortSpanish {
			return lingua.Spanish, true
		}
		return lingua.English, true
	}}
	matcher := newTestMatcherWithDetector(t, detector)

	description := longEnglish1 + "\n" + longEnglish2 + "\n" + shortSpanish
	if matcher.MatchesLanguage(makeJob("Backend Engineer", description), []string{"spanish"}) {
		t.Fatal("MatchesLanguage() = true, want false when Spanish is only a tiny minority of the description")
	}
}

func TestMatchesLanguageFallsBackToCollapsedShortBullets(t *testing.T) {
	detector := &fakeDetector{detect: always(lingua.English)}
	matcher := newTestMatcherWithDetector(t, detector)
	j := makeJob("Oferta", "Remote work.\nFull time role.\nGreat salary.\nApply today!")

	if matcher.MatchesLanguage(j, []string{"spanish"}) {
		t.Fatal("MatchesLanguage() = true, want false when short bullets chunk is English")
	}
	want := []string{"Remote work. Full time role. Great salary."}
	if !reflect.DeepEqual(detector.calls, want) {
		t.Fatalf("detector calls = %v, want %v", detector.calls, want)
	}
}

func TestMatchesLanguageCollapsedFallbackAfterSingleAmbiguousFragmentWithShortBullets(t *testing.T) {
	stackLine := "React, Node.js, PostgreSQL, Docker, Kubernetes, AWS."
	shortChunk := "Remote work. Full time role. Great salary."
	description := "Remote work.\nFull time role.\nGreat salary.\nApply today!\n" + stackLine

	detector := &fakeDetector{detect: func(text string) (lingua.Language, bool) {
		if text == shortChunk {
			return lingua.English, true
		}
		return lingua.Unknown, false
	}}
	matcher := newTestMatcherWithDetector(t, detector)

	if matcher.MatchesLanguage(makeJob("Data Analyst", description), []string{"spanish"}) {
		t.Fatal("MatchesLanguage() = true, want false when short bullets chunk is English")
	}
	want := []string{shortChunk, stackLine}
	if !reflect.DeepEqual(detector.calls, want) {
		t.Fatalf("detector calls = %v, want %v", detector.calls, want)
	}
}

func TestMatchesLanguageSkipsDuplicateCollapsedCallForSingleAmbiguousFragment(t *testing.T) {
	single := "Una descripción suficientemente larga para no ser detectada."
	detector := &fakeDetector{detect: func(string) (lingua.Language, bool) {
		return lingua.Unknown, false
	}}
	matcher := newTestMatcherWithDetector(t, detector)

	if !matcher.MatchesLanguage(makeJob("Oferta", single), []string{"english"}) {
		t.Fatal("MatchesLanguage() = false, want true when nothing is detected")
	}
	want := []string{single}
	if !reflect.DeepEqual(detector.calls, want) {
		t.Fatalf("detector calls = %v, want %v", detector.calls, want)
	}
}

func TestMatchesLanguageShareThresholdBoundaryAndMultipleLanguages(t *testing.T) {
	below := strings.Repeat("a", 34)
	atBoundary := strings.Repeat("b", 35)
	disallowed66 := strings.Repeat("c", 66)
	disallowed65 := strings.Repeat("d", 65)
	spanish30 := strings.Repeat("s", 30)
	french30 := strings.Repeat("f", 30)
	english110 := strings.Repeat("e", 110)

	detector := &fakeDetector{detect: func(text string) (lingua.Language, bool) {
		switch text {
		case below, atBoundary, spanish30:
			return lingua.Spanish, true
		case french30:
			return lingua.French, true
		default:
			return lingua.English, true
		}
	}}
	matcher := newTestMatcherWithDetector(t, detector)

	if matcher.MatchesLanguage(makeJob("Oferta", disallowed66+"\n"+below), []string{"spanish"}) {
		t.Fatal("34% allowed share = true, want false")
	}
	if !matcher.MatchesLanguage(makeJob("Oferta", disallowed65+"\n"+atBoundary), []string{"spanish"}) {
		t.Fatal("35% allowed share = false, want true")
	}
	// Neither Spanish (30/170 = 17.6%) nor French (30/170 = 17.6%) reaches 35%
	// alone, so both allowed languages must accumulate (60/170 = 35.3% >= 35%).
	multiDesc := english110 + "\n" + spanish30 + "\n" + french30
	if matcher.MatchesLanguage(makeJob("Oferta", multiDesc), []string{"spanish"}) {
		t.Fatal("17.6% Spanish share alone = true, want false")
	}
	if !matcher.MatchesLanguage(makeJob("Oferta", multiDesc), []string{"spanish", "french"}) {
		t.Fatal("35.3% combined [spanish, french] share = false, want true")
	}
}

func TestMatchesLanguageCollapsesTitleWhitespaceAndBoundsDescriptionRunes(t *testing.T) {
	detector := &fakeDetector{detect: always(lingua.English)}
	matcher := newTestMatcherWithDetector(t, detector)

	// Whitespace-padded short title must not cross minLanguageTitleRunes artificially.
	if !matcher.MatchesLanguage(makeJob("QA\n                  Dev", ""), []string{"spanish"}) {
		t.Fatal("short title with excessive internal whitespace should not trigger title detection")
	}
	if len(detector.calls) != 0 {
		t.Fatalf("detector calls for padded short title = %v, want none", detector.calls)
	}

	// Description exceeding maxLanguageDescriptionRunes with multibyte UTF-8 runes must be bounded cleanly.
	longMultibyte := strings.Repeat("ñáéíóú ", 2000)
	if matcher.MatchesLanguage(makeJob("Oferta", longMultibyte), []string{"spanish"}) {
		t.Fatal("long English-detected description = true, want false")
	}
	if len(detector.calls) != 1 {
		t.Fatalf("detector calls for long description = %d, want 1", len(detector.calls))
	}
	if runes := utf8.RuneCountInString(detector.calls[0]); runes > maxLanguageDescriptionRunes {
		t.Fatalf("evaluated fragment runes = %d, want <= %d", runes, maxLanguageDescriptionRunes)
	}
	if !utf8.ValidString(detector.calls[0]) {
		t.Fatal("truncated description is not valid UTF-8")
	}

	// Title exceeding maxLanguageTitleRunes must also be bounded cleanly.
	detector.calls = nil
	longTitle := strings.Repeat("ingeniero ", 200)
	if matcher.MatchesLanguage(makeJob(longTitle, ""), []string{"spanish"}) {
		t.Fatal("long English-detected title = true, want false")
	}
	if len(detector.calls) != 1 {
		t.Fatalf("detector calls for long title = %d, want 1", len(detector.calls))
	}
	if runes := utf8.RuneCountInString(detector.calls[0]); runes > maxLanguageTitleRunes {
		t.Fatalf("evaluated title runes = %d, want <= %d", runes, maxLanguageTitleRunes)
	}
}

func TestLanguageFilterConcurrentRealDetector(t *testing.T) {
	matcher, err := New(context.Background())
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}
	longEnglish := strings.Repeat(
		"We are building distributed cloud services in Go and Kubernetes for international enterprise clients across North America and Europe. ",
		40,
	)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if matcher.MatchesLanguage(makeJob("Backend Engineer", longEnglish), []string{"spanish"}) {
				t.Errorf("MatchesLanguage() = true, want false for long English description")
			}
		}()
	}
	wg.Wait()
}

func TestMatchesLanguageSkipsShortFragments(t *testing.T) {
	detector := &fakeDetector{detect: always(lingua.Spanish)}
	matcher := newTestMatcherWithDetector(t, detector)
	j := makeJob("Oferta", "Corto.\nTambién corto.")

	if !matcher.MatchesLanguage(j, []string{"spanish"}) {
		t.Fatal("MatchesLanguage() = false, want true when no fragment is detected")
	}
	if len(detector.calls) != 0 {
		t.Fatalf("detector calls = %v, want none", detector.calls)
	}
}

func TestMatchesLanguageSplitsFragments(t *testing.T) {
	want := []string{
		"Primera frase suficientemente larga para ser detectada.",
		"Segunda frase suficientemente larga para ser detectada!",
	}
	detector := &fakeDetector{detect: func(text string) (lingua.Language, bool) {
		if text == want[0] {
			return lingua.English, true
		}
		return lingua.Spanish, true
	}}
	matcher := newTestMatcherWithDetector(t, detector)
	description := want[0] + "\n" + want[1]

	if !matcher.MatchesLanguage(makeJob("Oferta", description), []string{"spanish"}) {
		t.Fatal("MatchesLanguage() = false, want true")
	}
	if !reflect.DeepEqual(detector.calls, want) {
		t.Fatalf("detector calls = %v, want %v", detector.calls, want)
	}
}

func TestMatchesLanguageRejectsDetectedDisallowedFragments(t *testing.T) {
	detector := &fakeDetector{detect: always(lingua.Spanish)}
	matcher := newTestMatcherWithDetector(t, detector)
	j := makeJob("Oferta", "Una descripción suficientemente larga para ser detectada como español.")

	if matcher.MatchesLanguage(j, []string{"english"}) {
		t.Fatal("MatchesLanguage() = true, want false")
	}
	if len(detector.calls) == 0 {
		t.Fatal("detector was not called for the long fragment")
	}
}

func TestMatchesLanguagePassesWhenDetectionIsUnknown(t *testing.T) {
	detector := &fakeDetector{detect: func(string) (lingua.Language, bool) {
		return lingua.Unknown, false
	}}
	matcher := newTestMatcherWithDetector(t, detector)
	j := makeJob("Oferta", "Una descripción suficientemente larga para no ser detectada.")

	if !matcher.MatchesLanguage(j, []string{"english"}) {
		t.Fatal("MatchesLanguage() = false, want true when nothing is detected")
	}
}

func TestLanguageFilterWithRealDetector(t *testing.T) {
	matcher, err := New(context.Background())
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}
	for _, test := range []struct {
		language string
		text     string
	}{
		{
			language: "spanish",
			text:     "El mercado laboral chileno busca ingenieros de software con experiencia desarrollando aplicaciones web para empresas internacionales.",
		},
		{
			language: "english",
			text:     "The engineering team is looking for an experienced software developer to build reliable web applications for our international customers.",
		},
		{
			language: "portuguese",
			text:     "A equipe de engenharia procura um desenvolvedor de software experiente para criar aplicações web confiáveis para clientes internacionais.",
		},
		{
			language: "french",
			text:     "L'équipe d'ingénierie recherche un développeur de logiciels expérimenté pour créer des applications web fiables destinées à des clients internationaux.",
		},
		{
			language: "german",
			text:     "Das Engineering-Team sucht einen erfahrenen Softwareentwickler, um zuverlässige Webanwendungen für internationale Kunden zu entwickeln.",
		},
	} {
		t.Run(test.language, func(t *testing.T) {
			if !matcher.MatchesLanguage(makeJob("Oferta", test.text), []string{test.language}) {
				t.Errorf("MatchesLanguage() = false, want true for %s sample", test.language)
			}
		})
	}
}

func TestLanguageFilterRealDetectorScenarios(t *testing.T) {
	matcher, err := New(context.Background())
	if err != nil {
		t.Fatalf("New() unexpected error: %v", err)
	}

	englishWithTechStack := "BairesDev is proud to be the fastest-growing company in America. With people in five continents and world-class clients, we are only as strong as the multicultural teams at the heart of our business.\n" +
		"What You Will Do:\n" +
		"- Design, build, and maintain efficient, reusable, and reliable code.\n" +
		"- Collaborate with cross-functional teams across Chile, Argentina, Colombia, Mexico, and Brazil.\n" +
		"React, Node.js, PostgreSQL, Docker, Kubernetes, AWS, Terraform, CI/CD.\n" +
		"Here is what we are looking for:\n" +
		"- Four or more years of experience in backend software development.\n" +
		"- Advanced English level."

	englishWithSpanishFooter := "Applaudo is looking for a Full Stack Developer to join our engineering team and build cloud-native applications for international customers.\n" +
		"Responsibilities include designing scalable microservices, writing automated tests, and mentoring junior engineers.\n" +
		"Postulación abierta para profesionales residentes en Chile."

	spanishWithEnglishTitleAndStack := "Buscamos un desarrollador backend con experiencia en arquitecturas distribuidas para sumarse a nuestro equipo en Santiago, Chile.\n" +
		"Responsabilidades:\n" +
		"- Diseñar y mantener microservicios escalables en producción.\n" +
		"- Trabajar con React, Node.js, PostgreSQL, Docker, Kubernetes, AWS, Terraform, CI/CD.\n" +
		"Requisitos:\n" +
		"- Al menos dos años de experiencia desarrollando APIs REST y bases de datos."

	bilingualPosting := "We are looking for a backend engineer to build reliable cloud platforms and distributed APIs for our customers.\n" +
		"You will collaborate closely with product and security teams in an international environment.\n" +
		"Buscamos un ingeniero backend para construir plataformas confiables en la nube y APIs distribuidas para nuestros clientes.\n" +
		"Colaborarás estrechamente con los equipos de producto y seguridad en un entorno internacional."

	tests := []struct {
		name      string
		title     string
		desc      string
		languages []string
		want      bool
	}{
		{
			name:      "english posting with tech stack bullet rejected for spanish",
			title:     "Backend Engineer (PHP) - Remote Work",
			desc:      englishWithTechStack,
			languages: []string{"spanish"},
			want:      false,
		},
		{
			name:      "english posting with tech stack bullet accepted for english",
			title:     "Backend Engineer (PHP) - Remote Work",
			desc:      englishWithTechStack,
			languages: []string{"english"},
			want:      true,
		},
		{
			name:      "english posting with short spanish footer rejected for spanish",
			title:     "Full Stack Developer (Remote, Concepcion)",
			desc:      englishWithSpanishFooter,
			languages: []string{"spanish"},
			want:      false,
		},
		{
			name:      "spanish posting with english title and tech stack accepted for spanish",
			title:     "Backend Engineer (PHP) - Remote Work",
			desc:      spanishWithEnglishTitleAndStack,
			languages: []string{"spanish"},
			want:      true,
		},
		{
			name:      "spanish posting with english title rejected for english",
			title:     "Backend Engineer (PHP) - Remote Work",
			desc:      spanishWithEnglishTitleAndStack,
			languages: []string{"english"},
			want:      false,
		},
		{
			name:      "genuinely bilingual posting accepted for spanish",
			title:     "Software Engineer / Ingeniero de Software",
			desc:      bilingualPosting,
			languages: []string{"spanish"},
			want:      true,
		},
		{
			name:      "genuinely bilingual posting accepted for english",
			title:     "Software Engineer / Ingeniero de Software",
			desc:      bilingualPosting,
			languages: []string{"english"},
			want:      true,
		},
		{
			name:      "english short bullet list rejected for spanish",
			title:     "Data Analyst",
			desc:      "Remote work.\nFull time role.\nGreat salary.\nApply today!",
			languages: []string{"spanish"},
			want:      false,
		},
		{
			name:      "spanish short bullets with one english paragraph accepted for spanish",
			title:     "Ingeniero de Software Remoto en Santiago",
			desc:      "Trabajo remoto.\nJornada completa.\nBuen sueldo.\nPostula hoy.\nContrato indefinido.\nEquipo en Chile.\nYou will build reliable cloud platforms for our international customers.",
			languages: []string{"spanish"},
			want:      true,
		},
		{
			name:      "english paragraph with bulleted tech list and tiny spanish footer rejected for spanish",
			title:     "Backend Engineer (PHP) - Remote Work",
			desc:      "You will build reliable cloud platforms for our international customers.\n- React\n- Node.js\n- PostgreSQL\n- Docker\n- Kubernetes\n- AWS\n- Terraform\n- CI/CD\nTrabajo remoto.\nPostula hoy.",
			languages: []string{"spanish"},
			want:      false,
		},
		{
			name:      "bilingual posting with mixed english and spanish short bullets accepted for spanish",
			title:     "Software Engineer / Ingeniero de Software",
			desc:      "Remote work.\nFull time role.\nGreat salary.\nApply today!\nTrabajo remoto.\nJornada completa.\nBuen sueldo.\nPostula hoy.",
			languages: []string{"spanish"},
			want:      true,
		},
		{
			name:      "english title without description rejected for spanish",
			title:     "Backend Engineer (PHP) - Remote Work",
			desc:      "",
			languages: []string{"spanish"},
			want:      false,
		},
		{
			name:      "spanish title without description accepted for spanish",
			title:     "Desarrollador Backend Python y Go (Remoto)",
			desc:      "",
			languages: []string{"spanish"},
			want:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := matcher.MatchesLanguage(makeJob(tt.title, tt.desc), tt.languages)
			if got != tt.want {
				t.Errorf("MatchesLanguage(%q, %v) = %v, want %v", tt.title, tt.languages, got, tt.want)
			}
		})
	}
}
