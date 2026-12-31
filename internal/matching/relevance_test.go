package matching

import (
	"strings"
	"testing"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
)

func TestRegressionCopecBoilerplateIsRed(t *testing.T) {
	matcher := newTestMatcher(t)
	keywords := []string{"ingeniero de software", "desarrollo", "backend", "it", "ti"}

	multiParagraph := job.Job{
		ID:      "copec-1",
		Title:   "Operador/a de Planta - Planta Puerto Chacabuco",
		Company: "Copec S.A.",
		Source:  "BNE",
		Description: "Buscamos operador/a de planta para operación de equipos industriales en turnos rotativos.\n\n" +
			"Diversidad e Inclusión\n" +
			"En Copec S.A. valoramos la diversidad e inclusión como un pilar fundamental " +
			"para el desarrollo de una propuesta de valor sostenible.",
	}
	res := matcher.EvaluateKeywords(multiParagraph, keywords)
	if res.Matched || res.Zone != ZoneRed {
		t.Fatalf("Copec multi-paragraph = %#v, want ZoneRed non-match", res)
	}
	if !strings.Contains(res.Reason, "boilerplate") {
		t.Errorf("Copec reason = %q, want boilerplate mention", res.Reason)
	}

	singleLine := multiParagraph
	singleLine.Description = "Buscamos operador/a de planta para turnos rotativos en Puerto Chacabuco. " +
		"En Copec S.A. valoramos la diversidad e inclusión como un pilar fundamental " +
		"para el desarrollo de una propuesta de valor sostenible."
	res = matcher.EvaluateKeywords(singleLine, keywords)
	if res.Matched || res.Zone != ZoneRed {
		t.Fatalf("Copec single-line = %#v, want ZoneRed non-match", res)
	}
}

func TestRegressionCanonicalRejectedInMainAndJuniorAlert(t *testing.T) {
	matcher := newTestMatcher(t)
	canonical := job.Job{
		ID:      "canonical-1",
		Title:   "Senior Security Operations Engineer",
		Company: "Canonical",
		Source:  "LinkedIn",
		Description: "As a Senior Security Operations Engineer, you will protect our infrastructure " +
			"and make sure it stays resilient. You will provide mentorship to junior engineers " +
			"and help them grow as it scales.",
	}

	mainKeywords := []string{"ingeniero de software", "it", "ti", "backend", "desarrollo"}
	mainRes := matcher.EvaluateKeywords(canonical, mainKeywords)
	if mainRes.Matched || mainRes.Zone != ZoneRed {
		t.Fatalf("Canonical #pegas = %#v, want ZoneRed (no false match for engineer or it)", mainRes)
	}

	juniorKeywords := []string{"junior", "jr", "trainee", "entry level", "sin experiencia", "primer empleo", "titulado"}
	for _, roleName := range []string{"Alerta Junior", ""} {
		roleRes := matcher.EvaluateRoleAlert(canonical, juniorKeywords, roleName)
		if roleRes.Matched || roleRes.Zone != ZoneRed {
			t.Fatalf("Canonical @Alerta Junior (roleName=%q) = %#v, want ZoneRed", roleName, roleRes)
		}
		if !strings.Contains(roleRes.Reason, "seniority veto") {
			t.Errorf("Canonical reason (roleName=%q) = %q, want seniority veto", roleName, roleRes.Reason)
		}
	}
}

func TestRegressionAFCChileMainGreenJuniorRed(t *testing.T) {
	matcher := newTestMatcher(t)
	afc := job.Job{
		ID:      "afc-1",
		Title:   "Jefe de Proyectos de Desarrollo TI",
		Company: "AFC Chile",
		Source:  "Trabajando.com",
		Description: "Buscamos profesional para liderar proyectos tecnológicos estratégicos. " +
			"Requisitos: Titulado en Ingeniería Civil Informática o carrera afín, 5 años de experiencia.",
	}

	mainRes := matcher.EvaluateKeywords(afc, []string{"desarrollo", "ti", "backend", "software"})
	if !mainRes.Matched || mainRes.Zone != ZoneGray {
		t.Fatalf("AFC Chile #pegas = %#v, want ZoneGray", mainRes)
	}

	juniorKeywords := []string{"junior", "jr", "trainee", "titulado", "egresado"}
	for _, roleName := range []string{"Alerta Junior", ""} {
		roleRes := matcher.EvaluateRoleAlert(afc, juniorKeywords, roleName)
		if roleRes.Matched || roleRes.Zone != ZoneRed {
			t.Fatalf("AFC Chile @Alerta Junior (roleName=%q) = %#v, want ZoneRed", roleName, roleRes)
		}
		if !strings.Contains(roleRes.Reason, "jefe") {
			t.Errorf("AFC Chile reason = %q, want jefe veto", roleRes.Reason)
		}
	}
}

func TestRegressionPositiveBackendIsGreen(t *testing.T) {
	matcher := newTestMatcher(t)
	titleMatch := makeJob("Desarrollador Backend", "Trabajarás con backend, cloud y devops en AWS.")
	res := matcher.EvaluateKeywords(titleMatch, []string{"backend", "cloud", "devops"})
	if !res.Matched || res.Zone != ZoneGreen || res.Field != FieldTitle || res.Keyword != "backend" {
		t.Fatalf("Backend title match = %#v, want ZoneGreen backend/title", res)
	}

	descMatch := makeJob("Ingeniero de Plataforma", "Trabajarás con backend, cloud y devops en AWS.")
	res = matcher.EvaluateKeywords(descMatch, []string{"backend", "cloud", "devops"})
	if !res.Matched || res.Zone != ZoneGreen || res.Field != FieldDescription {
		t.Fatalf("Backend description match = %#v, want ZoneGreen description", res)
	}
}

func TestRegressionPositiveJuniorMultiwordInDescription(t *testing.T) {
	matcher := newTestMatcher(t)
	j := makeJob("Desarrollador Web", "Buscamos personas motivadas, sin experiencia previa, primer empleo en tecnología.")

	res := matcher.EvaluateRoleAlert(j, []string{"junior", "jr", "trainee", "entry level", "sin experiencia", "primer empleo"}, "Alerta Junior")
	if !res.Matched || res.Zone != ZoneGreen || res.Field != FieldDescription {
		t.Fatalf("Junior multiword = %#v, want ZoneGreen description", res)
	}

	// Ensure "sin experiencia" in the same sentence does not falsely negate "primer empleo".
	primerRes := matcher.EvaluateRoleAlert(j, []string{"primer empleo"}, "Alerta Junior")
	if !primerRes.Matched || primerRes.Zone != ZoneGreen {
		t.Fatalf("primer empleo after sin experiencia = %#v, want ZoneGreen", primerRes)
	}

	// Entry-level hyphenation alias works in descriptions too.
	entryJob := makeJob("Software Developer", "Great entry-level role with full mentoring.")
	entryRes := matcher.EvaluateRoleAlert(entryJob, []string{"entry level"}, "Alerta Junior")
	if !entryRes.Matched || entryRes.Zone != ZoneGreen {
		t.Fatalf("entry level matching entry-level = %#v, want ZoneGreen", entryRes)
	}

	// Direct "no" before "experience" must not falsely negate "entry level".
	noExpJob := makeJob("Software Developer", "No experience, entry level welcome.")
	noExpRes := matcher.EvaluateRoleAlert(noExpJob, []string{"entry level"}, "Alerta Junior")
	if !noExpRes.Matched || noExpRes.Zone != ZoneGreen {
		t.Fatalf("entry level after 'No experience,' = %#v, want ZoneGreen", noExpRes)
	}

	// Real negations still block multiword junior phrases.
	for _, negatedDesc := range []string{
		"No buscamos candidatos sin experiencia ni primer empleo.",
		"No es un puesto de primer empleo, se requieren 5 años.",
		"We are not looking for entry level candidates.",
	} {
		negJob := makeJob("Desarrollador Web", negatedDesc)
		negRes := matcher.EvaluateRoleAlert(negJob, []string{"sin experiencia", "primer empleo", "entry level"}, "Alerta Junior")
		if negRes.Matched || negRes.Zone != ZoneRed {
			t.Errorf("negated %q = %#v, want ZoneRed", negatedDesc, negRes)
		}
	}
}

func TestRegressionSemiSeniorIsNotBlockedAsSenior(t *testing.T) {
	matcher := newTestMatcher(t)
	semiSenior := makeJob(
		"Ingenieros/as de Desarrollo Digital - Data IA Semi Senior",
		"Perfil junior o semi senior con ganas de crecer.",
	)
	if matcher.MatchesKeyword(semiSenior, "senior") {
		t.Fatal("MatchesKeyword(senior) = true for Semi Senior title, want false")
	}
	res := matcher.EvaluateRoleAlert(semiSenior, []string{"junior", "jr", "titulado"}, "Alerta Junior")
	if !res.Matched || res.Zone != ZoneGreen {
		t.Fatalf("Semi Senior @Alerta Junior = %#v, want ZoneGreen (not vetoed as senior)", res)
	}

	semiSr := makeJob("Desarrollador Backend Semi-Sr", "Aceptamos postulaciones junior.")
	res = matcher.EvaluateRoleAlert(semiSr, []string{"junior", "jr"}, "Alerta Junior")
	if !res.Matched || res.Zone != ZoneGreen {
		t.Fatalf("Semi-Sr @Alerta Junior = %#v, want ZoneGreen (not vetoed as sr)", res)
	}
}

func TestRoleAlertSeniorityVetoesAndNonJuniorRoles(t *testing.T) {
	matcher := newTestMatcher(t)
	juniorKeywords := []string{"junior", "jr", "trainee"}
	for _, title := range []string{
		"Senior Backend Developer",
		"Desarrollador Sr. Go",
		"Staff Software Engineer",
		"Principal Architect",
		"Tech Lead Platform",
		"Lead Developer",
		"Jefa de Proyectos TI",
		"Gerente de Tecnología",
		"Engineering Manager",
		"Director de Ingeniería",
		"Directora de Datos",
		"Arquitecto Cloud",
		"Arquitecta de Software",
		"Coordinador de Soporte",
		"Coordinadora TI",
		"Subgerente de Sistemas",
		"Head of Engineering",
	} {
		j := makeJob(title, "Mentoring junior engineers in our team.")
		res := matcher.EvaluateRoleAlert(j, juniorKeywords, "Alerta Junior")
		if res.Matched || res.Zone != ZoneRed {
			t.Errorf("title %q = %#v, want ZoneRed veto", title, res)
		}
	}

	// Non-junior role alert must not be vetoed on senior titles.
	seniorPython := makeJob("Senior Python Developer", "Mentoring junior developers.")
	pyRes := matcher.EvaluateRoleAlert(seniorPython, []string{"python", "golang"}, "Python")
	if !pyRes.Matched || pyRes.Zone != ZoneGreen || pyRes.Keyword != "python" {
		t.Fatalf("@Python on senior job = %#v, want ZoneGreen", pyRes)
	}

	// Mixed alert without roleName: veto junior cue hits on senior titles, keep python hits.
	mixedCanonical := makeJob("Senior Security Operations Engineer", "Mentorship to junior engineers.")
	if res := matcher.EvaluateRoleAlert(mixedCanonical, []string{"python", "junior"}, ""); res.Matched || res.Zone != ZoneRed {
		t.Fatalf("mixed alert on Canonical = %#v, want ZoneRed", res)
	}
	if res := matcher.EvaluateRoleAlert(seniorPython, []string{"python", "junior"}, ""); !res.Matched || res.Zone != ZoneGreen || res.Keyword != "python" {
		t.Fatalf("mixed alert on Senior Python = %#v, want ZoneGreen python", res)
	}
	// Mixed alert with explicit junior roleName is vetoed upfront.
	if res := matcher.EvaluateRoleAlert(seniorPython, []string{"python", "junior"}, "Python Junior"); res.Matched || res.Zone != ZoneRed {
		t.Fatalf("Python Junior role on Senior Python = %#v, want ZoneRed", res)
	}
}

func TestDefaultKeywordRuleAndThreeZoneEvaluation(t *testing.T) {
	matcher := newTestMatcher(t)
	for _, test := range []struct {
		keyword    string
		wantWeight KeywordWeight
		wantPolicy KeywordPolicy
	}{
		{keyword: "ingeniero de software", wantWeight: WeightHigh, wantPolicy: PolicyNormal},
		{keyword: "it", wantWeight: WeightLow, wantPolicy: PolicyContextRequired},
		{keyword: "ti", wantWeight: WeightLow, wantPolicy: PolicyContextRequired},
		{keyword: "qa", wantWeight: WeightLow, wantPolicy: PolicyContextRequired},
		{keyword: "desarrollo", wantWeight: WeightLow, wantPolicy: PolicyContextRequired},
		{keyword: "backend", wantWeight: WeightMedium, wantPolicy: PolicyNormal},
	} {
		rule := matcher.DefaultKeywordRule(test.keyword)
		if rule.Weight != test.wantWeight || rule.Policy != test.wantPolicy {
			t.Errorf("DefaultKeywordRule(%q) = %s/%s, want %s/%s",
				test.keyword, rule.Weight, rule.Policy, test.wantWeight, test.wantPolicy)
		}
	}

	// Lone low-weight keyword in description -> ZoneGray.
	grayDesc := makeJob("Analista de Operaciones", "Oportunidad de desarrollo profesional en el área.")
	res := matcher.EvaluateKeywords(grayDesc, []string{"desarrollo"})
	if !res.Matched || res.Zone != ZoneGray || res.Field != FieldDescription {
		t.Fatalf("lone generic in description = %#v, want ZoneGray description", res)
	}

	// Lone low-weight keyword in title -> ZoneGray.
	grayTitle := makeJob("Jefe de Desarrollo Comercial", "Funciones comerciales y ventas.")
	res = matcher.EvaluateKeywords(grayTitle, []string{"desarrollo"})
	if !res.Matched || res.Zone != ZoneGray || res.Field != FieldTitle {
		t.Fatalf("lone generic in title = %#v, want ZoneGray title", res)
	}

	// Duplicate keyword casing does not count as two distinct matches.
	res = matcher.EvaluateKeywords(grayDesc, []string{"desarrollo", "Desarrollo"})
	if res.Zone != ZoneGray {
		t.Fatalf("duplicate generic keywords = %#v, want ZoneGray", res)
	}

	// Two distinct low/context-required keywords stay gray for judge evaluation.
	twoLow := makeJob("Analista", "Apoyo en proyectos de desarrollo y qa.")
	res = matcher.EvaluateKeywords(twoLow, []string{"desarrollo", "qa"})
	if !res.Matched || res.Zone != ZoneGray {
		t.Fatalf("two distinct low keywords = %#v, want ZoneGray", res)
	}

	// Explicit PolicyTitleOnly blocks description matches.
	titleOnlyRules := []KeywordRule{{Keyword: "backend", Weight: WeightHigh, Policy: PolicyTitleOnly}}
	descOnlyJob := makeJob("Desarrollador", "Experiencia en backend.")
	if res := matcher.EvaluateKeywordsWithRules(descOnlyJob, titleOnlyRules); res.Matched || res.Zone != ZoneRed {
		t.Fatalf("title_only rule on description = %#v, want ZoneRed", res)
	}

	// Explicit WeightHigh + PolicyNormal overrides generic heuristic.
	overrideRules := []KeywordRule{{Keyword: "desarrollo", Weight: WeightHigh, Policy: PolicyNormal}}
	if res := matcher.EvaluateKeywordsWithRules(grayDesc, overrideRules); !res.Matched || res.Zone != ZoneGreen {
		t.Fatalf("explicit high/normal override = %#v, want ZoneGreen", res)
	}

	// Non-boilerplate match after boilerplate is still detected.
	mixed := makeJob(
		"Operaciones",
		"Valoramos la diversidad e inclusión para el desarrollo sostenible. Liderarás el desarrollo de APIs.",
	)
	res = matcher.EvaluateKeywords(mixed, []string{"desarrollo"})
	if !res.Matched || res.Zone != ZoneGray || !strings.Contains(res.Snippet, "apis") {
		t.Fatalf("match after boilerplate = %#v, want ZoneGray referencing apis", res)
	}

	// "en nuestro equipo valoramos el dominio de python" must not be treated as boilerplate.
	techValoramos := makeJob("Ingeniero", "En nuestro equipo valoramos el dominio de python y buenas prácticas.")
	res = matcher.EvaluateKeywords(techValoramos, []string{"python"})
	if !res.Matched || res.Zone != ZoneGreen {
		t.Fatalf("technical valoramos = %#v, want ZoneGreen", res)
	}
}

func TestLowOrContextRequiredPairsStayGray(t *testing.T) {
	matcher := newTestMatcher(t)
	tests := []struct {
		name  string
		job   job.Job
		rules []KeywordRule
	}{
		{
			name: "ingeniero and desarrollo",
			job:  makeJob("Ingeniero Mecánico", "Equipo de desarrollo de sistemas mecánicos."),
			rules: []KeywordRule{
				{Keyword: "ingeniero", Weight: WeightLow, Policy: PolicyContextRequired},
				{Keyword: "desarrollo", Weight: WeightLow, Policy: PolicyContextRequired},
			},
		},
		{
			name: "cloud and informatica",
			job:  makeJob("Especialista", "Experiencia en cloud e informática."),
			rules: []KeywordRule{
				{Keyword: "cloud", Weight: WeightMedium, Policy: PolicyContextRequired},
				{Keyword: "informatica", Weight: WeightLow, Policy: PolicyContextRequired},
			},
		},
		{
			name: "it and ti title only",
			job:  makeJob("Soporte IT y TI", "Atención de usuarios."),
			rules: []KeywordRule{
				{Keyword: "it", Weight: WeightLow, Policy: PolicyTitleOnly},
				{Keyword: "ti", Weight: WeightLow, Policy: PolicyTitleOnly},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			res := matcher.EvaluateKeywordsWithRules(test.job, test.rules)
			if !res.Matched || res.Zone != ZoneGray {
				t.Fatalf("EvaluateKeywordsWithRules() = %#v, want ZoneGray", res)
			}
		})
	}

	// A high/normal term still promotes to green when combined with low terms.
	highPlusLow := matcher.EvaluateKeywordsWithRules(
		makeJob("Desarrollador Backend", "Desarrollo de APIs."),
		[]KeywordRule{
			{Keyword: "backend", Weight: WeightHigh, Policy: PolicyNormal},
			{Keyword: "desarrollo", Weight: WeightLow, Policy: PolicyContextRequired},
		},
	)
	if !highPlusLow.Matched || highPlusLow.Zone != ZoneGreen || highPlusLow.Keyword != "backend" {
		t.Fatalf("high + low = %#v, want ZoneGreen backend", highPlusLow)
	}
}

func TestEnglishPronounITGuard(t *testing.T) {
	matcher := newTestMatcher(t)
	for _, test := range []struct {
		name     string
		job      job.Job
		wantZone MatchZone
	}{
		{
			name:     "english lowercase pronoun rejected",
			job:      makeJob("Security Engineer", "You will build it and make sure it stays secure."),
			wantZone: ZoneRed,
		},
		{
			name:     "english capitalized sentence pronoun rejected",
			job:      makeJob("Security Engineer", "It is essential that you enjoy automation."),
			wantZone: ZoneRed,
		},
		{
			name:     "english title pronoun rejected",
			job:      makeJob("Do it now", "Join our operations team."),
			wantZone: ZoneRed,
		},
		{
			name:     "all-caps english pronoun rejected",
			job:      makeJob("WE NEED IT NOW", "Join our team."),
			wantZone: ZoneRed,
		},
		{
			name:     "uppercase IT acronym accepted in gray zone",
			job:      makeJob("IT Support Specialist", "Manage hardware and tickets."),
			wantZone: ZoneGray,
		},
		{
			name:     "all-caps IT support title accepted",
			job:      makeJob("IT SUPPORT SPECIALIST", "Hardware and helpdesk."),
			wantZone: ZoneGray,
		},
		{
			name:     "parenthesized IT acronym snippet offset is accurate",
			job:      makeJob("Soporte", "Especialista (IT) para mesa de ayuda."),
			wantZone: ZoneGray,
		},
		{
			name:     "spanish lowercase it accepted in gray zone",
			job:      makeJob("Especialista", "Buscamos perfil de soporte it para mesa de ayuda."),
			wantZone: ZoneGray,
		},
		{
			name:     "pronoun followed by real IT matches the real one",
			job:      makeJob("Specialist", "We build it carefully in our IT department."),
			wantZone: ZoneGray,
		},
		{
			name:     "make it support verb construction rejected",
			job:      makeJob("Engineer", "We need someone to make it support multiple formats."),
			wantZone: ZoneRed,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			res := matcher.EvaluateKeywords(test.job, []string{"it"})
			if res.Zone != test.wantZone {
				t.Fatalf("EvaluateKeywords(it) = %#v, want zone %q", res, test.wantZone)
			}
			if test.name == "parenthesized IT acronym snippet offset is accurate" && !strings.Contains(res.Snippet, "(it)") {
				t.Fatalf("snippet = %q, want (it)", res.Snippet)
			}
		})
	}
}
