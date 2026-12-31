package matching

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
)

// KeywordWeight represents how strongly a keyword signals relevance on its own.
type KeywordWeight string

const (
	// WeightLow marks short or generic/polysemic keywords that need corroboration.
	WeightLow KeywordWeight = "low"
	// WeightMedium marks standard single-word keywords.
	WeightMedium KeywordWeight = "medium"
	// WeightHigh marks multiword or highly specific keywords.
	WeightHigh KeywordWeight = "high"
)

// KeywordPolicy controls where and how strictly a keyword may match.
type KeywordPolicy string

const (
	// PolicyNormal allows matching in title or description.
	PolicyNormal KeywordPolicy = "normal"
	// PolicyContextRequired requires corroboration or non-ambiguous context
	// before promoting a match to ZoneGreen.
	PolicyContextRequired KeywordPolicy = "context_required"
	// PolicyTitleOnly restricts matches to the job title.
	PolicyTitleOnly KeywordPolicy = "title_only"
)

// KeywordRule configures matching weight and policy for a single keyword.
// Empty Weight or Policy fields fall back to DefaultKeywordRule.
type KeywordRule struct {
	Keyword string
	Weight  KeywordWeight
	Policy  KeywordPolicy
}

const (
	// shortKeywordMaxRunes classifies ultra-short terms (e.g. "it", "ti", "qa")
	// as low-weight context-required keywords in the base Go heuristic.
	shortKeywordMaxRunes = 3
	// maxClosingBoilerplateParagraphRunes bounds paragraph-level boilerplate
	// propagation so long mixed descriptions stay protected at sentence level.
	maxClosingBoilerplateParagraphRunes = 600
	// maxEnValoramosGap limits words allowed between "en" and "valoramos" in
	// company closing statements ("en <empresa> valoramos ...").
	maxEnValoramosGap = 5
)

var experienceNegationCues = map[string]struct{}{
	"sin experiencia":    {},
	"without experience": {},
	"no experience":      {},
	"sem experiencia":    {},
	"sans experience":    {},
	"keine erfahrung":    {},
	"ohne erfahrung":     {},
}

var abbreviationTokens = map[string]struct{}{
	"sr": {}, "sra": {}, "dr": {}, "dra": {}, "jr": {},
	"ing": {}, "lic": {}, "av": {}, "ej": {}, "etc": {}, "vs": {},
}

var closingValuesWords = map[string]struct{}{
	"diversidad": {}, "inclusion": {}, "inclusivo": {}, "inclusiva": {},
	"equidad": {}, "igualdad": {}, "respeto": {}, "diferencias": {},
	"sostenible": {}, "personas": {}, "talento": {}, "discapacidad": {},
	"genero": {},
}

var englishContextWords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "that": {}, "this": {}, "with": {},
	"you": {}, "your": {}, "our": {}, "are": {}, "was": {}, "were": {},
	"have": {}, "has": {}, "had": {}, "will": {}, "would": {}, "could": {},
	"should": {}, "can": {}, "may": {}, "might": {}, "from": {}, "into": {},
	"about": {}, "make": {}, "makes": {}, "made": {}, "keep": {}, "keeps": {},
	"work": {}, "works": {}, "help": {}, "helps": {}, "need": {}, "needs": {},
	"use": {}, "used": {}, "using": {}, "take": {}, "takes": {}, "give": {},
	"gives": {}, "get": {}, "gets": {}, "what": {}, "when": {}, "where": {},
	"which": {}, "while": {}, "who": {}, "how": {}, "why": {}, "because": {},
	"if": {}, "is": {}, "be": {}, "been": {}, "being": {}, "do": {},
	"does": {}, "did": {}, "not": {}, "but": {}, "all": {}, "any": {},
	"some": {}, "more": {}, "most": {}, "very": {}, "just": {}, "only": {},
	"also": {}, "their": {}, "them": {}, "they": {}, "we": {}, "us": {},
	"she": {}, "he": {}, "its": {}, "to": {}, "of": {}, "in": {},
	"on": {}, "at": {}, "by": {}, "as": {}, "or": {}, "an": {},
	"so": {}, "up": {}, "out": {}, "than": {}, "then": {}, "there": {},
	"here": {}, "ensure": {}, "ensuring": {}, "ensures": {}, "build": {},
	"building": {}, "bring": {}, "run": {}, "running": {}, "turn": {},
	"means": {}, "requires": {}, "easier": {}, "better": {}, "possible": {},
	"important": {}, "happens": {}, "happen": {}, "looks": {}, "seems": {},
	"feels": {}, "love": {}, "enjoy": {}, "thrive": {}, "matter": {},
	"matters": {}, "through": {}, "across": {}, "within": {}, "without": {},
	"whether": {}, "over": {}, "under": {}, "both": {}, "each": {}, "every": {},
	"own": {}, "sure": {}, "let": {}, "lets": {}, "want": {}, "wants": {},
	"now": {}, "stays": {},
}

var strongITNouns = map[string]struct{}{
	"support": {}, "helpdesk": {}, "ops": {}, "operations": {},
	"infrastructure": {}, "systems": {}, "system": {}, "department": {},
	"services": {}, "service": {}, "governance": {}, "administration": {},
	"administrator": {}, "specialist": {}, "technician": {}, "analyst": {},
	"engineer": {}, "manager": {}, "director": {}, "architect": {},
	"consultant": {}, "coordinator": {}, "desk": {}, "assets": {},
	"audit": {}, "compliance": {}, "budget": {}, "strategy": {},
	"roadmap": {}, "policy": {}, "policies": {}, "ticket": {}, "tickets": {},
	"projects": {}, "project": {}, "solutions": {}, "management": {},
	"security": {}, "network": {}, "team": {}, "staff": {},
	"area": {}, "equipo": {}, "mesa": {}, "soporte": {}, "proyectos": {},
	"sector": {}, "industria": {}, "perfil": {}, "perfiles": {},
	"consultora": {}, "mundo": {}, "rol": {}, "roles": {},
}

var itPredecessorVerbs = map[string]struct{}{
	"make": {}, "makes": {}, "made": {}, "let": {}, "lets": {},
	"help": {}, "helps": {}, "have": {}, "has": {}, "had": {},
	"does": {}, "did": {}, "will": {}, "would": {}, "could": {},
	"should": {}, "can": {}, "may": {}, "might": {}, "that": {},
	"which": {}, "when": {}, "if": {}, "ensure": {}, "ensuring": {},
	"ensures": {}, "want": {}, "wants": {}, "need": {}, "needs": {},
}

// DefaultKeywordRule derives the base Go heuristic rule for a keyword when no
// external profiler rule is supplied.
func (m *Matcher) DefaultKeywordRule(keyword string) KeywordRule {
	norm := Normalize(keyword)
	rule := KeywordRule{
		Keyword: keyword,
		Weight:  WeightMedium,
		Policy:  PolicyNormal,
	}
	if norm == "" {
		return rule
	}
	if len(strings.Fields(norm)) >= 2 {
		rule.Weight = WeightHigh
		rule.Policy = PolicyNormal
		return rule
	}
	if utf8.RuneCountInString(norm) <= shortKeywordMaxRunes {
		rule.Weight = WeightLow
		rule.Policy = PolicyContextRequired
		return rule
	}
	if m != nil {
		if _, generic := m.genericKeywords[norm]; generic {
			rule.Weight = WeightLow
			rule.Policy = PolicyContextRequired
			return rule
		}
	}
	return rule
}

func (m *Matcher) resolveRule(rule KeywordRule) KeywordRule {
	defaults := m.DefaultKeywordRule(rule.Keyword)
	switch rule.Weight {
	case WeightLow, WeightMedium, WeightHigh:
	default:
		rule.Weight = defaults.Weight
	}
	switch rule.Policy {
	case PolicyNormal, PolicyContextRequired, PolicyTitleOnly:
	default:
		rule.Policy = defaults.Policy
	}
	return rule
}

func (r KeywordRule) isLowOrContextRequired() bool {
	return r.Weight == WeightLow || r.Policy == PolicyContextRequired
}

type evalOptions struct {
	allowMultiwordDescription         bool
	ignoreExperienceNegationForJunior bool
	vetoJuniorCueOnSeniorTitle        bool
}

type matchCandidate struct {
	rule    KeywordRule
	field   MatchField
	snippet string
	reason  string
}

type matchOutcome struct {
	candidate   matchCandidate
	valid       bool
	boilerplate bool
	itPronoun   bool
}

// EvaluateKeywordsWithRules evaluates the configured keyword rules against a
// job and classifies the result into ZoneGreen, ZoneGray or ZoneRed.
func (m *Matcher) EvaluateKeywordsWithRules(j job.Job, rules []KeywordRule) MatchResult {
	return m.evaluateRules(j, rules, evalOptions{})
}

// EvaluateRoleAlert evaluates a Discord role alert against a job. When the role
// name or its keywords identify a junior/entry-level profile, high-seniority
// titles are vetoed with ZoneRed (respecting the "semi senior"/"semi sr"
// exceptions). Multiword phrases (e.g. "entry level", "sin experiencia",
// "primer empleo") are also matched in descriptions while respecting negation.
func (m *Matcher) EvaluateRoleAlert(j job.Job, alertKeywords []string, roleName string) MatchResult {
	if len(alertKeywords) == 0 {
		return MatchResult{Zone: ZoneRed, Reason: "no role alert keywords"}
	}
	rules := make([]KeywordRule, 0, len(alertKeywords))
	for _, keyword := range alertKeywords {
		rules = append(rules, m.DefaultKeywordRule(keyword))
	}
	isJunior := m.isJuniorRoleAlert(roleName, alertKeywords)
	if isJunior {
		if veto, found := m.titleHighSeniorityVeto(j.Title); found {
			return MatchResult{
				Matched: false,
				Zone:    ZoneRed,
				Reason:  fmt.Sprintf("seniority veto in title: %s", veto),
			}
		}
	}
	return m.evaluateRules(j, rules, evalOptions{
		allowMultiwordDescription:         true,
		ignoreExperienceNegationForJunior: true,
		vetoJuniorCueOnSeniorTitle:        !isJunior,
	})
}

func (m *Matcher) evaluateRules(j job.Job, rules []KeywordRule, opts evalOptions) MatchResult {
	if len(rules) == 0 {
		return MatchResult{Zone: ZoneRed, Reason: "no keyword match"}
	}

	normalizedTitle := Normalize(j.Title)
	var parsedDesc *parsedDescription
	titleVeto := ""
	titleVetoChecked := false
	getTitleVeto := func() string {
		if !titleVetoChecked {
			titleVeto, _ = m.titleHighSeniorityVeto(j.Title)
			titleVetoChecked = true
		}
		return titleVeto
	}

	seen := make(map[string]struct{}, len(rules))
	validCount := 0
	nonEmptyCount := 0
	var bestGreen *matchCandidate
	var bestValid *matchCandidate
	sawBoilerplate := false
	sawITPronoun := false
	sawSeniorityVeto := ""

	for _, rawRule := range rules {
		norm := Normalize(rawRule.Keyword)
		if norm == "" {
			continue
		}
		nonEmptyCount++
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		rule := m.resolveRule(rawRule)

		outcome := m.evaluateRule(j, normalizedTitle, &parsedDesc, rule, opts)
		if outcome.boilerplate {
			sawBoilerplate = true
		}
		if outcome.itPronoun {
			sawITPronoun = true
		}
		if !outcome.valid {
			continue
		}
		if opts.vetoJuniorCueOnSeniorTitle && m.isJuniorKeyword(rule.Keyword) {
			if veto := getTitleVeto(); veto != "" {
				sawSeniorityVeto = veto
				continue
			}
		}

		validCount++
		cand := outcome.candidate
		if bestValid == nil || prefersCandidate(cand, *bestValid) {
			copied := cand
			bestValid = &copied
		}
		if !rule.isLowOrContextRequired() {
			if bestGreen == nil || prefersCandidate(cand, *bestGreen) {
				copied := cand
				bestGreen = &copied
			}
		}
	}

	if nonEmptyCount == 0 {
		return MatchResult{Zone: ZoneRed, Reason: "empty keyword"}
	}
	if validCount == 0 {
		reason := "no keyword match"
		switch {
		case sawSeniorityVeto != "":
			reason = fmt.Sprintf("seniority veto in title: %s", sawSeniorityVeto)
		case sawBoilerplate && sawITPronoun:
			reason = "match only in boilerplate or english pronoun"
		case sawBoilerplate:
			reason = "match only in boilerplate"
		case sawITPronoun:
			reason = "it matched as english pronoun"
		}
		return MatchResult{Matched: false, Zone: ZoneRed, Reason: reason}
	}

	if bestGreen != nil {
		return MatchResult{
			Matched: true,
			Keyword: bestGreen.rule.Keyword,
			Field:   bestGreen.field,
			Snippet: bestGreen.snippet,
			Zone:    ZoneGreen,
			Reason:  bestGreen.reason,
		}
	}
	// Every valid match left here is low-weight or context-required. Even
	// several generic terms are not enough to promote to green; keep them in
	// the gray zone so the relevance judge can evaluate the context.
	reason := "low-weight keyword alone in description"
	if validCount > 1 {
		reason = "low-weight keywords need context"
	}
	if bestValid.field == FieldTitle || bestValid.field == FieldTitleAlias {
		reason = "ambiguous keyword in title needs context"
	}
	return MatchResult{
		Matched: true,
		Keyword: bestValid.rule.Keyword,
		Field:   bestValid.field,
		Snippet: bestValid.snippet,
		Zone:    ZoneGray,
		Reason:  reason,
	}
}

func prefersCandidate(candidate, current matchCandidate) bool {
	return fieldPriority(candidate.field) > fieldPriority(current.field)
}

func fieldPriority(field MatchField) int {
	switch field {
	case FieldTitle:
		return 3
	case FieldTitleAlias:
		return 2
	case FieldDescription:
		return 1
	default:
		return 0
	}
}

func (m *Matcher) evaluateRule(
	j job.Job,
	normalizedTitle string,
	parsedDesc **parsedDescription,
	rule KeywordRule,
	opts evalOptions,
) matchOutcome {
	variants := m.KeywordVariants(rule.Keyword)
	if len(variants) == 0 {
		return matchOutcome{}
	}

	sawITPronoun := false

	// 1. Exact phrase match in title (with English pronoun guard for "it").
	for index, variant := range variants {
		if variant == "it" {
			found, pronounOnly := findNonPronounITInRaw(j.Title)
			if found {
				start, end, ok := findNormalizedTerm(normalizedTitle, variant)
				if !ok {
					start, end = 0, len(normalizedTitle)
				}
				field, reason := FieldTitle, "keyword found in title"
				if index > 0 {
					field, reason = FieldTitleAlias, "alias found in title"
				}
				return matchOutcome{
					valid: true,
					candidate: matchCandidate{
						rule:    rule,
						field:   field,
						snippet: snippetAround(normalizedTitle, start, end),
						reason:  reason,
					},
				}
			}
			if pronounOnly {
				sawITPronoun = true
			}
			continue
		}
		if start, end, found := findNormalizedTerm(normalizedTitle, variant); found {
			field, reason := FieldTitle, "keyword found in title"
			if index > 0 {
				field, reason = FieldTitleAlias, "alias found in title"
			}
			return matchOutcome{
				valid: true,
				candidate: matchCandidate{
					rule:    rule,
					field:   field,
					snippet: snippetAround(normalizedTitle, start, end),
					reason:  reason,
				},
			}
		}
	}

	// 2. Strict multiword alias matching in title: every word in the alias must
	// appear as a whole word in the title (no permissive 0.5 partial overlap).
	for index, variant := range variants {
		if index == 0 {
			continue
		}
		words := strings.Fields(variant)
		if len(words) <= 1 {
			continue
		}
		if allTitleWordsMatch(normalizedTitle, words) {
			return matchOutcome{
				valid: true,
				candidate: matchCandidate{
					rule:    rule,
					field:   FieldTitleAlias,
					snippet: titleSnippet(normalizedTitle),
					reason:  "all alias words found in title",
				},
			}
		}
	}

	if rule.Policy == PolicyTitleOnly {
		return matchOutcome{itPronoun: sawITPronoun}
	}

	// 3. Description matching (skipping boilerplate segments and respecting
	// negations and the English pronoun guard for "it").
	if *parsedDesc == nil {
		desc := m.parseDescription(j.Description)
		*parsedDesc = &desc
	}
	desc := *parsedDesc

	var ignoredNegations map[string]struct{}
	if opts.ignoreExperienceNegationForJunior && m.isJuniorKeyword(rule.Keyword) {
		ignoredNegations = experienceNegationCues
	}

	sawBoilerplate := false
	for _, variant := range variants {
		words := strings.Fields(variant)
		if len(words) > 1 && !opts.allowMultiwordDescription {
			continue
		}
		if variant == "it" {
			cand, boilerplate, pronoun := m.findITInDescription(desc, rule, ignoredNegations)
			if cand != nil {
				return matchOutcome{valid: true, candidate: *cand}
			}
			if boilerplate {
				sawBoilerplate = true
			}
			if pronoun {
				sawITPronoun = true
			}
			continue
		}
		cand, boilerplate := m.findVariantInDescription(desc, variant, rule, ignoredNegations)
		if cand != nil {
			return matchOutcome{valid: true, candidate: *cand}
		}
		if boilerplate {
			sawBoilerplate = true
		}
	}

	return matchOutcome{
		boilerplate: sawBoilerplate,
		itPronoun:   sawITPronoun,
	}
}

func allTitleWordsMatch(normalizedTitle string, words []string) bool {
	if len(words) == 0 {
		return false
	}
	for _, word := range words {
		if !containsNormalizedTerm(normalizedTitle, word) {
			return false
		}
	}
	return true
}

func (m *Matcher) findVariantInDescription(
	desc *parsedDescription,
	variant string,
	rule KeywordRule,
	ignoredNegations map[string]struct{},
) (*matchCandidate, bool) {
	sawBoilerplate := false
	for _, seg := range desc.segments {
		start, end, found := findPositiveNormalizedTermInRange(
			desc.normalized, variant, seg.start, seg.end, m.negation, ignoredNegations,
		)
		if !found {
			continue
		}
		if seg.boilerplate {
			sawBoilerplate = true
			continue
		}
		return &matchCandidate{
			rule:    rule,
			field:   FieldDescription,
			snippet: snippetAround(desc.normalized, start, end),
			reason:  "keyword found in description",
		}, false
	}
	return nil, sawBoilerplate
}

func (m *Matcher) findITInDescription(
	desc *parsedDescription,
	rule KeywordRule,
	ignoredNegations map[string]struct{},
) (*matchCandidate, bool, bool) {
	sawBoilerplate := false
	sawPronoun := false
	for _, seg := range desc.segments {
		normStart, normEnd, matched, pronounOnly := m.findValidITInSegment(
			desc.normalized, seg, ignoredNegations,
		)
		if !matched {
			if pronounOnly {
				sawPronoun = true
			}
			continue
		}
		if seg.boilerplate {
			sawBoilerplate = true
			continue
		}
		return &matchCandidate{
			rule:    rule,
			field:   FieldDescription,
			snippet: snippetAround(desc.normalized, normStart, normEnd),
			reason:  "keyword found in description",
		}, false, false
	}
	return nil, sawBoilerplate, sawPronoun
}

func (m *Matcher) findValidITInSegment(
	normalizedDesc string,
	seg descSegment,
	ignoredNegations map[string]struct{},
) (int, int, bool, bool) {
	tokens, englishCount, mostlyAllCaps := analyzeRawWords(seg.raw)
	if len(tokens) == 0 {
		return 0, 0, false, false
	}

	sawPronoun := false
	for idx, tok := range tokens {
		if tok.lower != "it" {
			continue
		}
		if isPronounToken(tokens, idx, englishCount, mostlyAllCaps) {
			sawPronoun = true
			continue
		}
		normStart := normalizedPrefixOffset(seg.raw[:tok.start], seg.start)
		normEnd := normStart + len("it")
		if normEnd > seg.end {
			continue
		}
		if m.negation.negatesIgnoring(normalizedDesc, normStart, ignoredNegations) {
			continue
		}
		return normStart, normEnd, true, false
	}
	return 0, 0, false, sawPronoun
}

func findNonPronounITInRaw(raw string) (bool, bool) {
	tokens, englishCount, mostlyAllCaps := analyzeRawWords(raw)
	if len(tokens) == 0 {
		return false, false
	}

	sawPronoun := false
	for idx, tok := range tokens {
		if tok.lower != "it" {
			continue
		}
		if isPronounToken(tokens, idx, englishCount, mostlyAllCaps) {
			sawPronoun = true
			continue
		}
		return true, false
	}
	return false, sawPronoun
}

func analyzeRawWords(raw string) ([]rawWord, int, bool) {
	tokens := scanRawWords(raw)
	if len(tokens) == 0 {
		return nil, 0, false
	}
	englishCount := 0
	allCapsCount := 0
	nonShortAlpha := 0
	for _, tok := range tokens {
		if _, ok := englishContextWords[tok.lower]; ok {
			englishCount++
		}
		if tok.alphaLen >= 2 {
			nonShortAlpha++
			if tok.allUpper {
				allCapsCount++
			}
		}
	}
	mostlyAllCaps := nonShortAlpha >= 2 && allCapsCount*2 > nonShortAlpha
	return tokens, englishCount, mostlyAllCaps
}

func normalizedPrefixOffset(rawPrefix string, segStart int) int {
	prefixNorm := Normalize(rawPrefix)
	if prefixNorm == "" {
		return segStart
	}
	last, _ := utf8.DecodeLastRuneInString(rawPrefix)
	if unicode.IsSpace(last) {
		return segStart + len(prefixNorm) + 1
	}
	return segStart + len(prefixNorm)
}

type rawWord struct {
	raw      string
	lower    string
	start    int
	end      int
	allUpper bool
	alphaLen int
}

func scanRawWords(text string) []rawWord {
	words := make([]rawWord, 0)
	inWord := false
	start := 0
	for i, r := range text {
		isWord := isWordRune(r) || (inWord && r == '\'' && hasLetterAhead(text, i+1))
		if isWord && !inWord {
			start = i
			inWord = true
			continue
		}
		if !isWord && inWord {
			words = append(words, buildRawWord(text[start:i], start, i))
			inWord = false
		}
	}
	if inWord {
		words = append(words, buildRawWord(text[start:], start, len(text)))
	}
	return words
}

func hasLetterAhead(text string, idx int) bool {
	if idx >= len(text) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(text[idx:])
	return unicode.IsLetter(r)
}

func buildRawWord(raw string, start, end int) rawWord {
	alphaLen := 0
	hasLower := false
	hasUpper := false
	for _, r := range raw {
		if unicode.IsLetter(r) {
			alphaLen++
			if unicode.IsLower(r) {
				hasLower = true
			}
			if unicode.IsUpper(r) {
				hasUpper = true
			}
		}
	}
	return rawWord{
		raw:      raw,
		lower:    Normalize(raw),
		start:    start,
		end:      end,
		allUpper: hasUpper && !hasLower,
		alphaLen: alphaLen,
	}
}

func isPronounToken(tokens []rawWord, idx, englishCount int, mostlyAllCaps bool) bool {
	tok := tokens[idx]
	prev := ""
	if idx > 0 {
		prev = tokens[idx-1].lower
	}
	next := ""
	if idx+1 < len(tokens) {
		next = tokens[idx+1].lower
	}
	_, prevEnglish := englishContextWords[prev]
	_, nextEnglish := englishContextWords[next]
	_, nextITNoun := strongITNouns[next]
	_, prevVerb := itPredecessorVerbs[prev]
	strongTechFollow := nextITNoun && !prevVerb

	if tok.raw == "IT" {
		if !mostlyAllCaps {
			return false
		}
		if strongTechFollow {
			return false
		}
		return prevEnglish || nextEnglish || englishCount >= 2
	}

	if tok.raw == "It" && strongTechFollow {
		return false
	}
	if strongTechFollow && tok.raw == "it" && !prevVerb && !nextEnglish {
		return false
	}
	return prevEnglish || nextEnglish || englishCount >= 2
}

type descSegment struct {
	raw         string
	norm        string
	start       int
	end         int
	boilerplate bool
}

type parsedDescription struct {
	normalized string
	segments   []descSegment
}

func (m *Matcher) parseDescription(raw string) parsedDescription {
	truncated := truncateMatchRunes(raw, maxMatchDescriptionRunes)
	paragraphs := splitParagraphs(truncated)
	if len(paragraphs) == 0 {
		return parsedDescription{}
	}

	segments := make([]descSegment, 0, len(paragraphs))
	paraBounds := make([][2]int, 0, len(paragraphs))
	var builder strings.Builder

	for _, paragraph := range paragraphs {
		sentences := splitSentences(paragraph)
		segStartIdx := len(segments)
		paraHasCue := false
		for _, sentence := range sentences {
			norm := Normalize(sentence)
			if norm == "" {
				continue
			}
			if builder.Len() > 0 {
				builder.WriteByte(' ')
			}
			start := builder.Len()
			builder.WriteString(norm)
			end := builder.Len()
			isBoilerplate := m.isBoilerplateSegment(norm)
			if isBoilerplate {
				paraHasCue = true
			}
			segments = append(segments, descSegment{
				raw:         sentence,
				norm:        norm,
				start:       start,
				end:         end,
				boilerplate: isBoilerplate,
			})
		}
		segEndIdx := len(segments)
		if segEndIdx > segStartIdx {
			paraBounds = append(paraBounds, [2]int{segStartIdx, segEndIdx})
			// For multi-paragraph descriptions, propagate boilerplate across a
			// short trailing D&I paragraph (or a short non-leading paragraph
			// whose opening sentence is a boilerplate cue) so follow-up closing
			// sentences are not matched in isolation.
			paraRunes := utf8.RuneCountInString(paragraph)
			paraIdx := len(paraBounds) - 1
			if len(paragraphs) >= 2 && paraIdx > 0 && paraRunes <= maxClosingBoilerplateParagraphRunes && paraHasCue {
				isLast := paraIdx == len(paragraphs)-1
				if isLast || segments[segStartIdx].boilerplate {
					for i := segStartIdx; i < segEndIdx; i++ {
						segments[i].boilerplate = true
					}
				}
			}
		}
	}

	return parsedDescription{
		normalized: builder.String(),
		segments:   segments,
	}
}

func splitParagraphs(text string) []string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	paragraphs := make([]string, 0, len(lines))
	var current strings.Builder
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if current.Len() > 0 {
				paragraphs = append(paragraphs, current.String())
				current.Reset()
			}
			continue
		}
		// Join single-newline lines within the same block so paragraph-level
		// boilerplate propagation covers a short heading plus follow-up line.
		if current.Len() > 0 {
			current.WriteByte(' ')
		}
		current.WriteString(trimmed)
	}
	if current.Len() > 0 {
		paragraphs = append(paragraphs, current.String())
	}
	return paragraphs
}

func splitSentences(text string) []string {
	sentences := make([]string, 0)
	start := 0
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r == '.' || r == '!' || r == '?' || r == ';' {
			nextIdx := i + size
			if nextIdx == len(text) {
				if part := strings.TrimSpace(text[start:]); part != "" {
					sentences = append(sentences, part)
				}
				start = len(text)
				break
			}
			nextRune, _ := utf8.DecodeRuneInString(text[nextIdx:])
			if unicode.IsSpace(nextRune) && (r != '.' || !isAbbreviationBeforeDot(text[start:i])) {
				if part := strings.TrimSpace(text[start:nextIdx]); part != "" {
					sentences = append(sentences, part)
				}
				for nextIdx < len(text) {
					ws, wsSize := utf8.DecodeRuneInString(text[nextIdx:])
					if !unicode.IsSpace(ws) {
						break
					}
					nextIdx += wsSize
				}
				start = nextIdx
				i = nextIdx
				continue
			}
		}
		i += size
	}
	if start < len(text) {
		if part := strings.TrimSpace(text[start:]); part != "" {
			sentences = append(sentences, part)
		}
	}
	return sentences
}

func isAbbreviationBeforeDot(prefix string) bool {
	fields := strings.Fields(prefix)
	if len(fields) == 0 {
		return false
	}
	last := strings.TrimLeft(fields[len(fields)-1], "([\"'¿¡")
	if strings.ContainsRune(last, '.') {
		return true
	}
	_, ok := abbreviationTokens[Normalize(last)]
	return ok
}

func (m *Matcher) isBoilerplateSegment(normalized string) bool {
	if normalized == "" {
		return false
	}
	if m != nil {
		for _, cue := range m.boilerplateCues {
			if containsNormalizedTerm(normalized, cue) {
				return true
			}
		}
	}
	return hasEnEmpresaValoramos(normalized)
}

// hasEnEmpresaValoramos detects closing corporate statements matching
// "en <empresa> valoramos ..." when followed by D&I or corporate values cues,
// without flagging genuine technical requirements.
func hasEnEmpresaValoramos(normalized string) bool {
	for offset := 0; offset < len(normalized); {
		start, end, found := findNormalizedTerm(normalized[offset:], "en")
		if !found {
			return false
		}
		absStart := offset + start
		absEnd := offset + end
		offset = absEnd

		if hasWordBefore(normalized, absStart) {
			continue
		}
		rest := strings.TrimSpace(normalized[absEnd:])
		fields := strings.Fields(rest)
		limit := maxEnValoramosGap
		if len(fields)-1 < limit {
			limit = len(fields) - 1
		}
		for gap := 1; gap <= limit; gap++ {
			candidate := strings.Trim(fields[gap], ",.;:!?()[]{}\"'")
			if candidate != "valoramos" {
				continue
			}
			tail := strings.Join(fields[gap+1:], " ")
			if containsClosingValuesWord(tail) {
				return true
			}
		}
	}
	return false
}

func containsClosingValuesWord(text string) bool {
	for _, field := range strings.Fields(text) {
		clean := strings.Trim(field, ",.;:!?()[]{}\"'")
		if _, ok := closingValuesWords[clean]; ok {
			return true
		}
	}
	return false
}

func (m *Matcher) titleHighSeniorityVeto(title string) (string, bool) {
	if m == nil || len(m.highSeniorityVetoes) == 0 {
		return "", false
	}
	normalizedTitle := Normalize(title)
	if normalizedTitle == "" {
		return "", false
	}
	for _, veto := range m.highSeniorityVetoes {
		if _, _, found := findNormalizedTerm(normalizedTitle, veto); found {
			return veto, true
		}
	}
	return "", false
}

func (m *Matcher) isJuniorRoleAlert(roleName string, alertKeywords []string) bool {
	if m == nil || len(m.juniorCues) == 0 {
		return false
	}
	if roleName != "" {
		normalizedRole := Normalize(roleName)
		for _, cue := range m.juniorCues {
			if containsNormalizedTerm(normalizedRole, cue) {
				return true
			}
		}
	}
	nonEmpty := 0
	for _, keyword := range alertKeywords {
		if Normalize(keyword) == "" {
			continue
		}
		nonEmpty++
		if !m.isJuniorKeyword(keyword) {
			return false
		}
	}
	return nonEmpty > 0
}

func (m *Matcher) isJuniorKeyword(keyword string) bool {
	if m == nil || len(m.juniorCues) == 0 {
		return false
	}
	normalized := Normalize(keyword)
	if normalized == "" {
		return false
	}
	for _, cue := range m.juniorCues {
		if containsNormalizedTerm(normalized, cue) {
			return true
		}
	}
	return false
}
