package cv

import (
	"errors"
	"testing"
)

func validProfileJSON() string {
	return `{"rol":"desarrollador","nivel":"senior","exp_anios":5,"skills":["go","postgresql","aws"],"idiomas":["español","inglés"],"ubicacion":"Santiago","modalidad":"remoto","busca":"roles de backend","keywords_rol":["backend","dev","ingeniero"],"keywords_skills":["go","postgresql","aws","docker"]}`
}

func TestParseCVValido(t *testing.T) {
	p, err := ParseCV(validProfileJSON())
	if err != nil {
		t.Fatalf("ParseCV válido inesperado error: %v", err)
	}
	if p.Rol != "desarrollador" || p.Nivel != "senior" || p.ExpAnios != 5 {
		t.Errorf("perfil inesperado: %+v", p)
	}
	if len(p.Skills) != 3 || len(p.Idiomas) != 2 {
		t.Errorf("skills/idiomas inesperados: %+v", p)
	}
	if len(p.KeywordsRol) > 6 || len(p.KeySkills) > 9 {
		t.Errorf("límites de keywords excedidos: %+v", p)
	}
}

func TestParseCVVacio(t *testing.T) {
	for _, input := range []string{"", "   ", "null", "[]", "42", `"texto"`} {
		if _, err := ParseCV(input); !errors.Is(err, ErrCVParseJSON) {
			t.Errorf("ParseCV(%q) = %v, quiere ErrCVParseJSON", input, err)
		}
	}
}

func TestParseCVJSONInvalido(t *testing.T) {
	for _, input := range []string{"{no valido", "{rol: }", `{"rol"}`} {
		if _, err := ParseCV(input); !errors.Is(err, ErrCVParseJSON) {
			t.Errorf("ParseCV(%q) = %v, quiere ErrCVParseJSON", input, err)
		}
	}
}

func TestParseCVObjetoValidoPeroCamposFaltan(t *testing.T) {
	if _, err := ParseCV(`{"rol": "x"}`); !errors.Is(err, ErrCVMissingField) {
		t.Errorf("ParseCV({rol solo}) = %v, quiere ErrCVMissingField", err)
	}
}

func TestParseCVFaltaCampo(t *testing.T) {
	base := `{"rol":"desarrollador","nivel":"senior","exp_anios":5,"skills":["a","b","c"],"idiomas":[],"ubicacion":"Santiago","modalidad":"remoto","busca":"x","keywords_rol":["a"],"keywords_skills":["a"]}`
	// quitar skills
	sinSkills := `{"rol":"desarrollador","nivel":"senior","exp_anios":5,"idiomas":[],"ubicacion":"Santiago","modalidad":"remoto","busca":"x","keywords_rol":["a"],"keywords_skills":["a"]}`
	if _, err := ParseCV(sinSkills); !errors.Is(err, ErrCVMissingField) {
		t.Errorf("ParseCV sin skills = %v, quiere ErrCVMissingField", err)
	}
	_ = base
}

func TestParseCVMenosDeTresSkills(t *testing.T) {
	pocos := `{"rol":"dev","nivel":"junior","exp_anios":1,"skills":["go","sql"],"idiomas":[],"ubicacion":"Santiago","modalidad":"remoto","busca":"x","keywords_rol":[],"keywords_skills":[]}`
	if _, err := ParseCV(pocos); !errors.Is(err, ErrCVTooFewSkills) {
		t.Errorf("ParseCV(2 skills) = %v, quiere ErrCVTooFewSkills", err)
	}
}

func TestParseCVNivelInvalido(t *testing.T) {
	malNivel := `{"rol":"dev","nivel":"experto","exp_anios":1,"skills":["go","sql","python"],"idiomas":[],"ubicacion":"Santiago","modalidad":"remoto","busca":"x","keywords_rol":[],"keywords_skills":[]}`
	if _, err := ParseCV(malNivel); !errors.Is(err, ErrCVNivelInvalido) {
		t.Errorf("ParseCV(nivel invalido) = %v, quiere ErrCVNivelInvalido", err)
	}
}

func TestParseCVExpNegativo(t *testing.T) {
	malExp := `{"rol":"dev","nivel":"junior","exp_anios":-1,"skills":["go","sql","python"],"idiomas":[],"ubicacion":"Santiago","modalidad":"remoto","busca":"x","keywords_rol":[],"keywords_skills":[]}`
	if _, err := ParseCV(malExp); !errors.Is(err, ErrCVExpInvalido) {
		t.Errorf("ParseCV(exp negativo) = %v, quiere ErrCVExpInvalido", err)
	}
}

func TestParseCVLímitesKeywords(t *testing.T) {
	muchosRol := `{"rol":"dev","nivel":"junior","exp_anios":1,"skills":["go","sql","python"],"idiomas":[],"ubicacion":"Santiago","modalidad":"remoto","busca":"x","keywords_rol":["a","b","c","d","e","f","g"],"keywords_skills":[]}`
	p, err := ParseCV(muchosRol)
	if err != nil {
		t.Fatalf("ParseCV error: %v", err)
	}
	if len(p.KeywordsRol) != 6 {
		t.Errorf("keywords_rol = %d, quiere 6 (recorte)", len(p.KeywordsRol))
	}

	muchosSkills := `{"rol":"dev","nivel":"junior","exp_anios":1,"skills":["go","sql","python"],"idiomas":[],"ubicacion":"Santiago","modalidad":"remoto","busca":"x","keywords_rol":[],"keywords_skills":["a","b","c","d","e","f","g","h","i","j"]}`
	p, err = ParseCV(muchosSkills)
	if err != nil {
		t.Fatalf("ParseCV error: %v", err)
	}
	if len(p.KeySkills) != 9 {
		t.Errorf("keywords_skills = %d, quiere 9 (recorte)", len(p.KeySkills))
	}
}
