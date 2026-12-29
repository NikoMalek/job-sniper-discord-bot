package matching

import (
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/pemistahl/lingua-go"
)

// Detector is the part of lingua-go used by the language filter. Tests can
// replace it; production uses a detector built once from the five languages.
type Detector interface {
	DetectLanguageOf(text string) (lingua.Language, bool)
}

// lockedDetector serializes calls to lingua-go's shared detector because
// shopspring/decimal v1.3.1 (used internally by lingua-go for long texts)
// mutates a package-level factorials slice without synchronization.
type lockedDetector struct {
	mu       sync.Mutex
	detector lingua.LanguageDetector
}

func (d *lockedDetector) DetectLanguageOf(text string) (lingua.Language, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.detector.DetectLanguageOf(text)
}

var languageMap = map[string]lingua.Language{
	"spanish":    lingua.Spanish,
	"english":    lingua.English,
	"portuguese": lingua.Portuguese,
	"french":     lingua.French,
	"german":     lingua.German,
}

const (
	minLanguageTitleRunes          = 20
	maxLanguageTitleRunes          = 500
	minLanguageFragmentRunes       = 30
	minLanguageRelativeDistance    = 0.25
	minAllowedDescriptionCharShare = 0.35
	maxLanguageDescriptionRunes    = 10000
)

var defaultDetector Detector = &lockedDetector{
	detector: lingua.NewLanguageDetectorBuilder().
		FromLanguages(
			lingua.Spanish,
			lingua.English,
			lingua.Portuguese,
			lingua.French,
			lingua.German,
		).
		WithMinimumRelativeDistance(minLanguageRelativeDistance).
		Build(),
}

type languageFilter struct {
	detector Detector
}

func newLanguageFilter(detector Detector) *languageFilter {
	if detector == nil {
		detector = defaultDetector
	}
	return &languageFilter{detector: detector}
}

// MatchesLanguage evaluates whether the job matches at least one allowed
// language, preferring the description over the title so noisy or English tech
// titles do not override the actual posting language.
func (m *Matcher) MatchesLanguage(j job.Job, languages []string) bool {
	return m.language.Matches(j, languages)
}

func (f *languageFilter) Matches(j job.Job, languages []string) bool {
	if len(languages) == 0 {
		return true
	}
	allowed := make(map[lingua.Language]struct{}, len(languages))
	for _, language := range languages {
		if detected, ok := languageMap[language]; ok {
			allowed[detected] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return true
	}

	description := truncateMatchRunes(j.Description, maxLanguageDescriptionRunes)
	allowedRunes := 0
	detectedRunes := 0
	lastEvaluated := ""
	var shortFragments []string
	for _, fragment := range splitFragments(description) {
		clean := collapseSpaces(fragment)
		length := utf8.RuneCountInString(clean)
		if length < minLanguageFragmentRunes {
			if clean != "" {
				shortFragments = append(shortFragments, clean)
			}
			continue
		}
		lastEvaluated = clean
		detected, ok := f.detector.DetectLanguageOf(clean)
		if !ok {
			continue
		}
		detectedRunes += length
		if _, ok := allowed[detected]; ok {
			allowedRunes += length
		}
	}
	if len(shortFragments) > 0 {
		combinedShort := strings.Join(shortFragments, " ")
		if length := utf8.RuneCountInString(combinedShort); length >= minLanguageFragmentRunes {
			lastEvaluated = combinedShort
			if detected, ok := f.detector.DetectLanguageOf(combinedShort); ok {
				detectedRunes += length
				if _, ok := allowed[detected]; ok {
					allowedRunes += length
				}
			}
		}
	}
	if detectedRunes > 0 {
		return float64(allowedRunes)/float64(detectedRunes) >= minAllowedDescriptionCharShare
	}

	// When individual fragments were too short or ambiguous on their own,
	// classify the collapsed description as a whole unless that exact text was
	// already evaluated as a single fragment above.
	collapsed := collapseSpaces(description)
	if collapsed != lastEvaluated && utf8.RuneCountInString(collapsed) >= minLanguageFragmentRunes {
		if detected, ok := f.detector.DetectLanguageOf(collapsed); ok {
			_, isAllowed := allowed[detected]
			return isAllowed
		}
	}

	title := collapseSpaces(truncateMatchRunes(j.Title, maxLanguageTitleRunes))
	if utf8.RuneCountInString(title) >= minLanguageTitleRunes {
		if detected, ok := f.detector.DetectLanguageOf(title); ok {
			_, isAllowed := allowed[detected]
			return isAllowed
		}
	}
	return true
}

func collapseSpaces(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func isSentencePunctuation(r rune) bool {
	return r == '.' || r == '!' || r == '?'
}

// splitFragments mirrors re.split(r"(?<=[.!?])\s+|\n{1,}", text) without
// lookbehind support. Whitespace after sentence punctuation is consumed;
// otherwise newline runs are consumed.
func splitFragments(text string) []string {
	fragments := make([]string, 0)
	start := 0
	for index := 0; index < len(text); {
		r, size := utf8.DecodeRuneInString(text[index:])
		if !unicode.IsSpace(r) {
			index += size
			continue
		}

		end := index
		firstNewline := -1
		for end < len(text) {
			next, nextSize := utf8.DecodeRuneInString(text[end:])
			if !unicode.IsSpace(next) {
				break
			}
			if next == '\n' && firstNewline < 0 {
				firstNewline = end
			}
			end += nextSize
		}

		previous, _ := utf8.DecodeLastRuneInString(text[:index])
		switch {
		case isSentencePunctuation(previous):
			fragments = append(fragments, text[start:index])
			start = end
		case firstNewline >= 0:
			fragments = append(fragments, text[start:firstNewline])
			start = firstNewline
			for start < end {
				next, nextSize := utf8.DecodeRuneInString(text[start:])
				if next != '\n' {
					break
				}
				start += nextSize
			}
		}
		index = end
	}
	return append(fragments, text[start:])
}
