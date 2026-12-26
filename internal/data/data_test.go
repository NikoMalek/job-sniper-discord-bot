package data

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestLoadEmbeddedCatalogs(t *testing.T) {
	catalog, err := Load(context.Background())
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if got := len(catalog.Countries()); got != 256 {
		t.Errorf("len(Countries()) = %d, want 256", got)
	}
	if got := len(catalog.CountryAliases()); got != 20 {
		t.Errorf("len(CountryAliases()) = %d, want 20", got)
	}
	if country, ok := catalog.CountryByCode("cl"); !ok || country.NameES != "Chile" {
		t.Errorf("CountryByCode(cl) = %+v, %v", country, ok)
	}
	if got := catalog.CountryAliases()["uk"]; got != "GB" {
		t.Errorf("CountryAliases()[uk] = %q, want GB", got)
	}

	cities := catalog.ChileCities()
	if got := len(cities); got != 58 {
		t.Errorf("len(ChileCities()) = %d, want 58", got)
	}
	aliasRecords, aliasCount := 0, 0
	for _, city := range cities {
		if len(city.Aliases) > 0 {
			aliasRecords++
			aliasCount += len(city.Aliases)
		}
	}
	if aliasRecords != 2 || aliasCount != 19 {
		t.Errorf("alias records = %d and aliases = %d, want 2 and 19", aliasRecords, aliasCount)
	}

	if got := catalog.Computrabajo().SchemaVersion; got != 1 {
		t.Errorf("Computrabajo().SchemaVersion = %d, want 1", got)
	}
	if got := catalog.Computrabajo().DefaultCountry; got != "CL" {
		t.Errorf("Computrabajo().DefaultCountry = %q, want CL", got)
	}
	if got := catalog.FirstJob().DefaultCountry; got != "CL" {
		t.Errorf("FirstJob().DefaultCountry = %q, want CL", got)
	}
	if got := len(catalog.Trabajando().Regions); got != 16 {
		t.Errorf("len(Trabajando().Regions) = %d, want 16", got)
	}
	if got := len(catalog.BNE().Regions); got != 16 {
		t.Errorf("len(BNE().Regions) = %d, want 16", got)
	}
	if got := len(catalog.Laborum().Regions); got != 16 {
		t.Errorf("len(Laborum().Regions) = %d, want 16", got)
	}
	if got := len(catalog.EmpleosPublicos().Regions); got != 16 {
		t.Errorf("len(EmpleosPublicos().Regions) = %d, want 16", got)
	}
	if len(catalog.KeywordAliases()) == 0 {
		t.Error("KeywordAliases() is empty")
	}
	if len(catalog.BlacklistKeywordAliasGroups()) == 0 {
		t.Error("BlacklistKeywordAliasGroups() is empty")
	}
	cues := catalog.NegationCues()
	if len(cues) != 5 {
		t.Errorf("len(NegationCues()) = %d, want 5", len(cues))
	}
	spanish, ok := cues["spanish"]
	if !ok || !slices.Contains(spanish.Negations, "no buscamos") ||
		!slices.Contains(spanish.Direct, "no") || !slices.Contains(spanish.Resets, "buscamos") {
		t.Errorf("spanish negation cues = %#v", spanish)
	}
	seniority := catalog.SeniorityCues()
	if !slices.Contains(seniority.HighSeniorityVetoes, "senior") ||
		!slices.Contains(seniority.HighSeniorityVetoes, "jefe") ||
		!slices.Contains(seniority.JuniorCues, "sin experiencia") {
		t.Errorf("seniority cues = %#v", seniority)
	}
	relevance := catalog.RelevanceCues()
	if !slices.Contains(relevance.GenericKeywords, "desarrollo") ||
		!slices.Contains(relevance.BoilerplateCues, "diversidad e inclusion") {
		t.Errorf("relevance cues = %#v", relevance)
	}
}

func TestLoadContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := Load(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Load() error = %v, want context.Canceled", err)
	}
}

func TestParseCountriesValidation(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name: "duplicate codes",
			raw: `{"countries":[
				{"code":"CL","name_es":"Chile","name_en":"Chile"},
				{"code":"cl","name_es":"Chile 2","name_en":"Chile 2"}
			],"aliases":{}}`,
			wantErr: "countries.json: duplicate country codes: CL",
		},
		{
			name: "unknown alias target",
			raw: `{"countries":[
				{"code":"CL","name_es":"Chile","name_en":"Chile"}
			],"aliases":{"narnia":"XX"}}`,
			wantErr: "countries.json: aliases point to unknown countries: XX",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := parseCountries([]byte(tt.raw))
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("parseCountries() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseComputrabajoValidation(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "duplicate country",
			raw:     `{"schema_version":1,"default_country":"CL","countries":{"cl":{"label":"Chile","subdomain":"cl"},"CL":{"label":"Chile","subdomain":"cl2"}}}`,
			wantErr: "computrabajo_locations.json: duplicate country: CL",
		},
		{
			name:    "invalid subdomain",
			raw:     `{"schema_version":1,"default_country":"CL","countries":{"CL":{"label":"Chile","subdomain":"www.cl"}}}`,
			wantErr: "computrabajo_locations.json: invalid subdomain: \"www.cl\"",
		},
		{
			name:    "duplicate subdomain",
			raw:     `{"schema_version":1,"default_country":"CL","countries":{"CL":{"label":"Chile","subdomain":"cl"},"AR":{"label":"Argentina","subdomain":"CL"}}}`,
			wantErr: "computrabajo_locations.json: duplicate subdomain: \"cl\"",
		},
		{
			name:    "empty slug",
			raw:     `{"schema_version":1,"default_country":"CL","countries":{"CL":{"label":"Chile","subdomain":"cl","locations":[{"slug":"  ","label":"x"}]}}}`,
			wantErr: "computrabajo_locations.json: invalid location slug in CL: \"\"",
		},
		{
			name:    "duplicate slug",
			raw:     `{"schema_version":1,"default_country":"CL","countries":{"CL":{"label":"Chile","subdomain":"cl","locations":[{"slug":"santiago","label":"a"},{"slug":"santiago","label":"b"}]}}}`,
			wantErr: "computrabajo_locations.json: duplicate location slug in CL: \"santiago\"",
		},
		{
			name:    "unknown default country",
			raw:     `{"schema_version":1,"default_country":"XX","countries":{"CL":{"label":"Chile","subdomain":"cl"}}}`,
			wantErr: "computrabajo_locations.json: default_country \"XX\" is not in the catalog",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseComputrabajoCatalog([]byte(tt.raw))
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("parseComputrabajoCatalog() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseFirstJobValidation(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "duplicate country",
			raw:     `{"default_country":"CL","countries":{"cl":{"label":"Chile","country_id":"43"},"CL":{"label":"Chile","country_id":"44"}}}`,
			wantErr: "firstjob_locations.json: duplicate country: CL",
		},
		{
			name:    "empty country id",
			raw:     `{"default_country":"CL","countries":{"CL":{"label":"Chile","country_id":"  "}}}`,
			wantErr: "firstjob_locations.json: invalid country_id: \"\"",
		},
		{
			name:    "duplicate country id",
			raw:     `{"default_country":"CL","countries":{"CL":{"label":"Chile","country_id":"43"},"AR":{"label":"Argentina","country_id":"43"}}}`,
			wantErr: "firstjob_locations.json: duplicate country_id: \"43\"",
		},
		{
			name:    "empty region id",
			raw:     `{"default_country":"CL","countries":{"CL":{"label":"Chile","country_id":"43","regions":[{"id":"  ","label":"x"}]}}}`,
			wantErr: "firstjob_locations.json: invalid region id in CL: \"\"",
		},
		{
			name:    "duplicate region id",
			raw:     `{"default_country":"CL","countries":{"CL":{"label":"Chile","country_id":"43","regions":[{"id":"13","label":"a"},{"id":"13","label":"b"}]}}}`,
			wantErr: "firstjob_locations.json: duplicate region id in CL: \"13\"",
		},
		{
			name:    "unknown default country",
			raw:     `{"default_country":"XX","countries":{"CL":{"label":"Chile","country_id":"43"}}}`,
			wantErr: "firstjob_locations.json: default_country \"XX\" is not in the catalog",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseFirstJobCatalog([]byte(tt.raw))
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("parseFirstJobCatalog() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseTrabajandoValidation(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "empty regions",
			raw:     `{"regions":[]}`,
			wantErr: "trabajando_locations.json: regions list is empty",
		},
		{
			name:    "empty region id",
			raw:     `{"regions":[{"id":" ","label":"Metropolitana"}]}`,
			wantErr: "trabajando_locations.json: invalid region id: \"\"",
		},
		{
			name:    "duplicate region id",
			raw:     `{"regions":[{"id":"1","label":"A"},{"id":"1","label":"B"}]}`,
			wantErr: "trabajando_locations.json: duplicate region id: \"1\"",
		},
		{
			name:    "empty label",
			raw:     `{"regions":[{"id":"1","label":"  "}]}`,
			wantErr: "trabajando_locations.json: empty label for region id \"1\"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseTrabajandoCatalog([]byte(tt.raw))
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("parseTrabajandoCatalog() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseBNEValidation(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "empty regions",
			raw:     `{"regions":[]}`,
			wantErr: "bne_locations.json: regions list is empty",
		},
		{
			name:    "invalid region id",
			raw:     `{"regions":[{"id":0,"label":"Metropolitana"}]}`,
			wantErr: "bne_locations.json: invalid region id: 0",
		},
		{
			name:    "duplicate region id",
			raw:     `{"regions":[{"id":378,"label":"A"},{"id":378,"label":"B"}]}`,
			wantErr: "bne_locations.json: duplicate region id: 378",
		},
		{
			name:    "empty label",
			raw:     `{"regions":[{"id":378,"label":"  "}]}`,
			wantErr: "bne_locations.json: empty label for region id 378",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseBNECatalog([]byte(tt.raw))
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("parseBNECatalog() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseLaborumValidation(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "empty regions",
			raw:     `{"regions":[]}`,
			wantErr: "laborum_locations.json: regions list is empty",
		},
		{
			name:    "empty region slug",
			raw:     `{"regions":[{"slug":"  ","label":"Metropolitana"}]}`,
			wantErr: "laborum_locations.json: invalid region slug: \"\"",
		},
		{
			name:    "duplicate region slug",
			raw:     `{"regions":[{"slug":"chile|region-metropolitana","label":"A"},{"slug":"chile|region-metropolitana","label":"B"}]}`,
			wantErr: "laborum_locations.json: duplicate region slug: \"chile|region-metropolitana\"",
		},
		{
			name:    "empty label",
			raw:     `{"regions":[{"slug":"chile|region-metropolitana","label":"  "}]}`,
			wantErr: "laborum_locations.json: empty label for region slug \"chile|region-metropolitana\"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseLaborumCatalog([]byte(tt.raw))
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("parseLaborumCatalog() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseEmpleosPublicosValidation(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "empty regions",
			raw:     `{"regions":[]}`,
			wantErr: "empleospublicos_locations.json: regions list is empty",
		},
		{
			name:    "empty region value",
			raw:     `{"regions":[{"value":" ","label":"Metropolitana"}]}`,
			wantErr: "empleospublicos_locations.json: invalid region value: \"\"",
		},
		{
			name:    "duplicate region value",
			raw:     `{"regions":[{"value":"Región Metropolitana","label":"A"},{"value":"Región Metropolitana","label":"B"}]}`,
			wantErr: "empleospublicos_locations.json: duplicate region value: \"Región Metropolitana\"",
		},
		{
			name:    "empty label",
			raw:     `{"regions":[{"value":"Región Metropolitana","label":"  "}]}`,
			wantErr: "empleospublicos_locations.json: empty label for region value \"Región Metropolitana\"",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseEmpleosPublicosCatalog([]byte(tt.raw))
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("parseEmpleosPublicosCatalog() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadRejectsMalformedEmbeddedJSON(t *testing.T) {
	_, _, err := parseCountries([]byte(strings.Repeat("{", 2)))
	if err == nil || !strings.Contains(err.Error(), "parse countries.json") {
		t.Fatalf("parseCountries() error = %v, want parse error", err)
	}
}

func TestParseNegationCuesValidation(t *testing.T) {
	for _, test := range []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "unsupported language",
			raw:     `{"klingon":{"negations":["no"],"direct":[],"resets":[]}}`,
			wantErr: "negation_cues.json: unsupported languages: klingon",
		},
		{
			name:    "empty cue",
			raw:     `{"spanish":{"negations":[""],"direct":[],"resets":[]}}`,
			wantErr: "negation_cues.json: empty negations cue in spanish",
		},
		{
			name:    "no languages",
			raw:     `{}`,
			wantErr: "negation_cues.json: no languages",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseNegationCues([]byte(test.raw))
			if err == nil || err.Error() != test.wantErr {
				t.Fatalf("parseNegationCues() error = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestParseSeniorityCuesValidation(t *testing.T) {
	for _, test := range []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "empty vetoes",
			raw:     `{"high_seniority_vetoes":[],"junior_cues":["junior"]}`,
			wantErr: "seniority_cues.json: high_seniority_vetoes list is empty",
		},
		{
			name:    "empty junior cues",
			raw:     `{"high_seniority_vetoes":["senior"],"junior_cues":[]}`,
			wantErr: "seniority_cues.json: junior_cues list is empty",
		},
		{
			name:    "blank veto term",
			raw:     `{"high_seniority_vetoes":["  "],"junior_cues":["junior"]}`,
			wantErr: "seniority_cues.json: empty high_seniority_vetoes cue",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseSeniorityCues([]byte(test.raw))
			if err == nil || err.Error() != test.wantErr {
				t.Fatalf("parseSeniorityCues() error = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestParseRelevanceCuesValidation(t *testing.T) {
	for _, test := range []struct {
		name    string
		raw     string
		wantErr string
	}{
		{
			name:    "empty boilerplate cues",
			raw:     `{"generic_keywords":["desarrollo"],"boilerplate_cues":[]}`,
			wantErr: "relevance_cues.json: boilerplate_cues list is empty",
		},
		{
			name:    "blank generic keyword",
			raw:     `{"generic_keywords":[""],"boilerplate_cues":["igualdad de oportunidades"]}`,
			wantErr: "relevance_cues.json: empty generic_keywords cue",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := parseRelevanceCues([]byte(test.raw))
			if err == nil || err.Error() != test.wantErr {
				t.Fatalf("parseRelevanceCues() error = %v, want %q", err, test.wantErr)
			}
		})
	}
}
