package data

import (
	"encoding/json"
	"fmt"
	"strings"
)

// LaborumCatalog is the Laborum.cl (Chile) region catalog.
type LaborumCatalog struct {
	Regions []LaborumRegion
}

// LaborumRegion is one semantic provincia slug accepted by Laborum's searchV2 filter.
type LaborumRegion struct {
	Slug    string
	Label   string
	Aliases []string
}

type laborumPayload struct {
	Regions []struct {
		Slug    string   `json:"slug"`
		Label   string   `json:"label"`
		Aliases []string `json:"aliases"`
	} `json:"regions"`
}

func parseLaborumCatalog(raw []byte) (LaborumCatalog, error) {
	var payload laborumPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return LaborumCatalog{}, fmt.Errorf("parse %s: %w", laborumLocationsFile, err)
	}
	if len(payload.Regions) == 0 {
		return LaborumCatalog{}, fmt.Errorf("%s: regions list is empty", laborumLocationsFile)
	}

	catalog := LaborumCatalog{
		Regions: make([]LaborumRegion, 0, len(payload.Regions)),
	}
	seenSlugs := make(map[string]struct{}, len(payload.Regions))
	for _, item := range payload.Regions {
		slug := strings.TrimSpace(item.Slug)
		label := strings.TrimSpace(item.Label)
		if slug == "" {
			return LaborumCatalog{}, fmt.Errorf(
				"%s: invalid region slug: %q", laborumLocationsFile, slug,
			)
		}
		slugKey := strings.ToLower(slug)
		if _, exists := seenSlugs[slugKey]; exists {
			return LaborumCatalog{}, fmt.Errorf(
				"%s: duplicate region slug: %q", laborumLocationsFile, slug,
			)
		}
		if label == "" {
			return LaborumCatalog{}, fmt.Errorf(
				"%s: empty label for region slug %q", laborumLocationsFile, slug,
			)
		}
		seenSlugs[slugKey] = struct{}{}
		catalog.Regions = append(catalog.Regions, LaborumRegion{
			Slug:    slug,
			Label:   label,
			Aliases: nonEmpty(item.Aliases),
		})
	}
	return catalog, nil
}
