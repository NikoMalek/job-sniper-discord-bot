package matching

import (
	"sort"
	"strings"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/data"
)

const (
	// A phrase negation can govern up to this many words before the keyword.
	negationMaxGap = 6
	// A single-word negator must be immediately next to the keyword.
	directNegationGap = 1
	// negationMaxLookbackBytes bounds backward sentence scanning per occurrence
	// so long texts without punctuation stay O(1) per match.
	negationMaxLookbackBytes = 1024
)

// negationFilter discards keyword occurrences whose closest governing cue is
// negative. Cues are merged from every configured language so the rule also
// works when a job mixes languages.
type negationFilter struct {
	phrases []string
	direct  []string
	resets  []string
}

type cueMatch struct {
	start int
	end   int
}

func newNegationFilter(cues map[string]data.NegationCues) *negationFilter {
	filter := &negationFilter{}
	phrases := make(map[string]struct{})
	direct := make(map[string]struct{})
	resets := make(map[string]struct{})
	for _, group := range cues {
		appendNormalizedCues(phrases, group.Negations)
		appendNormalizedCues(direct, group.Direct)
		appendNormalizedCues(resets, group.Resets)
	}
	filter.phrases = sortedCues(phrases)
	filter.direct = sortedCues(direct)
	filter.resets = sortedCues(resets)
	return filter
}

func appendNormalizedCues(target map[string]struct{}, values []string) {
	for _, value := range values {
		normalized := Normalize(value)
		if normalized != "" {
			target[normalized] = struct{}{}
		}
	}
}

func sortedCues(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

// negates reports whether a negating cue, rather than a later reset marker,
// governs the keyword occurrence that starts at termStart.
func (f *negationFilter) negates(normalizedText string, termStart int) bool {
	return f.negatesIgnoring(normalizedText, termStart, nil)
}

// negatesIgnoring behaves like negates while skipping cues listed in ignored
// (used so phrases like "sin experiencia" affirm rather than negate junior cues).
func (f *negationFilter) negatesIgnoring(
	normalizedText string, termStart int, ignored map[string]struct{},
) bool {
	if f == nil || len(f.phrases)+len(f.direct)+len(f.resets) == 0 {
		return false
	}
	prefix := sentencePrefix(normalizedText, termStart)

	candidate, hasCandidate, direct := f.lastNegation(prefix, ignored)
	if !hasCandidate {
		return false
	}
	if reset, ok := lastCue(prefix, f.resets, nil); ok && reset.end > candidate.end {
		return false
	}

	limit := negationMaxGap
	if direct {
		limit = directNegationGap
	}
	// candidate.end is relative to prefix, not to normalizedText.
	return len(strings.Fields(prefix[candidate.end:])) <= limit
}

func (f *negationFilter) lastNegation(
	prefix string, ignored map[string]struct{},
) (cueMatch, bool, bool) {
	phrase, hasPhrase := lastCue(prefix, f.phrases, ignored)
	word, hasWord := lastCue(prefix, f.direct, ignored)
	switch {
	case hasPhrase && hasWord && word.end > phrase.end:
		return word, true, true
	case hasPhrase:
		return phrase, true, false
	case hasWord:
		return word, true, true
	default:
		return cueMatch{}, false, false
	}
}

func lastCue(text string, cues []string, ignored map[string]struct{}) (cueMatch, bool) {
	var best cueMatch
	found := false
	for _, cue := range cues {
		if _, skip := ignored[cue]; skip {
			continue
		}
		for offset := 0; offset <= len(text)-len(cue); {
			index := strings.Index(text[offset:], cue)
			if index < 0 {
				break
			}
			start := offset + index
			end := start + len(cue)
			if !hasWordBefore(text, start) && !hasWordAfter(text, end) &&
				!startsIgnoredCue(text, start, ignored) {
				if !found || end > best.end {
					best = cueMatch{start: start, end: end}
					found = true
				}
			}
			offset = start + 1
		}
	}
	return best, found
}

// startsIgnoredCue prevents a single-word direct cue such as "no" from firing
// when it actually begins an ignored phrase such as "no experience".
func startsIgnoredCue(text string, start int, ignored map[string]struct{}) bool {
	if len(ignored) == 0 {
		return false
	}
	for phrase := range ignored {
		if !strings.HasPrefix(text[start:], phrase) {
			continue
		}
		end := start + len(phrase)
		if !hasWordAfter(text, end) {
			return true
		}
	}
	return false
}

func sentencePrefix(normalizedText string, termStart int) string {
	lowerBound := 0
	if termStart > negationMaxLookbackBytes {
		lowerBound = termStart - negationMaxLookbackBytes
	}
	for index := termStart - 1; index >= lowerBound; index-- {
		switch normalizedText[index] {
		case '.', '!', '?', ';':
			return normalizedText[index+1 : termStart]
		}
	}
	start := lowerBound
	if start > 0 {
		// Advance to the next whitespace boundary so we never split a UTF-8 rune or cue word.
		for start < termStart && normalizedText[start] != ' ' {
			start++
		}
		for start < termStart && normalizedText[start] == ' ' {
			start++
		}
	}
	return normalizedText[start:termStart]
}
