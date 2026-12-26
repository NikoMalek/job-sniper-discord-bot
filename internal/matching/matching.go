// Package matching applies keyword, blacklist and language filters to jobs.
package matching

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/data"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
)

// Matcher holds the embedded catalog data needed by keyword, relevance,
// blacklist and seniority matching. Its maps and slices are read-only after
// construction and safe to share.
type Matcher struct {
	keywordAliases      map[string][]string
	blacklistGroups     [][]string
	negation            *negationFilter
	language            *languageFilter
	genericKeywords     map[string]struct{}
	boilerplateCues     []string
	highSeniorityVetoes []string
	juniorCues          []string
}

// New loads the embedded catalogs and builds a matcher with the shared
// language detector.
func New(ctx context.Context) (*Matcher, error) {
	catalog, err := data.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("load matching catalogs: %w", err)
	}
	return NewWithCatalog(catalog, nil), nil
}

// NewWithCatalog builds a matcher from an already-loaded catalog. A nil
// detector selects the package-level detector that is built once.
func NewWithCatalog(catalog *data.Catalog, detector Detector) *Matcher {
	matcher := &Matcher{
		language: newLanguageFilter(detector),
		negation: newNegationFilter(nil),
	}
	if catalog == nil {
		return matcher
	}
	matcher.keywordAliases = catalog.KeywordAliases()
	matcher.blacklistGroups = catalog.BlacklistKeywordAliasGroups()
	matcher.negation = newNegationFilter(catalog.NegationCues())

	seniority := catalog.SeniorityCues()
	matcher.highSeniorityVetoes = normalizeUniqueList(seniority.HighSeniorityVetoes)
	matcher.juniorCues = normalizeUniqueList(seniority.JuniorCues)

	relevance := catalog.RelevanceCues()
	matcher.genericKeywords = make(map[string]struct{}, len(relevance.GenericKeywords))
	for _, keyword := range normalizeUniqueList(relevance.GenericKeywords) {
		matcher.genericKeywords[keyword] = struct{}{}
	}
	matcher.boilerplateCues = normalizeUniqueList(relevance.BoilerplateCues)
	return matcher
}

func normalizeUniqueList(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		norm := Normalize(value)
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		result = append(result, norm)
	}
	return result
}

// accentFolding approximates NFKD plus casefold for Latin characters without
// adding a Unicode normalization dependency.
var accentFolding = map[rune]string{
	'à': "a", 'á': "a", 'â': "a", 'ã': "a", 'ä': "a", 'å': "a",
	'ā': "a", 'ă': "a", 'ą': "a",
	'ç': "c", 'ć': "c", 'ĉ': "c", 'ċ': "c", 'č': "c",
	'ď': "d",
	'è': "e", 'é': "e", 'ê': "e", 'ë': "e", 'ē': "e", 'ė': "e", 'ę': "e", 'ě': "e",
	'ĝ': "g", 'ğ': "g", 'ġ': "g", 'ģ': "g", 'ĥ': "h",
	'ì': "i", 'í': "i", 'î': "i", 'ï': "i", 'ĩ': "i", 'ī': "i", 'ĭ': "i", 'ĳ': "ij",
	'ĺ': "l", 'ļ': "l", 'ľ': "l", 'ŀ': "l",
	'ñ': "n", 'ń': "n", 'ņ': "n", 'ň': "n",
	'ò': "o", 'ó': "o", 'ô': "o", 'õ': "o", 'ö': "o",
	'ō': "o", 'ŏ': "o", 'ő': "o",
	'ŕ': "r", 'ŗ': "r", 'ř': "r",
	'ś': "s", 'ŝ': "s", 'ş': "s", 'š': "s",
	'ţ': "t", 'ť': "t",
	'ù': "u", 'ú': "u", 'û': "u", 'ü': "u", 'ũ': "u", 'ū': "u", 'ŭ': "u", 'ů': "u", 'ű': "u", 'ų': "u",
	'ý': "y", 'ÿ': "y",
	'ź': "z", 'ż': "z", 'ž': "z",
	'ß': "ss",
}

// Normalize folds accent and case differences and collapses whitespace.
func Normalize(value string) string {
	var builder strings.Builder
	for _, r := range strings.ToLower(value) {
		if replacement, ok := accentFolding[r]; ok {
			builder.WriteString(replacement)
			continue
		}
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		builder.WriteRune(r)
	}
	return strings.Join(strings.Fields(builder.String()), " ")
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

func hasWordBefore(value string, index int) bool {
	if index <= 0 {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(value[:index])
	return isWordRune(r)
}

func hasWordAfter(value string, index int) bool {
	if index >= len(value) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(value[index:])
	return isWordRune(r)
}

// ContainsTerm reports whether term appears in text as a whole word after
// normalization. It is equivalent to the Python regex with non-word lookaround.
func ContainsTerm(text, term string) bool {
	normalizedText := Normalize(text)
	normalizedTerm := Normalize(term)
	return containsNormalizedTerm(normalizedText, normalizedTerm)
}

// findNormalizedTerm locates the first whole-word occurrence of term in
// normalizedText, respecting the "semi senior" exception. It returns the
// byte span of the match so callers can build context snippets.
func findNormalizedTerm(normalizedText, normalizedTerm string) (int, int, bool) {
	if normalizedTerm == "" {
		return 0, 0, false
	}
	for offset := 0; offset <= len(normalizedText)-len(normalizedTerm); {
		index := strings.Index(normalizedText[offset:], normalizedTerm)
		if index < 0 {
			return 0, 0, false
		}
		start := offset + index
		end := start + len(normalizedTerm)
		if !hasWordBefore(normalizedText, start) && !hasWordAfter(normalizedText, end) {
			if !isBlockedSeniorMatch(normalizedText, normalizedTerm, start) {
				return start, end, true
			}
		}
		offset = start + 1
	}
	return 0, 0, false
}

func containsNormalizedTerm(normalizedText, normalizedTerm string) bool {
	_, _, found := findNormalizedTerm(normalizedText, normalizedTerm)
	return found
}

// findPositiveNormalizedTerm behaves like findNormalizedTerm but also
// discards occurrences governed by a negation cue.
func findPositiveNormalizedTerm(
	normalizedText, normalizedTerm string, filter *negationFilter,
) (int, int, bool) {
	return findPositiveNormalizedTermInRange(normalizedText, normalizedTerm, 0, len(normalizedText), filter, nil)
}

func findPositiveNormalizedTermInRange(
	normalizedText, normalizedTerm string,
	rangeStart, rangeEnd int,
	filter *negationFilter,
	ignoredNegations map[string]struct{},
) (int, int, bool) {
	if normalizedTerm == "" || rangeEnd-rangeStart < len(normalizedTerm) {
		return 0, 0, false
	}
	for offset := rangeStart; offset <= rangeEnd-len(normalizedTerm); {
		index := strings.Index(normalizedText[offset:rangeEnd], normalizedTerm)
		if index < 0 {
			return 0, 0, false
		}
		start := offset + index
		end := start + len(normalizedTerm)
		if !hasWordBefore(normalizedText, start) && !hasWordAfter(normalizedText, end) &&
			!isBlockedSeniorMatch(normalizedText, normalizedTerm, start) &&
			!filter.negatesIgnoring(normalizedText, start, ignoredNegations) {
			return start, end, true
		}
		offset = start + 1
	}
	return 0, 0, false
}

func isBlockedSeniorMatch(normalizedText, normalizedTerm string, start int) bool {
	if normalizedTerm != "senior" && normalizedTerm != "sr" {
		return false
	}
	prefix := strings.TrimRight(normalizedText[:start], "- ")
	if !strings.HasSuffix(prefix, "semi") {
		return false
	}
	return !hasWordBefore(prefix, len(prefix)-len("semi"))
}

// KeywordVariants returns the normalized keyword followed by its catalog aliases.
func (m *Matcher) KeywordVariants(keyword string) []string {
	term := Normalize(keyword)
	if term == "" {
		return nil
	}
	variants := []string{term}
	return append(variants, m.keywordAliases[term]...)
}

// maxMatchDescriptionRunes bounds the description length normalized and
// scanned for keyword matches to prevent excessive CPU work on huge postings.
const maxMatchDescriptionRunes = 20000

func truncateMatchRunes(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	count := 0
	cut := -1
	for index := range value {
		if count == limit {
			cut = index
			break
		}
		count++
	}
	if cut < 0 {
		return value
	}
	// If the truncation splits a word in half (including combining marks
	// stripped by Normalize), drop the incomplete trailing word so it cannot
	// turn a longer token (e.g. "pythonista" or "cafe\u0301teria") into a false
	// whole-word match.
	nextRune, _ := utf8.DecodeRuneInString(value[cut:])
	if isWordOrCombiningRune(nextRune) {
		for cut > 0 {
			prevRune, size := utf8.DecodeLastRuneInString(value[:cut])
			if !isWordOrCombiningRune(prevRune) {
				break
			}
			cut -= size
		}
	}
	return value[:cut]
}

func isWordOrCombiningRune(r rune) bool {
	return isWordRune(r) || unicode.Is(unicode.Mn, r)
}

// MatchZone classifies how strongly a job matches the configured keywords.
type MatchZone string

const (
	// ZoneGreen marks a confident match that should always be accepted.
	ZoneGreen MatchZone = "green"
	// ZoneGray marks an ambiguous match (e.g. a lone low-weight keyword in
	// description or title) subject to GrayZoneAction or RelevanceJudge.
	ZoneGray MatchZone = "gray"
	// ZoneRed marks no match or a rejected match (boilerplate, English pronoun
	// "it", or contradictory seniority for a junior role alert).
	ZoneRed MatchZone = "red"
)

// MatchField identifies where a keyword match was found.
type MatchField string

const (
	// FieldNone means no field produced a match.
	FieldNone MatchField = ""
	// FieldTitle means the keyword itself matched the job title.
	FieldTitle MatchField = "title"
	// FieldTitleAlias means a catalog alias matched the job title, either as
	// a whole phrase or with all alias words present.
	FieldTitleAlias MatchField = "title_alias"
	// FieldDescription means a keyword matched the description.
	FieldDescription MatchField = "description"
)

// MatchResult records why a keyword matched (or did not match) a job so
// delivery logs can trace every publication back to its trigger.
type MatchResult struct {
	// Matched reports whether the keyword matched the job.
	Matched bool
	// Keyword is the configured keyword that matched (empty when nothing matched).
	Keyword string
	// Field is where the match was found.
	Field MatchField
	// Snippet is a short single-line context around the match. Alias-overlap
	// matches show the normalized title; non-matches have an empty snippet.
	Snippet string
	// Zone classifies the match.
	Zone MatchZone
	// Reason is a short human-readable explanation for logs.
	Reason string
}

// snippetMaxRunes bounds the context snippet stored in MatchResult.
const snippetMaxRunes = 120

// snippetAround extracts up to ~snippetMaxRunes runes centered on the match
// span [start, end), collapsing whitespace so the snippet is a single line.
func snippetAround(normalizedText string, start, end int) string {
	half := snippetMaxRunes / 2
	return singleLine(lastRunes(normalizedText[:start], half) +
		normalizedText[start:end] +
		firstRunes(normalizedText[end:], half))
}

// titleSnippet summarizes text that matched without a specific span (alias
// overlap over title words), bounded to the snippet budget.
func titleSnippet(normalizedText string) string {
	return singleLine(firstRunes(normalizedText, snippetMaxRunes))
}

func singleLine(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

// lastRunes returns the trailing up-to-limit runes of value.
func lastRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	count := 0
	for index := len(value); index > 0; {
		_, size := utf8.DecodeLastRuneInString(value[:index])
		count++
		if count > limit {
			return value[index:]
		}
		index -= size
	}
	return value
}

// firstRunes returns the leading up-to-limit runes of value.
func firstRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	count := 0
	for index := 0; index < len(value); {
		_, size := utf8.DecodeRuneInString(value[index:])
		count++
		if count > limit {
			return value[:index]
		}
		index += size
	}
	return value
}

// EvaluateKeyword applies the strict title, alias and three-zone description
// rules using the base Go heuristic rule for keyword.
func (m *Matcher) EvaluateKeyword(j job.Job, keyword string) MatchResult {
	return m.EvaluateKeywordsWithRules(j, []KeywordRule{m.DefaultKeywordRule(keyword)})
}

// EvaluateKeywords derives default Go heuristic rules for keywords and
// evaluates them together with EvaluateKeywordsWithRules so corroboration
// across multiple distinct keywords can promote matches to ZoneGreen.
func (m *Matcher) EvaluateKeywords(j job.Job, keywords []string) MatchResult {
	if len(keywords) == 0 {
		return MatchResult{Zone: ZoneRed, Reason: "no keyword match"}
	}
	rules := make([]KeywordRule, 0, len(keywords))
	for _, keyword := range keywords {
		rules = append(rules, m.DefaultKeywordRule(keyword))
	}
	return m.EvaluateKeywordsWithRules(j, rules)
}

// MatchesKeyword reports whether EvaluateKeyword found a non-red match.
func (m *Matcher) MatchesKeyword(j job.Job, keyword string) bool {
	return m.EvaluateKeyword(j, keyword).Matched
}

// ExpandBlacklistKeywords removes normalized duplicates and optionally adds
// every alias group member that shares a group with a requested keyword.
func (m *Matcher) ExpandBlacklistKeywords(keywords []string, includeAliases bool) ([]string, []string) {
	baseTerms := make([]string, 0, len(keywords))
	seen := make(map[string]struct{}, len(keywords))
	for _, value := range keywords {
		norm := Normalize(value)
		if norm == "" {
			continue
		}
		if _, ok := seen[norm]; ok {
			continue
		}
		seen[norm] = struct{}{}
		baseTerms = append(baseTerms, value)
	}
	if !includeAliases {
		return baseTerms, []string{}
	}

	result := append([]string(nil), baseTerms...)
	aliasesAdded := make([]string, 0)
	for _, value := range baseTerms {
		norm := Normalize(value)
		for _, group := range m.blacklistGroups {
			if !groupContains(group, norm) {
				continue
			}
			for _, candidate := range group {
				if _, ok := seen[candidate]; ok {
					continue
				}
				seen[candidate] = struct{}{}
				result = append(result, candidate)
				aliasesAdded = append(aliasesAdded, candidate)
			}
		}
	}
	return result, aliasesAdded
}

func groupContains(group []string, value string) bool {
	for _, member := range group {
		if member == value {
			return true
		}
	}
	return false
}

// MatchesBlacklistedKeyword returns the first blocked keyword found in the
// job title, or an empty string when none matches.
func (m *Matcher) MatchesBlacklistedKeyword(j job.Job, blacklisted []string) string {
	if len(blacklisted) == 0 || j.Title == "" {
		return ""
	}
	for _, blocked := range blacklisted {
		if strings.TrimSpace(blocked) == "" {
			continue
		}
		for _, variant := range m.KeywordVariants(blocked) {
			if ContainsTerm(j.Title, variant) {
				return blocked
			}
		}
	}
	return ""
}

// MatchesCompanyBlacklist reports whether any blocked company is a substring
// of the job company, ignoring case.
func MatchesCompanyBlacklist(company string, blacklisted []string) bool {
	foldedCompany := strings.ToLower(company)
	for _, blocked := range blacklisted {
		if strings.Contains(foldedCompany, strings.ToLower(blocked)) {
			return true
		}
	}
	return false
}

// MatchesOriginBlacklist reports whether any blocked origin term is a substring
// of the job's upstream origin after folding case, accents and stripping emojis
// or punctuation. Jobs without an origin (direct portals) are never matched.
func MatchesOriginBlacklist(origin string, blacklisted []string) bool {
	if len(blacklisted) == 0 {
		return false
	}
	normalizedOrigin := NormalizeOrigin(origin)
	if normalizedOrigin == "" {
		return false
	}
	for _, blocked := range blacklisted {
		term := NormalizeOrigin(blocked)
		if term == "" {
			continue
		}
		if strings.Contains(normalizedOrigin, term) {
			return true
		}
	}
	return false
}

// NormalizeOrigin folds case and accents, strips emojis and symbols without
// splitting adjacent letters, treats whitespace and punctuation as separators,
// and collapses whitespace for origin blacklist storage and matching.
func NormalizeOrigin(value string) string {
	folded := Normalize(value)
	var builder strings.Builder
	for _, r := range folded {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			builder.WriteRune(r)
		case unicode.IsSpace(r) || unicode.IsPunct(r):
			builder.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(builder.String()), " ")
}
