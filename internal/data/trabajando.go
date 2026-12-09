package data

import (
	"encoding/json"
	"fmt"
	"strings"
)

// TrabajandoCatalog is the Trabajando.com (Chile) region catalog.
type TrabajandoCatalog struct {
	Regions []TrabajandoRegion
}

// TrabajandoRegion is one region id accepted by Trabajando.cl's region filter.
type TrabajandoRegion struct {
	ID      string
	Label   string
	Aliases []string
}

type trabajandoPayload struct {
	Regions []struct {
		ID      string   `json:"id"`
		Label   string   `json:"label"`
		Aliases []string `json:"aliases"`
	} `json:"regions"`
}

func parseTrabajandoCatalog(raw []byte) (TrabajandoCatalog, error) {
	var payload trabajandoPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return TrabajandoCatalog{}, fmt.Errorf("parse %s: %w", trabajandoLocationsFile, err)
	}
	if len(payload.Regions) == 0 {
		return TrabajandoCatalog{}, fmt.Errorf("%s: regions list is empty", trabajandoLocationsFile)
	}

	catalog := TrabajandoCatalog{
		Regions: make([]TrabajandoRegion, 0, len(payload.Regions)),
	}
	seenIDs := make(map[string]struct{}, len(payload.Regions))
	for _, item := range payload.Regions {
		id := strings.TrimSpace(item.ID)
		label := strings.TrimSpace(item.Label)
		if id == "" {
			return TrabajandoCatalog{}, fmt.Errorf(
				"%s: invalid region id: %q", trabajandoLocationsFile, id,
			)
		}
		if _, exists := seenIDs[id]; exists {
			return TrabajandoCatalog{}, fmt.Errorf(
				"%s: duplicate region id: %q", trabajandoLocationsFile, id,
			)
		}
		if label == "" {
			return TrabajandoCatalog{}, fmt.Errorf(
				"%s: empty label for region id %q", trabajandoLocationsFile, id,
			)
		}
		seenIDs[id] = struct{}{}
		catalog.Regions = append(catalog.Regions, TrabajandoRegion{
			ID:      id,
			Label:   label,
			Aliases: nonEmpty(item.Aliases),
		})
	}
	return catalog, nil
}
