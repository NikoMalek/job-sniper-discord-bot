package data

import (
	"encoding/json"
	"fmt"
	"strings"
)

// EmpleosPublicosCatalog is the Empleos Públicos (Chile) region catalog.
type EmpleosPublicosCatalog struct {
	Regions []EmpleosPublicosRegion
}

// EmpleosPublicosRegion is one exact region query value accepted by apiConvocatorias.ashx.
type EmpleosPublicosRegion struct {
	Value   string
	Label   string
	Aliases []string
}

type empleosPublicosPayload struct {
	Regions []struct {
		Value   string   `json:"value"`
		Label   string   `json:"label"`
		Aliases []string `json:"aliases"`
	} `json:"regions"`
}

func parseEmpleosPublicosCatalog(raw []byte) (EmpleosPublicosCatalog, error) {
	var payload empleosPublicosPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return EmpleosPublicosCatalog{}, fmt.Errorf("parse %s: %w", empleosPublicosLocationsFile, err)
	}
	if len(payload.Regions) == 0 {
		return EmpleosPublicosCatalog{}, fmt.Errorf("%s: regions list is empty", empleosPublicosLocationsFile)
	}

	catalog := EmpleosPublicosCatalog{
		Regions: make([]EmpleosPublicosRegion, 0, len(payload.Regions)),
	}
	seenValues := make(map[string]struct{}, len(payload.Regions))
	for _, item := range payload.Regions {
		value := strings.TrimSpace(item.Value)
		label := strings.TrimSpace(item.Label)
		if value == "" {
			return EmpleosPublicosCatalog{}, fmt.Errorf(
				"%s: invalid region value: %q", empleosPublicosLocationsFile, value,
			)
		}
		valueKey := strings.ToLower(value)
		if _, exists := seenValues[valueKey]; exists {
			return EmpleosPublicosCatalog{}, fmt.Errorf(
				"%s: duplicate region value: %q", empleosPublicosLocationsFile, value,
			)
		}
		if label == "" {
			return EmpleosPublicosCatalog{}, fmt.Errorf(
				"%s: empty label for region value %q", empleosPublicosLocationsFile, value,
			)
		}
		seenValues[valueKey] = struct{}{}
		catalog.Regions = append(catalog.Regions, EmpleosPublicosRegion{
			Value:   value,
			Label:   label,
			Aliases: nonEmpty(item.Aliases),
		})
	}
	return catalog, nil
}
