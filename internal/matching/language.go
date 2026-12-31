package matching

import (
	"strings"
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

var languageMap = map[string]lingua.Language{
	"spanish":    lingua.Spanish,
	"english":    lingua.English,
	"portuguese": lingua.Portuguese,
	"french":     lingua.French,
	"german":     lingua.German,
}

// languageCodes maps detector languages back to their configuration codes
// for observability logs.
var languageCodes = func() map[lingua.Language]string {
	codes := make(map[lingua.Language]string, len(languageMap))
	for code, language := range languageMap {
		codes[language] = code
	}
	return codes
}()

var defaultDetector = lingua.NewLanguageDetectorBuilder().
	FromLanguages(
		lingua.Spanish,
		lingua.English,
		lingua.Portuguese,
		lingua.French,
		lingua.German,
	).
	Build()

type languageFilter struct {
	detector Detector
}

func newLanguageFilter(detector Detector) *languageFilter {
	if detector == nil {
		detector = defaultDetector
	}
	return &languageFilter{detector: detector}
}

// LanguageOutcome describes the result of the language filter for a job.
type LanguageOutcome struct {
	// Matched reports whether the job passes the configured language filter.
	Matched bool
	// Detected is the language code (e.g. "spanish") that allowed the job.
	// It is empty when the job passes because no fragment could be detected.
	Detected string
}

// MatchesLanguage applies the title-first, fragment-second language rules.
func (m *Matcher) MatchesLanguage(j job.Job, languages []string) bool {
	return m.language.Matches(j, languages)
}

// EvaluateLanguage applies the same rules as MatchesLanguage and reports the
// detected language that allowed the job, for delivery observability.
func (m *Matcher) EvaluateLanguage(j job.Job, languages []string) LanguageOutcome {
	return m.language.outcome(j, languages)
}

func (f *languageFilter) Matches(j job.Job, languages []string) bool {
	return f.outcome(j, languages).Matched
}

func (f *languageFilter) outcome(j job.Job, languages []string) LanguageOutcome {
	if len(languages) == 0 {
		return LanguageOutcome{Matched: true}
	}
	allowed := make(map[lingua.Language]struct{}, len(languages))
	for _, language := range languages {
		if detected, ok := languageMap[language]; ok {
			allowed[detected] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return LanguageOutcome{Matched: true}
	}

	title := strings.TrimSpace(j.Title)
	if utf8.RuneCountInString(title) >= 20 {
		if detected, ok := f.detector.DetectLanguageOf(title); ok {
			if _, ok := allowed[detected]; ok {
				return LanguageOutcome{Matched: true, Detected: languageCodes[detected]}
			}
		}
	}

	detectedFragments := 0
	for _, fragment := range splitFragments(j.Description) {
		clean := strings.Join(strings.Fields(fragment), " ")
		if utf8.RuneCountInString(clean) < 30 {
			continue
		}
		detected, ok := f.detector.DetectLanguageOf(clean)
		if !ok {
			continue
		}
		detectedFragments++
		if _, ok := allowed[detected]; ok {
			return LanguageOutcome{Matched: true, Detected: languageCodes[detected]}
		}
	}
	return LanguageOutcome{Matched: detectedFragments == 0}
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
