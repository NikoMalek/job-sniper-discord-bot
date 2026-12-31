package data

import (
	"encoding/json"
	"fmt"
	"strings"
)

// KeywordPolicies holds editable per-policy keyword lists that drive the
// Go heuristic policy assignment before any LLM profile is available.
type KeywordPolicies struct {
	TitleOnly       []string
	ContextRequired []string
	Normal          []string
}

type keywordPoliciesPayload struct {
	TitleOnly       []string `json:"title_only_terms"`
	ContextRequired []string `json:"context_required_terms"`
	Normal          []string `json:"normal_terms"`
}

func parseKeywordPolicies(raw []byte) (KeywordPolicies, error) {
	var payload keywordPoliciesPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return KeywordPolicies{}, fmt.Errorf("parse %s: %w", keywordPoliciesFile, err)
	}
	titleOnly, err := cleanCueList(keywordPoliciesFile, "title_only_terms", payload.TitleOnly, false)
	if err != nil {
		return KeywordPolicies{}, err
	}
	contextRequired, err := cleanCueList(keywordPoliciesFile, "context_required_terms", payload.ContextRequired, false)
	if err != nil {
		return KeywordPolicies{}, err
	}
	normal, err := cleanCueList(keywordPoliciesFile, "normal_terms", payload.Normal, false)
	if err != nil {
		return KeywordPolicies{}, err
	}
	return KeywordPolicies{
		TitleOnly:       titleOnly,
		ContextRequired: contextRequired,
		Normal:          normal,
	}, nil
}

// toSets converts the slices into lookup maps for fast membership tests.
func (k KeywordPolicies) toSets() (titleOnly, contextRequired, normal map[string]struct{}) {
	titleOnly = make(map[string]struct{}, len(k.TitleOnly))
	for _, v := range k.TitleOnly {
		titleOnly[strings.ToLower(v)] = struct{}{}
	}
	contextRequired = make(map[string]struct{}, len(k.ContextRequired))
	for _, v := range k.ContextRequired {
		contextRequired[strings.ToLower(v)] = struct{}{}
	}
	normal = make(map[string]struct{}, len(k.Normal))
	for _, v := range k.Normal {
		normal[strings.ToLower(v)] = struct{}{}
	}
	return titleOnly, contextRequired, normal
}

// PolicySets returns the keyword policies as lookup maps, ready to be passed
// to the keyword profiler heuristic.
func (k KeywordPolicies) PolicySets() (titleOnly, contextRequired, normal map[string]struct{}) {
	return k.toSets()
}
