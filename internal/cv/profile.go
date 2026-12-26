// Package cv renderizado del profile_line (Parte 3.5).
package cv

import (
	"fmt"
	"strings"
)

// maxProfileLineRunes es el tope de caracteres del profile_line (~600, ~150 tokens).
const maxProfileLineRunes = 600

// RenderLine construye el profile_line compacto:
// "rol:...|exp:..a|nivel:..|skills:a,b,c|idiomas:..|ubic:..|busca:..".
// Se trunca a maxProfileLineRunes runes si se excede.
func RenderLine(p *CVProfile) string {
	skills := strings.Join(nonEmpty(p.Skills), ",")
	idiomas := strings.Join(nonEmpty(p.Idiomas), ",")
	line := fmt.Sprintf(
		"rol:%s|exp:%da|nivel:%s|skills:%s|idiomas:%s|ubic:%s|busca:%s",
		p.Rol, p.ExpAnios, p.Nivel, skills, idiomas, p.Ubicacion, p.Busca,
	)
	if len(line) > maxProfileLineRunes {
		line = line[:maxProfileLineRunes]
	}
	return line
}

// nonEmpty descarta cadenas vacías antes de unir.
func nonEmpty(items []string) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it) != "" {
			out = append(out, it)
		}
	}
	return out
}
