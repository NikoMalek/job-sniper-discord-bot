// Package cv servicio de subida y extracción del CV (Parte 3).
package cv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/llm"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

// ErrNoUserCV indica que el usuario no tiene un CV guardado (mismo sentinel
// que store.ErrNoUserCV, por lo que errors.Is coincide).
var ErrNoUserCV = store.ErrNoUserCV

// cvExtractionSystemPrompt es el mensaje de sistema fijo para la extracción.
const cvExtractionSystemPrompt = `Eres un asistente que extrae perfiles de currículum vitae. Responde únicamente con el JSON solicitado, sin texto adicional, sin markdown y sin datos personales.`

// cvExtractionUserPrompt es el prompt del Anexo B.1 enviado junto con el PDF.
const cvExtractionUserPrompt = `Lee el CV adjunto (puede ser texto o imagen). Devuelve SOLO un JSON con estas claves, sin texto adicional y SIN datos personales (nombre, correo, teléfono, dirección, RUT, enlaces personales):
{"rol":"","nivel":"junior|semi|senior|lead","exp_anios":0,"skills":[],"idiomas":[],"ubicacion":"","modalidad":"","busca":"","keywords_rol":[],"keywords_skills":[]}
keywords_rol: hasta 6 títulos de cargo y sinónimos en español e inglés. keywords_skills: hasta 9 tecnologías o habilidades clave. En minúsculas, sin tildes.`

// promptVersion es la versión del prompt de extracción (se inyecta desde .env).
var defaultPromptVersion = "1"

// Keywords agrupa las palabras clave extraídas del CV.
type Keywords struct {
	KeywordsRol    []string `json:"keywords_rol"`
	KeywordsSkills []string `json:"keywords_skills"`
}

// UploadResult es el resultado de subir un CV.
type UploadResult struct {
	CVHash      string
	Profile     *CVProfile
	ProfileLine string
	Unchanged   bool
}

// downloadFunc descarga un adjunto y devuelve sus bytes en memoria.
type downloadFunc func(context.Context, string) ([]byte, error)

// Service orquesta la subida, extracción y gestión del CV. El PDF vive solo
// en memoria y se descarta tras guardar el perfil.
type Service struct {
	store         *store.Store
	chain         llm.Provider
	http          *http.Client
	now           func() time.Time
	promptVersion string
	download      downloadFunc
}

// NewService construye el servicio de CV. chain es la cadena LLM_CV_CHAIN
// (filtrada por SupportsPDF en la Parte 2).
func NewService(store *store.Store, chain llm.Provider, httpClient *http.Client, now func() time.Time, promptVersion string) *Service {
	if promptVersion == "" {
		promptVersion = defaultPromptVersion
	}
	if now == nil {
		now = time.Now
	}
	s := &Service{
		store:         store,
		chain:         chain,
		http:          httpClient,
		now:           now,
		promptVersion: promptVersion,
	}
	s.download = func(ctx context.Context, url string) ([]byte, error) {
		return DownloadAttachment(ctx, s.http, url)
	}
	return s
}

// Upload descarga el adjunto, valida el PDF, extrae el perfil con la IA y lo
// guarda. Si el cv_hash coincide con el guardado, devuelve Unchanged sin llamar
// a la IA. El PDF nunca se persiste en disco.
func (s *Service) Upload(ctx context.Context, userID int64, attachmentURL string) (*UploadResult, error) {
	if attachmentURL == "" {
		return nil, ErrNoAttachment
	}

	dl := s.download
	if dl == nil {
		dl = func(ctx context.Context, url string) ([]byte, error) {
			return DownloadAttachment(ctx, s.http, url)
		}
	}
	dlCtx, cancel := context.WithTimeout(ctx, pdfDownloadTimeout)
	defer cancel()
	data, err := dl(dlCtx, attachmentURL)
	if err != nil {
		return nil, err
	}
	// data solo vive en memoria; no se escribe a disco en ningún punto.

	pages, err := ValidatePDF(data)
	if err != nil {
		return nil, err
	}

	cvHash := sha256Hex(data)

	day := store.SantiagoDay(s.now())
	existing, err := s.store.GetUserCV(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("cv: leer cv existente: %w", err)
	}
	if existing != nil && existing.CVHash == cvHash {
		return &UploadResult{CVHash: cvHash, Unchanged: true}, nil
	}

	uploads, err := s.store.GetCVUploadsToday(ctx, userID, day)
	if err != nil {
		return nil, fmt.Errorf("cv: leer contador de subidas: %w", err)
	}
	if uploads >= maxUploadsPerDay {
		return nil, ErrCVUploadLimit
	}

	// Gate BYOK: si el usuario trae clave propia sin soporte de PDF, no se
	// intenta subir el archivo al proveedor; se ofrece /cv texto.
	byok, err := s.store.GetBYOKKey(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("cv: leer clave byok: %w", err)
	}
	if byok != nil && !byok.SupportsPDF {
		return nil, ErrBYOKNoPDF
	}

	if s.chain == nil {
		return nil, ErrCVReadFailed
	}

	resp, err := s.chain.Complete(ctx, llm.CompleteRequest{
		System:       cvExtractionSystemPrompt,
		User:         cvExtractionUserPrompt,
		PDF:          data,
		MaxOutTokens: 400,
		JSONMode:     true,
	})
	if err != nil {
		return nil, ErrCVReadFailed
	}

	profile, err := ParseCV(resp.Text)
	if err != nil {
		return nil, ErrCVReadFailed
	}
	SanitizeProfile(profile)

	profileLine := RenderLine(profile)
	profileJSON, err := json.Marshal(profile)
	if err != nil {
		return nil, fmt.Errorf("cv: serializar perfil: %w", err)
	}
	keywordsJSON, err := json.Marshal(Keywords{
		KeywordsRol:    profile.KeywordsRol,
		KeywordsSkills: profile.KeySkills,
	})
	if err != nil {
		return nil, fmt.Errorf("cv: serializar keywords: %w", err)
	}

	now := s.now()
	_, err = s.store.SaveUserCV(ctx, store.UserCV{
		DiscordUserID: userID,
		CVHash:        cvHash,
		ProfileJSON:   string(profileJSON),
		ProfileLine:   profileLine,
		KeywordsJSON:  string(keywordsJSON),
		PromptVersion: s.promptVersion,
		Pages:         pages,
		UploadsDay:    day,
		UploadsToday:  uploads + 1,
		CreatedAt:     now,
		UpdatedAt:     now,
	})
	if err != nil {
		return nil, fmt.Errorf("cv: guardar perfil: %w", err)
	}

	return &UploadResult{
		CVHash:      cvHash,
		Profile:     profile,
		ProfileLine: profileLine,
	}, nil
}

// View devuelve el CV guardado del usuario, si existe.
func (s *Service) View(ctx context.Context, userID int64) (*store.UserCV, error) {
	cv, err := s.store.GetUserCV(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("cv: leer cv: %w", err)
	}
	if cv == nil {
		return nil, store.ErrNoUserCV
	}
	return cv, nil
}

// Delete borra el CV del usuario y reporta si se eliminó algo.
func (s *Service) Delete(ctx context.Context, userID int64) (bool, error) {
	deleted, err := s.store.DeleteUserCV(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("cv: borrar cv: %w", err)
	}
	return deleted, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
