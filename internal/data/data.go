// Package data embeds the editable JSON catalogs and exposes typed loaders.
package data

import (
	"context"
	"embed"
	"fmt"
)

//go:embed *.json
var catalogFiles embed.FS

const (
	countriesFile                   = "countries.json"
	chileCitiesFile                 = "chiletrabajos_cities.json"
	computrabajoLocationsFile       = "computrabajo_locations.json"
	firstJobLocationsFile           = "firstjob_locations.json"
	trabajandoLocationsFile         = "trabajando_locations.json"
	bneLocationsFile                = "bne_locations.json"
	laborumLocationsFile            = "laborum_locations.json"
	empleosPublicosLocationsFile    = "empleospublicos_locations.json"
	keywordAliasesFile              = "keyword_aliases.json"
	blacklistKeywordAliasGroupsFile = "blacklist_keyword_alias_groups.json"
	negationCuesFile                = "negation_cues.json"
	seniorityCuesFile               = "seniority_cues.json"
	relevanceCuesFile               = "relevance_cues.json"
	keywordPoliciesFile             = "keyword_policies.json"
)

// Catalog holds every embedded catalog after parsing and validation.
type Catalog struct {
	countries       []Country
	countriesByCode map[string]Country
	countryAliases  map[string]string
	chileCities     []ChileanCity
	computrabajo    ComputrabajoCatalog
	firstJob        FirstJobCatalog
	trabajando      TrabajandoCatalog
	bne             BNECatalog
	laborum         LaborumCatalog
	empleosPublicos EmpleosPublicosCatalog
	keywordAliases  map[string][]string
	blacklistGroups [][]string
	negationCues    map[string]NegationCues
	seniorityCues   SeniorityCues
	relevanceCues   RelevanceCues
	keywordPolicies KeywordPolicies
}

// Load reads, parses and validates all embedded JSON catalogs.
func Load(ctx context.Context) (*Catalog, error) {
	catalog := &Catalog{}

	files := []string{
		countriesFile,
		chileCitiesFile,
		computrabajoLocationsFile,
		firstJobLocationsFile,
		trabajandoLocationsFile,
		bneLocationsFile,
		laborumLocationsFile,
		empleosPublicosLocationsFile,
		keywordAliasesFile,
		blacklistKeywordAliasGroupsFile,
		negationCuesFile,
		seniorityCuesFile,
		relevanceCuesFile,
		keywordPoliciesFile,
	}
	for _, name := range files {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("load catalogs: %w", err)
		}

		raw, err := catalogFiles.ReadFile(name)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}

		switch name {
		case countriesFile:
			countries, aliases, err := parseCountries(raw)
			if err != nil {
				return nil, err
			}
			catalog.countries = countries
			catalog.countryAliases = aliases
			catalog.countriesByCode = make(map[string]Country, len(countries))
			for _, country := range countries {
				catalog.countriesByCode[country.Code] = country
			}
		case chileCitiesFile:
			catalog.chileCities, err = parseChileCities(raw)
		case computrabajoLocationsFile:
			catalog.computrabajo, err = parseComputrabajoCatalog(raw)
		case firstJobLocationsFile:
			catalog.firstJob, err = parseFirstJobCatalog(raw)
		case trabajandoLocationsFile:
			catalog.trabajando, err = parseTrabajandoCatalog(raw)
		case bneLocationsFile:
			catalog.bne, err = parseBNECatalog(raw)
		case laborumLocationsFile:
			catalog.laborum, err = parseLaborumCatalog(raw)
		case empleosPublicosLocationsFile:
			catalog.empleosPublicos, err = parseEmpleosPublicosCatalog(raw)
		case keywordAliasesFile:
			catalog.keywordAliases, err = parseKeywordAliases(raw)
		case blacklistKeywordAliasGroupsFile:
			catalog.blacklistGroups, err = parseBlacklistGroups(raw)
		case negationCuesFile:
			catalog.negationCues, err = parseNegationCues(raw)
		case seniorityCuesFile:
			catalog.seniorityCues, err = parseSeniorityCues(raw)
		case relevanceCuesFile:
			catalog.relevanceCues, err = parseRelevanceCues(raw)
		case keywordPoliciesFile:
			catalog.keywordPolicies, err = parseKeywordPolicies(raw)
		}
		if err != nil {
			return nil, err
		}
	}

	return catalog, nil
}

// Countries returns a copy of the country catalog.
func (c *Catalog) Countries() []Country {
	return append([]Country(nil), c.countries...)
}

// CountryByCode looks up a country by its uppercase ISO code.
func (c *Catalog) CountryByCode(code string) (Country, bool) {
	country, ok := c.countriesByCode[upper(code)]
	return country, ok
}

// CountryAliases returns a copy of the raw alias-to-code mapping.
func (c *Catalog) CountryAliases() map[string]string {
	aliases := make(map[string]string, len(c.countryAliases))
	for alias, code := range c.countryAliases {
		aliases[alias] = code
	}
	return aliases
}

// ChileCities returns a copy of the Chilean city catalog.
func (c *Catalog) ChileCities() []ChileanCity {
	return append([]ChileanCity(nil), c.chileCities...)
}

// Computrabajo returns the Computrabajo location catalog.
func (c *Catalog) Computrabajo() ComputrabajoCatalog {
	return c.computrabajo
}

// FirstJob returns the FirstJob location catalog.
func (c *Catalog) FirstJob() FirstJobCatalog {
	return c.firstJob
}

// Trabajando returns the Trabajando.com location catalog.
func (c *Catalog) Trabajando() TrabajandoCatalog {
	return c.trabajando
}

// BNE returns the BNE (bne.cl) location catalog.
func (c *Catalog) BNE() BNECatalog {
	return c.bne
}

// Laborum returns the Laborum.cl location catalog.
func (c *Catalog) Laborum() LaborumCatalog {
	return c.laborum
}

// EmpleosPublicos returns the Empleos Públicos location catalog.
func (c *Catalog) EmpleosPublicos() EmpleosPublicosCatalog {
	return c.empleosPublicos
}

// KeywordAliases returns a copy of the keyword alias mapping.
func (c *Catalog) KeywordAliases() map[string][]string {
	aliases := make(map[string][]string, len(c.keywordAliases))
	for keyword, variants := range c.keywordAliases {
		aliases[keyword] = append([]string(nil), variants...)
	}
	return aliases
}

// BlacklistKeywordAliasGroups returns a copy of the blacklist alias groups.
func (c *Catalog) BlacklistKeywordAliasGroups() [][]string {
	groups := make([][]string, len(c.blacklistGroups))
	for index, group := range c.blacklistGroups {
		groups[index] = append([]string(nil), group...)
	}
	return groups
}

// NegationCues returns a copy of the per-language negation cue catalog.
func (c *Catalog) NegationCues() map[string]NegationCues {
	cues := make(map[string]NegationCues, len(c.negationCues))
	for language, group := range c.negationCues {
		cues[language] = NegationCues{
			Negations: append([]string(nil), group.Negations...),
			Direct:    append([]string(nil), group.Direct...),
			Resets:    append([]string(nil), group.Resets...),
		}
	}
	return cues
}

// SeniorityCues returns a copy of the seniority veto and junior profile cues.
func (c *Catalog) SeniorityCues() SeniorityCues {
	return SeniorityCues{
		HighSeniorityVetoes: append([]string(nil), c.seniorityCues.HighSeniorityVetoes...),
		JuniorCues:          append([]string(nil), c.seniorityCues.JuniorCues...),
	}
}

// RelevanceCues returns a copy of the generic keywords and boilerplate cues.
func (c *Catalog) RelevanceCues() RelevanceCues {
	return RelevanceCues{
		GenericKeywords: append([]string(nil), c.relevanceCues.GenericKeywords...),
		BoilerplateCues: append([]string(nil), c.relevanceCues.BoilerplateCues...),
	}
}

// KeywordPolicies returns a copy of the per-policy keyword lists.
func (c *Catalog) KeywordPolicies() KeywordPolicies {
	return KeywordPolicies{
		TitleOnly:       append([]string(nil), c.keywordPolicies.TitleOnly...),
		ContextRequired: append([]string(nil), c.keywordPolicies.ContextRequired...),
		Normal:          append([]string(nil), c.keywordPolicies.Normal...),
	}
}
