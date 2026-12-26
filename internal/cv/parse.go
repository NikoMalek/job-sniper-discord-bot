// Package cv parseo estricto del perfil de CV devuelto por la IA (Anexo B.1).
package cv

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// CVProfile es el perfil compacto extraído del CV por la IA (Anexo B.1).
type CVProfile struct {
	Rol         string   `json:"rol"`
	Nivel       string   `json:"nivel"`
	ExpAnios    int      `json:"exp_anios"`
	Skills      []string `json:"skills"`
	Idiomas     []string `json:"idiomas"`
	Ubicacion   string   `json:"ubicacion"`
	Modalidad   string   `json:"modalidad"`
	Busca       string   `json:"busca"`
	KeywordsRol []string `json:"keywords_rol"`
	KeySkills   []string `json:"keywords_skills"`
}

var (
	// ErrCVParseJSON se devuelve cuando la respuesta de la IA no es un JSON
	// objeto válido o está vacía.
	ErrCVParseJSON = errors.New("cv: la respuesta de la IA no es un JSON válido")
	// ErrCVMissingField se devuelve cuando falta una clave esperada.
	ErrCVMissingField = errors.New("cv: la respuesta de la IA falta campos requeridos")
	// ErrCVTooFewSkills se devuelve cuando el perfil tiene menos de 3 skills.
	ErrCVTooFewSkills = errors.New("cv: el perfil debe incluir al menos 3 skills")
	// ErrCVNivelInvalido se devuelve cuando el nivel no está en el rango esperado.
	ErrCVNivelInvalido = errors.New("cv: el nivel debe ser junior, semi, senior o lead")
	// ErrCVExpInvalido se devuelve cuando exp_anios es negativo.
	ErrCVExpInvalido = errors.New("cv: exp_anios no puede ser negativo")
)

var nivelValido = map[string]struct{}{
	"junior": {},
	"semi":   {},
	"senior": {},
	"lead":   {},
}

// campos requeridos del JSON de extracción de CV.
var requiredFields = []string{
	"rol", "nivel", "exp_anios", "skills", "idiomas", "ubicacion",
	"modalidad", "busca", "keywords_rol", "keywords_skills",
}

// ParseCV decodifica y valida estrictamente el JSON de la IA. Devuelve errores
// claros y tipados para cada tipo de fallo.
func ParseCV(text string) (*CVProfile, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, ErrCVParseJSON
	}

	// Primero validamos que sea un objeto JSON y que contenga los campos.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
		return nil, ErrCVParseJSON
	}
	if len(raw) == 0 {
		return nil, ErrCVParseJSON
	}
	for _, field := range requiredFields {
		if _, ok := raw[field]; !ok {
			return nil, fmt.Errorf("%w: falta el campo %q", ErrCVMissingField, field)
		}
	}

	var profile CVProfile
	if err := json.Unmarshal([]byte(trimmed), &profile); err != nil {
		return nil, ErrCVParseJSON
	}

	if err := validateProfile(&profile); err != nil {
		return nil, err
	}
	return &profile, nil
}

func validateProfile(p *CVProfile) error {
	if p.Skills == nil || len(p.Skills) < 3 {
		return ErrCVTooFewSkills
	}
	if p.Nivel != "" {
		if _, ok := nivelValido[strings.ToLower(p.Nivel)]; !ok {
			return ErrCVNivelInvalido
		}
		p.Nivel = strings.ToLower(p.Nivel)
	}
	if p.ExpAnios < 0 {
		return ErrCVExpInvalido
	}
	// Límites del anexo B.1.
	if len(p.KeywordsRol) > 6 {
		p.KeywordsRol = p.KeywordsRol[:6]
	}
	if len(p.KeySkills) > 9 {
		p.KeySkills = p.KeySkills[:9]
	}
	return nil
}
