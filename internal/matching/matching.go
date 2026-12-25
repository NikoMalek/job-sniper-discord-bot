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

// Matcher holds the embedded catalog data needed by keyword and blacklist
// matching. Its maps are read-only after construction and safe to share.
type Matcher struct {
	keywordAliases  map[string][]string
	blacklistGroups [][]string
	negation        *negationFilter
	language        *languageFilter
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
	return matcher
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
		if !hasWordBefore(normalizedText, start) && !hasWordAfter(normalizedText, end) &&
			!isBlockedSeniorMatch(normalizedText, normalizedTerm, start) &&
			!filter.negates(normalizedText, start) {
			return start, end, true
		}
		offset = start + 1
	}
	return 0, 0, false
}

func isBlockedSeniorMatch(normalizedText, normalizedTerm string, start int) bool {
	if normalizedTerm != "senior" {
		return false
	}
	prefix := normalizedText[:start]
	prefix = strings.TrimRight(prefix, "- ")
	return strings.HasSuffix(prefix, "semi")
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

// MatchZone classifies how a keyword match relates to the configured
// keywords. For now only accepted matches report green and rejected ones
// report red; the real gray/red rules arrive in a later step.
type MatchZone string

const (
	// ZoneGreen marks a match that is currently accepted.
	ZoneGreen MatchZone = "green"
	// ZoneGray is reserved for ambiguous matches (implemented in a later step).
	ZoneGray MatchZone = "gray"
	// ZoneRed marks no match or a rejected one.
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
	// a whole term or through the historical partial-overlap rule.
	FieldTitleAlias MatchField = "title_alias"
	// FieldDescription means a single-word keyword matched the description.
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

// EvaluateKeyword applies the title, overlap and description keyword rules
// and reports which keyword, field and snippet produced the outcome. The
// Matched result is identical to the historical MatchesKeyword behavior;
// zone classification is provisional until the three-zone rules land.
func (m *Matcher) EvaluateKeyword(j job.Job, keyword string) MatchResult {
	variants := m.KeywordVariants(keyword)
	if len(variants) == 0 {
		return MatchResult{Zone: ZoneRed, Reason: "empty keyword"}
	}
	normalizedTitle := Normalize(j.Title)

	for index, variant := range variants {
		if start, end, found := findNormalizedTerm(normalizedTitle, variant); found {
			field, reason := FieldTitle, "keyword found in title"
			if index > 0 {
				field, reason = FieldTitleAlias, "alias found in title"
			}
			return MatchResult{
				Matched: true,
				Keyword: keyword,
				Field:   field,
				Snippet: snippetAround(normalizedTitle, start, end),
				Zone:    ZoneGreen,
				Reason:  reason,
			}
		}
	}

	normalizedDescription := ""
	descriptionReady := false
	titleWords := make(map[string]struct{})
	for _, word := range strings.Fields(normalizedTitle) {
		titleWords[word] = struct{}{}
	}
	for index, variant := range variants {
		words := strings.Fields(variant)
		if len(words) > 1 {
			// Alias variants retain the historical partial-overlap rule so an
			// English title still matches a Spanish keyword ("software engineer"
			// for "ingeniero de software"). The requested phrase itself must
			// appear as a whole, with no partial matches.
			if index == 0 {
				continue
			}
			overlap := 0
			for _, word := range words {
				if _, ok := titleWords[word]; ok {
					overlap++
				}
			}
			if float64(overlap)/float64(len(words)) >= 0.5 {
				return MatchResult{
					Matched: true,
					Keyword: keyword,
					Field:   FieldTitleAlias,
					Snippet: titleSnippet(normalizedTitle),
					Zone:    ZoneGreen,
					Reason:  "alias overlaps title words",
				}
			}
			continue
		}
		if !descriptionReady {
			normalizedDescription = Normalize(truncateMatchRunes(j.Description, maxMatchDescriptionRunes))
			descriptionReady = true
		}
		if start, end, found := findPositiveNormalizedTerm(
			normalizedDescription, variant, m.negation,
		); found {
			return MatchResult{
				Matched: true,
				Keyword: keyword,
				Field:   FieldDescription,
				Snippet: snippetAround(normalizedDescription, start, end),
				Zone:    ZoneGreen,
				Reason:  "keyword found in description",
			}
		}
	}
	return MatchResult{Zone: ZoneRed, Reason: "no keyword match"}
}

// EvaluateKeywords evaluates each keyword against the job in order and
// returns the first match. When nothing matches it returns a non-matched
// result with ZoneRed.
func (m *Matcher) EvaluateKeywords(j job.Job, keywords []string) MatchResult {
	for _, keyword := range keywords {
		if result := m.EvaluateKeyword(j, keyword); result.Matched {
			return result
		}
	}
	return MatchResult{Zone: ZoneRed, Reason: "no keyword match"}
}

// MatchesKeyword applies the title, overlap and description keyword rules.
// It delegates to EvaluateKeyword and keeps the historical accept/reject
// behavior for existing callers.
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
