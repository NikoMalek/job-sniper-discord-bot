package data

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/languages"
)

// NegationCues holds the phrases that mark a keyword match as negated, the
// single-word negators allowed next to a keyword, and the markers that restore
// a positive match after a negation.
type NegationCues struct {
	Negations []string
	Direct    []string
	Resets    []string
}

type negationCueGroup struct {
	Negations []string `json:"negations"`
	Direct    []string `json:"direct"`
	Resets    []string `json:"resets"`
}

func parseNegationCues(raw []byte) (map[string]NegationCues, error) {
	var payload map[string]negationCueGroup
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("parse %s: %w", negationCuesFile, err)
	}
	if len(payload) == 0 {
		return nil, fmt.Errorf("%s: no languages", negationCuesFile)
	}

	cues := make(map[string]NegationCues, len(payload))
	unsupported := make([]string, 0)
	duplicates := make([]string, 0)
	for language, group := range payload {
		canonical := languages.NormalizeLanguage(language)
		if !languages.IsSupported(canonical) {
			unsupported = append(unsupported, language)
			continue
		}
		if _, ok := cues[canonical]; ok {
			duplicates = append(duplicates, language)
			continue
		}
		cleaned, err := cleanNegationCueGroup(canonical, group)
		if err != nil {
			return nil, err
		}
		cues[canonical] = cleaned
	}
	if len(unsupported) > 0 {
		sort.Strings(unsupported)
		return nil, fmt.Errorf("%s: unsupported languages: %s", negationCuesFile, strings.Join(unsupported, ", "))
	}
	if len(duplicates) > 0 {
		sort.Strings(duplicates)
		return nil, fmt.Errorf("%s: duplicate languages: %s", negationCuesFile, strings.Join(duplicates, ", "))
	}
	return cues, nil
}

func cleanNegationCueGroup(language string, group negationCueGroup) (NegationCues, error) {
	negations, err := cleanNegationCueList(language, "negations", group.Negations)
	if err != nil {
		return NegationCues{}, err
	}
	direct, err := cleanNegationCueList(language, "direct", group.Direct)
	if err != nil {
		return NegationCues{}, err
	}
	resets, err := cleanNegationCueList(language, "resets", group.Resets)
	if err != nil {
		return NegationCues{}, err
	}
	return NegationCues{Negations: negations, Direct: direct, Resets: resets}, nil
}

func cleanNegationCueList(language, field string, values []string) ([]string, error) {
	cleaned := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return nil, fmt.Errorf("%s: empty %s cue in %s", negationCuesFile, field, language)
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		cleaned = append(cleaned, trimmed)
	}
	return cleaned, nil
}
