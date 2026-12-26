// Package cv sanitización del perfil extraído por la IA (Parte 3.4).
package cv

import (
	"regexp"
	"strings"
)

var (
	// emailRe coincide con direcciones de correo electrónico.
	emailRe = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`)
	// phoneRe coincide con números de teléfono (con o sin código de país).
	phoneRe = regexp.MustCompile(`\+\d{1,3}[\s\-]?\(?\d{1,4}\)?[\s\-]?\d{3,4}[\s\-]?\d{3,4}`)
	// rutRe coincide con RUT chileno con o sin puntos separadores.
	rutRe = regexp.MustCompile(`\d{1,2}\.\d{3}\.\d{3}-[0-9Kk]|\d{7,8}-[0-9Kk]`)
	// urlRe coincide con URLs personales (http/https).
	urlRe = regexp.MustCompile(`https?://\S+`)
)

// Sanitize elimina datos personales que la IA pudiera haber dejado en el perfil:
// correos electrónicos, teléfonos, RUT y URLs personales. Devuelve el texto
// limpio con espacios colapsados. Nunca devuelve los datos originales.
func Sanitize(text string) string {
	text = emailRe.ReplaceAllString(text, "")
	text = phoneRe.ReplaceAllString(text, "")
	text = rutRe.ReplaceAllString(text, "")
	text = urlRe.ReplaceAllString(text, "")
	return collapseSpaces(text)
}

// collapseSpaces colapsa espacios en blanco y recorta bordes.
func collapseSpaces(text string) string {
	var b strings.Builder
	prevSpace := true // evitar espacios iniciales
	for _, r := range text {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	result := strings.TrimSpace(b.String())
	return result
}

// SanitizeProfile aplica sanitización a los campos de texto del perfil y
// descarta las entradas que quedan vacías (ej. una skill que solo era un
// correo eliminado).
func SanitizeProfile(p *CVProfile) {
	p.Rol = Sanitize(p.Rol)
	p.Ubicacion = Sanitize(p.Ubicacion)
	p.Modalidad = Sanitize(p.Modalidad)
	p.Busca = Sanitize(p.Busca)
	p.Skills = compactStrings(sanitizeStrings(p.Skills))
	p.Idiomas = compactStrings(sanitizeStrings(p.Idiomas))
	p.KeywordsRol = compactStrings(sanitizeStrings(p.KeywordsRol))
	p.KeySkills = compactStrings(sanitizeStrings(p.KeySkills))
}

func sanitizeStrings(items []string) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, Sanitize(it))
	}
	return out
}

func compactStrings(items []string) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it) != "" {
			out = append(out, it)
		}
	}
	return out
}
