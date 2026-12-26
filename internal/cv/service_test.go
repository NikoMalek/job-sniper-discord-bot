package cv

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/llm"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

// fakeCVProvider simula un proveedor de la cadena LLM_CV_CHAIN (Parte 2).
type fakeCVProvider struct {
	name    string
	respond func(llm.CompleteRequest) (llm.CompleteResponse, error)
	calls   int
	mu      sync.Mutex
}

func (f *fakeCVProvider) Name() string      { return f.name }
func (f *fakeCVProvider) Kind() string      { return "fake" }
func (f *fakeCVProvider) SupportsPDF() bool { return true }
func (f *fakeCVProvider) Complete(ctx context.Context, req llm.CompleteRequest) (llm.CompleteResponse, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return f.respond(req)
}
func (f *fakeCVProvider) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

const (
	validCVResponse = `{"rol":"desarrollador","nivel":"senior","exp_anios":5,"skills":["go","postgresql","aws"],"idiomas":["español","ingles"],"ubicacion":"Santiago","modalidad":"remoto","busca":"backend","keywords_rol":["backend","dev"],"keywords_skills":["go","postgresql","aws"]}`
	invalidJSON     = `{no es json valido`
	tooFewSkills    = `{"rol":"dev","nivel":"junior","exp_anios":1,"skills":["go","sql"],"idiomas":[],"ubicacion":"Santiago","modalidad":"remoto","busca":"x","keywords_rol":[],"keywords_skills":[]}`
)

func newTestService(t *testing.T) (*store.Store, *Service, *fakeCVProvider) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "cv.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	provider := &fakeCVProvider{name: "fake-cv"}
	svc := NewService(st, provider, nil, nil, "1")
	svc.download = func(ctx context.Context, url string) ([]byte, error) {
		return makeTestPDF(1), nil
	}
	return st, svc, provider
}

func TestServiceUploadPDFValidoLlamaIA(t *testing.T) {
	_, svc, provider := newTestService(t)
	provider.respond = func(llm.CompleteRequest) (llm.CompleteResponse, error) {
		return llm.CompleteResponse{Text: validCVResponse, TokensIn: 100, TokensOut: 200, Model: "fake-model"}, nil
	}

	result, err := svc.Upload(context.Background(), 123, "https://cdn.discordapp.com/attachments/1/cv.pdf")
	if err != nil {
		t.Fatalf("Upload() inesperado error: %v", err)
	}
	if result.Unchanged {
		t.Fatal("Upload() Unchanged=true, quiere false (primera subida)")
	}
	if result.Profile == nil {
		t.Fatal("perfil no extraído")
	}
	if result.Profile.Rol != "desarrollador" || len(result.Profile.Skills) != 3 {
		t.Errorf("perfil inesperado: %+v", result.Profile)
	}
	if provider.callCount() != 1 {
		t.Errorf("llamadas a la IA = %d, quiere 1", provider.callCount())
	}
	// El perfil se puede ver (está guardado).
	entry, err := svc.View(context.Background(), 123)
	if err != nil {
		t.Fatalf("View() error: %v", err)
	}
	if entry.ProfileLine == "" {
		t.Error("profile_line vacío tras guardar")
	}
}

func TestServiceUploadCuatroPaginasRechazadoSinIA(t *testing.T) {
	st, svc, provider := newTestService(t)
	svc.download = func(ctx context.Context, url string) ([]byte, error) {
		return makeTestPDF(4), nil
	}
	provider.respond = func(llm.CompleteRequest) (llm.CompleteResponse, error) {
		t.Error("la IA no debería llamarse para PDF de 4 páginas")
		return llm.CompleteResponse{}, nil
	}

	_, err := svc.Upload(context.Background(), 123, "https://cdn.discordapp.com/attachments/2/cv.pdf")
	if !errors.Is(err, ErrTooManyPages) {
		t.Errorf("Upload(4 páginas) = %v, quiere ErrTooManyPages", err)
	}
	if provider.callCount() != 0 {
		t.Errorf("llamadas a la IA = %d, quiere 0", provider.callCount())
	}
	// No debe quedar CV guardado para ese usuario.
	entry, err := st.GetUserCV(context.Background(), 123)
	if err != nil || entry != nil {
		t.Errorf("GetUserCV = %v, %v, quiere nil", entry, err)
	}
}

func TestServiceUploadMismoHashSinLlamarIA(t *testing.T) {
	_, svc, provider := newTestService(t)
	provider.respond = func(llm.CompleteRequest) (llm.CompleteResponse, error) {
		return llm.CompleteResponse{Text: validCVResponse}, nil
	}

	first, err := svc.Upload(context.Background(), 123, "https://cdn.discordapp.com/attachments/3/cv.pdf")
	if err != nil || first.Unchanged {
		t.Fatalf("primera Upload: err=%v unchanged=%v", err, first.Unchanged)
	}
	callsAfterFirst := provider.callCount()

	second, err := svc.Upload(context.Background(), 123, "https://cdn.discordapp.com/attachments/3/cv.pdf")
	if err != nil {
		t.Fatalf("segunda Upload() error: %v", err)
	}
	if !second.Unchanged {
		t.Error("segunda Upload Unchanged=false, quiere true (mismo cv_hash)")
	}
	if provider.callCount() != callsAfterFirst {
		t.Errorf("llamadas a la IA después de mismo hash = %d, quiere %d (no se volvió a llamar)",
			provider.callCount(), callsAfterFirst)
	}
}

func TestServiceUploadIARespuestaInvalida(t *testing.T) {
	_, svc, provider := newTestService(t)
	provider.respond = func(llm.CompleteRequest) (llm.CompleteResponse, error) {
		return llm.CompleteResponse{Text: invalidJSON}, nil
	}

	_, err := svc.Upload(context.Background(), 123, "https://cdn.discordapp.com/attachments/4/cv.pdf")
	if !errors.Is(err, ErrCVReadFailed) {
		t.Errorf("Upload(IA invalida) = %v, quiere ErrCVReadFailed", err)
	}
	if provider.callCount() != 1 {
		t.Errorf("llamadas a la IA = %d, quiere 1", provider.callCount())
	}
}

func TestServiceUploadIAConPocasSkills(t *testing.T) {
	_, svc, provider := newTestService(t)
	provider.respond = func(llm.CompleteRequest) (llm.CompleteResponse, error) {
		return llm.CompleteResponse{Text: tooFewSkills}, nil
	}

	_, err := svc.Upload(context.Background(), 123, "https://cdn.discordapp.com/attachments/5/cv.pdf")
	if !errors.Is(err, ErrCVReadFailed) {
		t.Errorf("Upload(<3 skills) = %v, quiere ErrCVReadFailed", err)
	}
}

func TestServiceUploadBYOKSinPDF(t *testing.T) {
	st, svc, provider := newTestService(t)
	if err := st.SaveBYOKKey(context.Background(), store.BYOKKey{
		DiscordUserID: 123,
		Provider:      store.BYOKProviderGemini,
		Model:         "gemini-model",
		SupportsPDF:   false,
		KeyEnc:        []byte("enc"),
		Nonce:         []byte("nonce"),
		CreatedAt:     time.Now(),
	}); err != nil {
		t.Fatalf("SaveBYOKKey: %v", err)
	}
	provider.respond = func(llm.CompleteRequest) (llm.CompleteResponse, error) {
		t.Error("la IA no debería llamarse cuando BYOK no soporta PDF")
		return llm.CompleteResponse{}, nil
	}

	_, err := svc.Upload(context.Background(), 123, "https://cdn.discordapp.com/attachments/6/cv.pdf")
	if !errors.Is(err, ErrBYOKNoPDF) {
		t.Errorf("Upload(BYOK sin PDF) = %v, quiere ErrBYOKNoPDF", err)
	}
	if provider.callCount() != 0 {
		t.Errorf("llamadas a la IA = %d, quiere 0", provider.callCount())
	}
}
