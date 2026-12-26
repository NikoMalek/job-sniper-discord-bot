package cv

import (
	"strings"
	"testing"
)

func TestSanitizeRemueveDatosPersonales(t *testing.T) {
	input := "Contacto: juan.perez@empresa.cl | +56 9 1234 5678 | RUT 12.345.678-9 | https://juan.dev | Skills: go, sql"
	out := Sanitize(input)
	if strings.Contains(out, "@") {
		t.Errorf("email no removido: %s", out)
	}
	if strings.Contains(out, "+56") {
		t.Errorf("telefono no removido: %s", out)
	}
	if strings.Contains(out, "12.345.678-9") {
		t.Errorf("RUT no removido: %s", out)
	}
	if strings.Contains(out, "https://") {
		t.Errorf("URL personal no removida: %s", out)
	}
	// Los datos no personales se conservan.
	if !strings.Contains(out, "go") || !strings.Contains(out, "sql") {
		t.Errorf("habilidades removidas por error: %s", out)
	}
	// No debe quedar datos personales crudos.
	for _, dato := range []string{"juan.perez@empresa.cl", "+56 9 1234 5678", "12.345.678-9", "https://juan.dev"} {
		if strings.Contains(out, dato) {
			t.Errorf("dato personal crudo queda en salida: %q en %q", dato, out)
		}
	}
}

func TestSanitizeRUTVariantes(t *testing.T) {
	casos := []string{"12.345.678-9", "12345678-K", "1.111.111-1"}
	for _, rut := range casos {
		out := Sanitize("RUT " + rut)
		if strings.Contains(out, rut) {
			t.Errorf("RUT %q no removido: %s", rut, out)
		}
	}
}

func TestSanitizeColapsaEspacios(t *testing.T) {
	if got := Sanitize("contacto:   juan@x.cl   y   https://x.cl"); got != "contacto: y" {
		t.Errorf("Sanitize = %q, quiere %q", got, "contacto: y")
	}
}

func TestSanitizeProfile(t *testing.T) {
	p := &CVProfile{
		Rol:         "Dev juan@x.cl",
		Skills:      []string{"go", "juan@x.cl"},
		Idiomas:     []string{"español"},
		Ubicacion:   "Santiago https://x.cl",
		Busca:       "remoto +56 9 1234 5678",
		KeywordsRol: []string{"dev juan@x.cl"},
		KeySkills:   []string{"go"},
	}
	SanitizeProfile(p)
	if p.Rol != "Dev" {
		t.Errorf("Rol = %q, quiere %q", p.Rol, "Dev")
	}
	if len(p.Skills) != 1 || p.Skills[0] != "go" {
		t.Errorf("Skills = %v, quiere [go]", p.Skills)
	}
	if p.Ubicacion != "Santiago" {
		t.Errorf("Ubicacion = %q, quiere %q", p.Ubicacion, "Santiago")
	}
	if p.Busca != "remoto" {
		t.Errorf("Busca = %q, quiere %q", p.Busca, "remoto")
	}
	if len(p.KeywordsRol) != 1 || p.KeywordsRol[0] != "dev" {
		t.Errorf("KeywordsRol = %v, quiere [dev]", p.KeywordsRol)
	}
}
