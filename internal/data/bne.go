package data

import (
	"encoding/json"
	"fmt"
	"strings"
)

// BNECatalog is the BNE (Bolsa Nacional de Empleo, Chile) region catalog.
type BNECatalog struct {
	Regions []BNERegion
}

// BNERegion is one region id accepted by BNE's idsRegion filter.
type BNERegion struct {
	ID      int
	Label   string
	Aliases []string
}

type bnePayload struct {
	Regions []struct {
		ID      int      `json:"id"`
		Label   string   `json:"label"`
		Aliases []string `json:"aliases"`
	} `json:"regions"`
}

func parseBNECatalog(raw []byte) (BNECatalog, error) {
	var payload bnePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return BNECatalog{}, fmt.Errorf("parse %s: %w", bneLocationsFile, err)
	}
	if len(payload.Regions) == 0 {
		return BNECatalog{}, fmt.Errorf("%s: regions list is empty", bneLocationsFile)
	}

	catalog := BNECatalog{
		Regions: make([]BNERegion, 0, len(payload.Regions)),
	}
	seenIDs := make(map[int]struct{}, len(payload.Regions))
	for _, item := range payload.Regions {
		label := strings.TrimSpace(item.Label)
		if item.ID <= 0 {
			return BNECatalog{}, fmt.Errorf(
				"%s: invalid region id: %d", bneLocationsFile, item.ID,
			)
		}
		if _, exists := seenIDs[item.ID]; exists {
			return BNECatalog{}, fmt.Errorf(
				"%s: duplicate region id: %d", bneLocationsFile, item.ID,
			)
		}
		if label == "" {
			return BNECatalog{}, fmt.Errorf(
				"%s: empty label for region id %d", bneLocationsFile, item.ID,
			)
		}
		seenIDs[item.ID] = struct{}{}
		catalog.Regions = append(catalog.Regions, BNERegion{
			ID:      item.ID,
			Label:   label,
			Aliases: nonEmpty(item.Aliases),
		})
	}
	return catalog, nil
}
