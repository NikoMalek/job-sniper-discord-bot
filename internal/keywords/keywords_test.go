package keywords

import "testing"

func TestParseKeywords(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantRol []string
		wantSkl []string
		wantErr bool
	}{
		{
			name:    "formato completo guardado por la parte 3",
			raw:     `{"keywords_rol":["backend","dev"],"keywords_skills":["go","postgresql"]}`,
			wantRol: []string{"backend", "dev"},
			wantSkl: []string{"go", "postgresql"},
		},
		{
			name:    "solo rol",
			raw:     `{"keywords_rol":["qa"]}`,
			wantRol: []string{"qa"},
		},
		{
			name: "vacio es el valor por defecto de la columna",
			raw:  "",
		},
		{
			name: "espacios en blanco",
			raw:  "   ",
		},
		{
			name:    "json invalido",
			raw:     `{"keywords_rol":[`,
			wantErr: true,
		},
		{
			name:    "arreglo en lugar de objeto",
			raw:     `[]`,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseKeywords(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseKeywords(%q) error = nil, want error", tt.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseKeywords(%q) unexpected error: %v", tt.raw, err)
			}
			if !equalStrings(got.KeywordsRol, tt.wantRol) {
				t.Errorf("KeywordsRol = %v, want %v", got.KeywordsRol, tt.wantRol)
			}
			if !equalStrings(got.KeywordsSkills, tt.wantSkl) {
				t.Errorf("KeywordsSkills = %v, want %v", got.KeywordsSkills, tt.wantSkl)
			}
		})
	}
}

func TestMatch(t *testing.T) {
	qaCV := Keywords{
		KeywordsRol:    []string{"qa", "quality assurance"},
		KeywordsSkills: []string{"testing", "selenium", "jira"},
	}
	devCV := Keywords{
		KeywordsRol:    []string{"desarrollador", "developer"},
		KeywordsSkills: []string{"go", "python"},
	}

	tests := []struct {
		name        string
		keywords    []Keywords
		title       string
		description string
		wantPass    bool
		wantHits    int
	}{
		{
			name:        "regla a: rol en el titulo",
			keywords:    []Keywords{qaCV},
			title:       "Senior QA Analyst",
			description: "Analisis de riesgo y pruebas de regresion.",
			wantPass:    true,
			wantHits:    1,
		},
		{
			name:        "regla a: frase de rol en el titulo",
			keywords:    []Keywords{qaCV},
			title:       "Quality Assurance Lead",
			description: "",
			wantPass:    true,
			wantHits:    1,
		},
		{
			name:        "regla a: rol solo en la descripcion no pasa",
			keywords:    []Keywords{qaCV},
			title:       "Backend Engineer",
			description: "Se valorara experiencia en QA y testing.",
			wantPass:    false,
			wantHits:    1,
		},
		{
			name:        "regla b: dos skills en titulo mas descripcion",
			keywords:    []Keywords{devCV},
			title:       "Ingeniero Backend",
			description: "Buscamos experiencia con Go y Python en produccion.",
			wantPass:    true,
			wantHits:    2,
		},
		{
			name:        "regla b: una sola skill no pasa",
			keywords:    []Keywords{devCV},
			title:       "Ingeniero Backend",
			description: "Trabajaremos con Go y microservicios.",
			wantPass:    false,
			wantHits:    1,
		},
		{
			name:        "regla b: skill en titulo y otra en descripcion suman",
			keywords:    []Keywords{devCV},
			title:       "Go Engineer",
			description: "Docker y Kubernetes obligatorios.",
			wantPass:    false,
			wantHits:    1,
		},
		{
			name:        "cv de qa no recibe ofertas de desarrollador",
			keywords:    []Keywords{qaCV},
			title:       "Desarrollador Full Stack",
			description: "Desarrollador con Go, Python y SQL para fintech.",
			wantPass:    false,
			wantHits:    0,
		},
		{
			name:        "qa no coincide dentro de equal",
			keywords:    []Keywords{qaCV},
			title:       "Equal Talent Specialist",
			description: "",
			wantPass:    false,
			wantHits:    0,
		},
		{
			name:        "substring no es palabra completa",
			keywords:    []Keywords{devCV},
			title:       "Google Cloud Engineer",
			description: "",
			wantPass:    false,
			wantHits:    0,
		},
		{
			name:        "tildes: keyword sin tilde coincide con titulo acentuado",
			keywords:    []Keywords{{KeywordsRol: []string{"analista de calidad"}}},
			title:       "Analista de Calidad Jr.",
			description: "",
			wantPass:    true,
			wantHits:    1,
		},
		{
			name:        "tildes: keyword con tilde coincide con oferta sin tildes",
			keywords:    []Keywords{{KeywordsRol: []string{"ingeniería de datos"}}},
			title:       "Ingenieria de Datos Senior",
			description: "",
			wantPass:    true,
			wantHits:    1,
		},
		{
			name:        "tildes en skills de la descripcion",
			keywords:    []Keywords{{KeywordsSkills: []string{"gestión de bases", "análisis"}}},
			title:       "Backend",
			description: "Gestion de bases de datos y analisis de metricas.",
			wantPass:    true,
			wantHits:    2,
		},
		{
			name:        "plurales simples: keyword singular en oferta plural",
			keywords:    []Keywords{{KeywordsRol: []string{"tester"}}},
			title:       "Testers wanted",
			description: "",
			wantPass:    true,
			wantHits:    1,
		},
		{
			name:        "plurales simples: keyword plural en oferta singular",
			keywords:    []Keywords{{KeywordsRol: []string{"developers"}}},
			title:       "Developer jobs",
			description: "",
			wantPass:    true,
			wantHits:    1,
		},
		{
			name:        "sinonimos es/en del propio cv: titulo en ingles",
			keywords:    []Keywords{qaCV},
			title:       "Quality Assurance Analyst",
			description: "",
			wantPass:    true,
			wantHits:    1,
		},
		{
			name:        "sinonimos es/en del propio cv: titulo en espanol",
			keywords:    []Keywords{devCV},
			title:       "Desarrollador Backend",
			description: "",
			wantPass:    true,
			wantHits:    1,
		},
		{
			name:        "frase no contigua no coincide",
			keywords:    []Keywords{qaCV},
			title:       "Quality engineer",
			description: "",
			wantPass:    false,
			wantHits:    0,
		},
		{
			name:        "orden de la frase importa",
			keywords:    []Keywords{qaCV},
			title:       "Assurance quality lead",
			description: "",
			wantPass:    false,
			wantHits:    0,
		},
		{
			name:        "hits cuenta keywords distintas una vez",
			keywords:    []Keywords{qaCV},
			title:       "QA Tester",
			description: "testing testing testing con selenium y jira",
			wantPass:    true,
			wantHits:    4,
		},
		{
			name:        "varios cvs: pasa cualquiera y hits es el mejor",
			keywords:    []Keywords{qaCV, devCV},
			title:       "Go Developer",
			description: "",
			wantPass:    true,
			wantHits:    2,
		},
		{
			name:        "oferta vacia no coincide",
			keywords:    []Keywords{qaCV},
			title:       "",
			description: "",
			wantPass:    false,
			wantHits:    0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			matcher := NewMatcher(tt.keywords)
			got := matcher.Match(tt.title, tt.description)
			if got.Pass != tt.wantPass {
				t.Errorf("Match(%q, %q).Pass = %v, want %v",
					tt.title, tt.description, got.Pass, tt.wantPass)
			}
			if got.Hits != tt.wantHits {
				t.Errorf("Match(%q, %q).Hits = %d, want %d",
					tt.title, tt.description, got.Hits, tt.wantHits)
			}
		})
	}
}

func TestMatchEmptyMatcher(t *testing.T) {
	matcher := NewMatcher(nil)
	if !matcher.Empty() {
		t.Fatal("Empty() = false, want true")
	}
	got := matcher.Match("QA Analyst", "testing")
	if got.Pass || got.Hits != 0 {
		t.Errorf("Match() = %+v, want zero result", got)
	}
}

func TestNewMatcherSkipsCvsWithoutKeywords(t *testing.T) {
	matcher := NewMatcher([]Keywords{
		{},
		{KeywordsRol: []string{"  "}},
		{KeywordsRol: []string{"qa"}},
	})
	if matcher.Empty() {
		t.Fatal("Empty() = false, want false (hay un CV usable)")
	}
	if got := matcher.Match("QA Analyst", ""); !got.Pass {
		t.Error("Match() Pass = false, want true")
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if a[index] != b[index] {
			return false
		}
	}
	return true
}
