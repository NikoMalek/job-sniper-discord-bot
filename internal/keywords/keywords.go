// Package keywords implements the user CV keyword filter (Parte 4): pure
// matching logic between the keywords extracted from a CV and job offers.
// It performs no I/O and no AI calls; the offer text is tokenized once per
// offer and reused for every CV.
package keywords

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
)

// Keywords holds the keyword sets extracted from one CV. The JSON tags match
// the format stored in user_cv.keywords_json by the CV service (Parte 3).
type Keywords struct {
	KeywordsRol    []string `json:"keywords_rol"`
	KeywordsSkills []string `json:"keywords_skills"`
}

// ParseKeywords decodes the stored keywords JSON. Empty input (the column
// default) yields zero keywords and no error; malformed JSON is an error.
func ParseKeywords(raw string) (Keywords, error) {
	var parsed Keywords
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return parsed, nil
	}
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return Keywords{}, fmt.Errorf("keywords: decode cv keywords: %w", err)
	}
	return parsed, nil
}

// minSkillHits is the number of skill keywords required in title+description
// for the (b) pass rule.
const minSkillHits = 2

// Result is the outcome of matching one offer against a set of CVs.
type Result struct {
	// Pass reports whether the offer satisfies the pass rule of at least one
	// CV: (a) a role keyword appears in the title, or (b) at least two skill
	// keywords appear in title+description.
	Pass bool
	// Hits counts the distinct keywords that matched (best result across the
	// CVs), used to prioritize offers when a daily cap applies.
	Hits int
}

// compiledCV holds the normalized token sequences of one CV's keywords.
type compiledCV struct {
	rol    [][]string
	skills [][]string
}

// Matcher evaluates offers against a set of CVs. Build it once per guild
// flush and reuse it for every job of the cycle; it is read-only afterwards.
type Matcher struct {
	cvs []compiledCV
}

// NewMatcher compiles the keywords of every CV, skipping CVs without any
// usable keyword.
func NewMatcher(list []Keywords) *Matcher {
	matcher := &Matcher{}
	for _, entry := range list {
		compiled := compile(entry)
		if len(compiled.rol) == 0 && len(compiled.skills) == 0 {
			continue
		}
		matcher.cvs = append(matcher.cvs, compiled)
	}
	return matcher
}

// Empty reports whether the matcher holds no usable CV.
func (m *Matcher) Empty() bool {
	return m == nil || len(m.cvs) == 0
}

// Match applies the pass rule to one offer. The title and description are
// tokenized once and the tokens are reused for every CV.
func (m *Matcher) Match(title, description string) Result {
	if m.Empty() {
		return Result{}
	}
	titleTokens := tokenize(title)
	bodyTokens := make([]string, 0, len(titleTokens)+64)
	bodyTokens = append(bodyTokens, titleTokens...)
	bodyTokens = append(bodyTokens, tokenize(description)...)

	result := Result{}
	for _, cv := range m.cvs {
		hits := 0
		roleMatched := false
		for _, phrase := range cv.rol {
			if containsSequence(titleTokens, phrase) {
				hits++
				roleMatched = true
			}
		}
		skillHits := 0
		for _, phrase := range cv.skills {
			if containsSequence(bodyTokens, phrase) {
				hits++
				skillHits++
			}
		}
		if roleMatched || skillHits >= minSkillHits {
			result.Pass = true
		}
		if hits > result.Hits {
			result.Hits = hits
		}
	}
	return result
}

func compile(entry Keywords) compiledCV {
	return compiledCV{
		rol:    compilePhrases(entry.KeywordsRol),
		skills: compilePhrases(entry.KeywordsSkills),
	}
}

func compilePhrases(values []string) [][]string {
	phrases := make([][]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		tokens := tokenize(value)
		if len(tokens) == 0 {
			continue
		}
		key := strings.Join(tokens, " ")
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		phrases = append(phrases, tokens)
	}
	return phrases
}

// tokenize normalizes the text (lowercase, accents removed, whitespace
// collapsed) and splits it into word tokens: maximal runs of letters, digits
// and underscores, the same word boundaries used by the server filter.
func tokenize(text string) []string {
	normalized := matching.Normalize(text)
	tokens := make([]string, 0, 16)
	var current strings.Builder
	for _, r := range normalized {
		if isWordRune(r) {
			current.WriteRune(r)
			continue
		}
		if current.Len() > 0 {
			tokens = append(tokens, current.String())
			current.Reset()
		}
	}
	if current.Len() > 0 {
		tokens = append(tokens, current.String())
	}
	return tokens
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// containsSequence reports whether phrase occurs in tokens as a contiguous
// run of whole words, tolerating simple plurals. Substring hits inside larger
// words never match ("qa" does not appear in "equal"-like words).
func containsSequence(tokens, phrase []string) bool {
	if len(phrase) == 0 || len(phrase) > len(tokens) {
		return false
	}
	for start := 0; start+len(phrase) <= len(tokens); start++ {
		if matchRun(tokens[start:], phrase) {
			return true
		}
	}
	return false
}

func matchRun(tokens, phrase []string) bool {
	for index, want := range phrase {
		if !tokenEqual(tokens[index], want) {
			return false
		}
	}
	return true
}

// tokenEqual compares two normalized tokens, accepting a simple plural
// difference: one side may carry a trailing "s" the other lacks.
func tokenEqual(a, b string) bool {
	if a == b {
		return true
	}
	trimmedA := strings.TrimSuffix(a, "s")
	trimmedB := strings.TrimSuffix(b, "s")
	return len(trimmedA) >= 2 && trimmedA == trimmedB
}
