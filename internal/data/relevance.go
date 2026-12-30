package data

import (
	"encoding/json"
	"fmt"
	"strings"
)

// SeniorityCues holds the title veto terms for senior roles and the profile
// terms that identify junior or entry-level alerts.
type SeniorityCues struct {
	HighSeniorityVetoes []string
	JuniorCues          []string
}

type seniorityCuesPayload struct {
	HighSeniorityVetoes []string `json:"high_seniority_vetoes"`
	JuniorCues          []string `json:"junior_cues"`
}

// RelevanceCues holds generic/polysemic single-word keywords that need context
// and phrases that mark corporate D&I or closing boilerplate sections.
type RelevanceCues struct {
	GenericKeywords []string
	BoilerplateCues []string
}

type relevanceCuesPayload struct {
	GenericKeywords []string `json:"generic_keywords"`
	BoilerplateCues []string `json:"boilerplate_cues"`
}

func parseSeniorityCues(raw []byte) (SeniorityCues, error) {
	var payload seniorityCuesPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return SeniorityCues{}, fmt.Errorf("parse %s: %w", seniorityCuesFile, err)
	}
	vetoes, err := cleanCueList(seniorityCuesFile, "high_seniority_vetoes", payload.HighSeniorityVetoes, true)
	if err != nil {
		return SeniorityCues{}, err
	}
	junior, err := cleanCueList(seniorityCuesFile, "junior_cues", payload.JuniorCues, true)
	if err != nil {
		return SeniorityCues{}, err
	}
	return SeniorityCues{
		HighSeniorityVetoes: vetoes,
		JuniorCues:          junior,
	}, nil
}

func parseRelevanceCues(raw []byte) (RelevanceCues, error) {
	var payload relevanceCuesPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return RelevanceCues{}, fmt.Errorf("parse %s: %w", relevanceCuesFile, err)
	}
	generic, err := cleanCueList(relevanceCuesFile, "generic_keywords", payload.GenericKeywords, false)
	if err != nil {
		return RelevanceCues{}, err
	}
	boilerplate, err := cleanCueList(relevanceCuesFile, "boilerplate_cues", payload.BoilerplateCues, true)
	if err != nil {
		return RelevanceCues{}, err
	}
	return RelevanceCues{
		GenericKeywords: generic,
		BoilerplateCues: boilerplate,
	}, nil
}

func cleanCueList(file, field string, values []string, requireNonEmpty bool) ([]string, error) {
	cleaned := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return nil, fmt.Errorf("%s: empty %s cue", file, field)
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		cleaned = append(cleaned, trimmed)
	}
	if requireNonEmpty && len(cleaned) == 0 {
		return nil, fmt.Errorf("%s: %s list is empty", file, field)
	}
	return cleaned, nil
}
