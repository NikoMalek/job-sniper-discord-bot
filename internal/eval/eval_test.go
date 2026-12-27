package eval

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/llm"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

func newEvalStore(t *testing.T) (*store.Store, func()) {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "eval.db"))
	if err != nil {
		t.Fatalf("store.Open() = %v, want nil error", err)
	}
	return s, func() {
		if err := s.Close(); err != nil {
			t.Errorf("store.Close() = %v, want nil", err)
		}
	}
}

type cvSpec struct {
	userID      int64
	cvID        string
	cvHash      string
	profileLine string
	keywords    string
	minMatch    int
}

func seedGuild(t *testing.T, s *store.Store, guildID int64, maxOffersDay int, cvs ...cvSpec) {
	t.Helper()
	ctx := context.Background()
	if err := s.SaveGuildPlan(ctx, store.GuildPlan{
		GuildID:          guildID,
		Plan:             "grande",
		MaxCVs:           30,
		MaxOffersDay:     maxOffersDay,
		MonthlyBudgetUSD: 0,
		Mode:             store.PlanModeAI,
	}); err != nil {
		t.Fatalf("SaveGuildPlan() = %v", err)
	}
	for _, spec := range cvs {
		if _, err := s.SaveUserCV(ctx, store.UserCV{
			DiscordUserID: spec.userID,
			CVID:          spec.cvID,
			CVHash:        spec.cvHash,
			ProfileLine:   spec.profileLine,
			KeywordsJSON:  spec.keywords,
			PromptVersion: "1",
		}); err != nil {
			t.Fatalf("SaveUserCV() = %v", err)
		}
		if _, err := s.ActivateGuildCV(ctx, guildID, spec.userID, 30, spec.minMatch); err != nil {
			t.Fatalf("ActivateGuildCV() = %v", err)
		}
	}
}

type fakeProvider struct {
	mu        sync.Mutex
	calls     int
	responses []string // se consumen en orden
	captured  []llm.CompleteRequest
}

func (f *fakeProvider) Name() string      { return "fake" }
func (f *fakeProvider) Kind() string      { return "fake" }
func (f *fakeProvider) SupportsPDF() bool { return false }
func (f *fakeProvider) Complete(ctx context.Context, req llm.CompleteRequest) (llm.CompleteResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.captured = append(f.captured, req)
	text := ""
	if len(f.responses) > 0 {
		text = f.responses[0]
		f.responses = f.responses[1:]
	}
	return llm.CompleteResponse{
		Text:           text,
		TokensIn:       100,
		TokensCachedIn: 10,
		TokensOut:      40,
		Model:          "fake-model",
	}, nil
}

func (f *fakeProvider) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeProvider) lastRequest() llm.CompleteRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.captured) == 0 {
		return llm.CompleteRequest{}
	}
	return f.captured[len(f.captured)-1]
}

type fakeNotifier struct {
	mu    sync.Mutex
	calls []notifyCall
}

type notifyCall struct {
	guildID int64
	userID  int64
	cvID    string
	score   int
	offerID string
}

func (f *fakeNotifier) Notify(ctx context.Context, guildID, userID int64, cvID string, offer Offer, score int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, notifyCall{guildID, userID, cvID, score, offer.ID})
	return nil
}

func (f *fakeNotifier) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func cvKeywords(rol []string, skills []string) string {
	rolJSON := "["
	for i, r := range rol {
		if i > 0 {
			rolJSON += ","
		}
		rolJSON += `"` + r + `"`
	}
	rolJSON += "]"
	skillsJSON := "["
	for i, s := range skills {
		if i > 0 {
			skillsJSON += ","
		}
		skillsJSON += `"` + s + `"`
	}
	skillsJSON += "]"
	return `{"keywords_rol":` + rolJSON + `,"keywords_skills":` + skillsJSON + `}`
}

func TestEvalOneCallPerSharedOffer(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newEvalStore(t)
	defer cleanup()

	guilds := []int64{11, 22, 33}
	spec := cvSpec{
		userID:      1000,
		cvHash:      "cv-hash-alfa",
		profileLine: "rol:developer|exp:5a|nivel:senior|skills:go,sql|idiomas:es|ubic:remoto|busca:tiempo completo",
		keywords:    cvKeywords([]string{"developer"}, []string{"go"}),
		minMatch:    4,
	}
	for _, g := range guilds {
		seedGuild(t, s, g, 10, spec)
	}

	fake := &fakeProvider{responses: []string{`[{"i":1,"s":5}]`}}
	notifier := &fakeNotifier{}
	motor, err := NewMotor(Options{
		Store:    s,
		LLM:      fake,
		Notifier: notifier,
		PriceFunc: func(in, cached, out int) float64 {
			return (float64(in)*1.0 + float64(out)*2.0) / 1_000_000
		},
		PromptVersion: "1",
	})
	if err != nil {
		t.Fatalf("NewMotor() = %v", err)
	}

	offerHash := OfferHash("linkedin", "Go Developer", "Buscamos desarrollador Go con SQL")
	outcomes, err := motor.EvaluateOffers(ctx, []Offer{{
		ID:          "job-1",
		Portal:      "linkedin",
		Title:       "Go Developer",
		Description: "Buscamos desarrollador Go con SQL",
		Company:     "Acme",
		URL:         "https://example.com/job-1",
		GuildIDs:    guilds,
	}})
	if err != nil {
		t.Fatalf("EvaluateOffers() = %v", err)
	}
	if len(outcomes) != 1 {
		t.Fatalf("outcomes = %d, want 1", len(outcomes))
	}
	o := outcomes[0]
	if o.Calls != 1 {
		t.Errorf("outcome.Calls = %d, want 1 (una llamada por oferta compartida)", o.Calls)
	}
	if fake.callCount() != 1 {
		t.Errorf("provider calls = %d, want 1", fake.callCount())
	}
	if len(o.Results) != len(guilds) {
		t.Errorf("resultados = %d, want %d", len(o.Results), len(guilds))
	}
	for _, r := range o.Results {
		if r.Score != 5 {
			t.Errorf("resultado cv=%s score=%d, want 5", r.CVID, r.Score)
		}
		if r.Cached {
			t.Errorf("resultado cv=%s no debe venir de caché", r.CVID)
		}
		if !r.Alerted {
			t.Errorf("resultado cv=%s debe estar alertado (score 5 >= min_match 4)", r.CVID)
		}
	}
	// Caché por (offer_hash, cv_hash, prompt_version) en cada servidor.
	for _, g := range guilds {
		sc, err := s.GetEvalScore(ctx, offerHash, "cv-hash-alfa", "1")
		if err != nil || sc == nil || sc.Score != 5 {
			t.Errorf("GetEvalScore(guild=%d) = %v, %v, want score 5", g, sc, err)
		}
	}
	// Contador diario una vez por servidor.
	for _, g := range guilds {
		sent, err := s.DailyOffers(ctx, g, store.SantiagoDay(time.Now()))
		if err != nil || sent != 1 {
			t.Errorf("DailyOffers(guild=%d) = %d, %v, want 1, nil", g, sent, err)
		}
	}
	// Una alerta por servidor, sin duplicados.
	if notifier.count() != len(guilds) {
		t.Errorf("notifier calls = %d, want %d", notifier.count(), len(guilds))
	}
	// Costo atribuido por servidor: total repartido en 3 partes iguales.
	month := time.Now().In(store.SantiagoLocation()).Format("2006-01")
	total := 100*1.0 + 40*2.0 // 180 (micro-usd por la escala de prueba)
	for _, g := range guilds {
		cost, err := s.MonthlyCostByGuild(ctx, g, month)
		if err != nil {
			t.Fatalf("MonthlyCostByGuild(guild=%d) = %v", g, err)
		}
		want := total / 3 / 1_000_000
		if mathAbs(cost-want) > 1e-12 {
			t.Errorf("MonthlyCostByGuild(guild=%d) = %f, want ~%f", g, cost, want)
		}
	}
	// Prompt: Anexo B.2, id local 1, orden por cv_id, oferta al final.
	req := fake.lastRequest()
	if !strings.Contains(req.User, "PERFILES") {
		t.Errorf("falta PERFILES en el prompt: %q", req.User)
	}
	if !strings.Contains(req.User, "OFERTA") {
		t.Errorf("falta OFERTA en el prompt: %q", req.User)
	}
	if !strings.Contains(req.User, "1|rol:developer|") {
		t.Errorf("falta el perfil con id local 1: %q", req.User)
	}
	if !strings.Contains(req.User, "titulo: Go Developer") {
		t.Errorf("falta titulo en el prompt: %q", req.User)
	}
	if !strings.Contains(req.User, "desc: buscamos desarrollador go con sql") {
		t.Errorf("falta desc en el prompt: %q", req.User)
	}
	if req.MaxOutTokens != 12*1+30 {
		t.Errorf("MaxOutTokens = %d, want %d", req.MaxOutTokens, 12*1+30)
	}
	if !req.JSONMode {
		t.Errorf("JSONMode debe ser true")
	}
	if req.System != evalSystemPrompt {
		t.Errorf("system prompt no es el fijo del Anexo B.2")
	}
}

func TestEvalMissingIdsSplitBatch(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newEvalStore(t)
	defer cleanup()

	seedGuild(t, s, 1, 10,
		cvSpec{userID: 2001, cvID: "cv-a", cvHash: "hash-a",
			profileLine: "rol:developer|exp:3a|nivel:semi|skills:go|idiomas:es|ubic:remoto|busca:tiempo completo",
			keywords:    cvKeywords([]string{"developer"}, []string{"go"}), minMatch: 4},
		cvSpec{userID: 2002, cvID: "cv-b", cvHash: "hash-b",
			profileLine: "rol:qa|exp:2a|nivel:junior|skills:go,sql|idiomas:es|ubic:presencial|busca:tiempo completo",
			keywords:    cvKeywords([]string{"qa"}, []string{"go", "sql"}), minMatch: 4},
	)

	// Primera respuesta: array vacío (faltan todos los ids) -> dividir y reintentar.
	// Mitades: [cv-a] -> [{"i":1,"s":4}], [cv-b] -> [{"i":1,"s":2}].
	fake := &fakeProvider{responses: []string{`[]`, `[{"i":1,"s":4}]`, `[{"i":1,"s":2}]`}}
	notifier := &fakeNotifier{}
	motor, err := NewMotor(Options{Store: s, LLM: fake, Notifier: notifier})
	if err != nil {
		t.Fatalf("NewMotor() = %v", err)
	}

	offerHash := OfferHash("computrabajo", "Developer Go", "Buscamos desarrollador Go con SQL")
	outcomes, err := motor.EvaluateOffers(ctx, []Offer{{
		ID:          "job-2",
		Portal:      "computrabajo",
		Title:       "Developer Go",
		Description: "Buscamos desarrollador Go con SQL",
		GuildIDs:    []int64{1},
	}})
	if err != nil {
		t.Fatalf("EvaluateOffers() = %v", err)
	}
	o := outcomes[0]
	if o.Calls != 3 {
		t.Errorf("outcome.Calls = %d, want 3 (inicial + 2 mitades)", o.Calls)
	}
	if fake.callCount() != 3 {
		t.Errorf("provider calls = %d, want 3 (inicial + 2 mitades)", fake.callCount())
	}
	scA, err := s.GetEvalScore(ctx, offerHash, "hash-a", "1")
	if err != nil || scA == nil || scA.Score != 4 {
		t.Errorf("GetEvalScore(cv-a) = %v, %v, want score 4", scA, err)
	}
	scB, err := s.GetEvalScore(ctx, offerHash, "hash-b", "1")
	if err != nil || scB == nil || scB.Score != 2 {
		t.Errorf("GetEvalScore(cv-b) = %v, %v, want score 2", scB, err)
	}
	if notifier.count() != 1 {
		t.Errorf("notifier calls = %d, want 1 (solo cv-a alcanza min_match 4)", notifier.count())
	}
	if len(o.Results) != 2 {
		t.Fatalf("resultados = %d, want 2", len(o.Results))
	}
	alerted := map[string]bool{}
	for _, r := range o.Results {
		alerted[r.CVID] = r.Alerted
	}
	if !alerted["cv-a"] {
		t.Errorf("cv-a debe estar alertado (score 4 >= min_match 4)")
	}
	if alerted["cv-b"] {
		t.Errorf("cv-b no debe alertarse (score 2 < min_match 4)")
	}

	// Oferta repetida: la caché impide una nueva llamada a la IA.
	outcomes2, err := motor.EvaluateOffers(ctx, []Offer{{
		ID:          "job-2",
		Portal:      "computrabajo",
		Title:       "Developer Go",
		Description: "Buscamos desarrollador Go con SQL",
		GuildIDs:    []int64{1},
	}})
	if err != nil {
		t.Fatalf("EvaluateOffers() repetido = %v", err)
	}
	if fake.callCount() != 3 {
		t.Errorf("provider calls tras repetir = %d, want 3 (sin nueva llamada a la IA)", fake.callCount())
	}
	if len(outcomes2[0].Results) != 2 {
		t.Errorf("resultados repetidos = %d, want 2", len(outcomes2[0].Results))
	}
	for _, r := range outcomes2[0].Results {
		if !r.Cached {
			t.Errorf("resultado cv=%s debe venir de caché", r.CVID)
		}
	}
	if notifier.count() != 1 {
		t.Errorf("notifier calls tras repetir = %d, want 1 (sin nueva alerta duplicada)", notifier.count())
	}
	sent, _ := s.DailyOffers(ctx, 1, store.SantiagoDay(time.Now()))
	if sent != 1 {
		t.Errorf("DailyOffers tras repetir = %d, want 1 (la caché no consume cupo)", sent)
	}
}

func TestEvalValidationFailsAfterSplit(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newEvalStore(t)
	defer cleanup()

	seedGuild(t, s, 1, 10,
		cvSpec{userID: 3001, cvID: "cv-x", cvHash: "hash-x",
			profileLine: "rol:developer|exp:3a|nivel:semi|skills:go|idiomas:es|ubic:remoto|busca:tiempo completo",
			keywords:    cvKeywords([]string{"developer"}, []string{"go"}), minMatch: 4},
		cvSpec{userID: 3002, cvID: "cv-y", cvHash: "hash-y",
			profileLine: "rol:developer|exp:3a|nivel:semi|skills:go|idiomas:es|ubic:remoto|busca:tiempo completo",
			keywords:    cvKeywords([]string{"developer"}, []string{"go"}), minMatch: 4},
	)

	// Todas las respuestas son inválidas: inicial -> división -> mitades invalidas -> ErrBadOutput.
	fake := &fakeProvider{responses: []string{`no es json`, `no es json`, `no es json`}}
	motor, err := NewMotor(Options{Store: s, LLM: fake})
	if err != nil {
		t.Fatalf("NewMotor() = %v", err)
	}

	outcomes, err := motor.EvaluateOffers(ctx, []Offer{{
		ID:          "job-3",
		Portal:      "linkedin",
		Title:       "Developer Go",
		Description: "Buscamos desarrollador Go",
		GuildIDs:    []int64{1},
	}})
	if err != nil {
		t.Fatalf("EvaluateOffers() = %v (error esperado solo en outcome.Err)", err)
	}
	o := outcomes[0]
	if !errors.Is(o.Err, llm.ErrBadOutput) {
		t.Errorf("outcome.Err = %v, want ErrBadOutput", o.Err)
	}
	if fake.callCount() != 3 {
		t.Errorf("provider calls = %d, want 3 (inicial + 2 mitades)", fake.callCount())
	}
	sc, _ := s.GetEvalScore(ctx, OfferHash("linkedin", "Developer Go", "Buscamos desarrollador Go"), "hash-x", "1")
	if sc != nil {
		t.Errorf("no se debe guardar puntaje tras validación fallida: score=%v", sc)
	}
}

func TestEvalOutOfRangeScoreIsRejected(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newEvalStore(t)
	defer cleanup()

	seedGuild(t, s, 1, 10,
		cvSpec{userID: 4001, cvID: "cv-p", cvHash: "hash-p",
			profileLine: "rol:developer|exp:3a|nivel:semi|skills:go|idiomas:es|ubic:remoto|busca:tiempo completo",
			keywords:    cvKeywords([]string{"developer"}, []string{"go"}), minMatch: 4},
	)

	// s=6 está fuera de 1..5: con un solo CV no hay división posible -> error inmediato.
	fake := &fakeProvider{responses: []string{`[{"i":1,"s":6}]`}}
	motor, err := NewMotor(Options{Store: s, LLM: fake})
	if err != nil {
		t.Fatalf("NewMotor() = %v", err)
	}

	outcomes, err := motor.EvaluateOffers(ctx, []Offer{{
		ID:          "job-4",
		Portal:      "linkedin",
		Title:       "Developer Go",
		Description: "Buscamos desarrollador Go",
		GuildIDs:    []int64{1},
	}})
	if err != nil {
		t.Fatalf("EvaluateOffers() = %v", err)
	}
	o := outcomes[0]
	if !errors.Is(o.Err, llm.ErrBadOutput) {
		t.Errorf("outcome.Err = %v, want ErrBadOutput", o.Err)
	}
	if fake.callCount() != 1 {
		t.Errorf("provider calls = %d, want 1 (sin división con un solo CV)", fake.callCount())
	}
}

func TestEvalCacheKeyIncludesPromptVersion(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newEvalStore(t)
	defer cleanup()

	seedGuild(t, s, 1, 10,
		cvSpec{userID: 5001, cvID: "cv-v", cvHash: "hash-v",
			profileLine: "rol:qa|exp:3a|nivel:semi|skills:tester|idiomas:es|ubic:remoto|busca:tiempo completo",
			keywords:    cvKeywords([]string{"qa"}, []string{"tester"}), minMatch: 4},
	)

	fake := &fakeProvider{responses: []string{`[{"i":1,"s":3}]`, `[{"i":1,"s":4}]`}}
	motorV1, err := NewMotor(Options{Store: s, LLM: fake, PromptVersion: "1"})
	if err != nil {
		t.Fatalf("NewMotor(v1) = %v", err)
	}
	motorV2, err := NewMotor(Options{Store: s, LLM: fake, PromptVersion: "2"})
	if err != nil {
		t.Fatalf("NewMotor(v2) = %v", err)
	}

	offerHash := OfferHash("getonbrd", "QA Engineer", "Buscamos tester")
	if _, err := motorV1.EvaluateOffers(ctx, []Offer{{
		ID: "job-5", Portal: "getonbrd", Title: "QA Engineer", Description: "Buscamos tester", GuildIDs: []int64{1},
	}}); err != nil {
		t.Fatalf("EvaluateOffers(v1) = %v", err)
	}
	if fake.callCount() != 1 {
		t.Errorf("provider calls v1 = %d, want 1", fake.callCount())
	}
	// Misma oferta, misma versión: caché, sin llamada nueva.
	if _, err := motorV1.EvaluateOffers(ctx, []Offer{{
		ID: "job-5", Portal: "getonbrd", Title: "QA Engineer", Description: "Buscamos tester", GuildIDs: []int64{1},
	}}); err != nil {
		t.Fatalf("EvaluateOffers(v1 repetido) = %v", err)
	}
	if fake.callCount() != 1 {
		t.Errorf("provider calls tras repetir v1 = %d, want 1", fake.callCount())
	}
	// Otra versión: falla la caché y se vuelve a llamar a la IA.
	if _, err := motorV2.EvaluateOffers(ctx, []Offer{{
		ID: "job-5", Portal: "getonbrd", Title: "QA Engineer", Description: "Buscamos tester", GuildIDs: []int64{1},
	}}); err != nil {
		t.Fatalf("EvaluateOffers(v2) = %v", err)
	}
	if fake.callCount() != 2 {
		t.Errorf("provider calls tras cambiar versión = %d, want 2", fake.callCount())
	}
	sc, err := s.GetEvalScore(ctx, offerHash, "hash-v", "2")
	if err != nil || sc == nil || sc.Score != 4 {
		t.Errorf("GetEvalScore(version 2) = %v, %v, want score 4", sc, err)
	}
}

func TestEvalProfilesDeterministicOrder(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newEvalStore(t)
	defer cleanup()

	seedGuild(t, s, 1, 10,
		cvSpec{userID: 6001, cvID: "cv-z", cvHash: "hash-z",
			profileLine: "rol:developer|exp:1a|nivel:junior|skills:go|idiomas:es|ubic:remoto|busca:tiempo completo (cv-z)",
			keywords:    cvKeywords([]string{"developer"}, []string{"go"}), minMatch: 4},
		cvSpec{userID: 6002, cvID: "cv-a", cvHash: "hash-a",
			profileLine: "rol:developer|exp:1a|nivel:junior|skills:go|idiomas:es|ubic:remoto|busca:tiempo completo (cv-a)",
			keywords:    cvKeywords([]string{"developer"}, []string{"go"}), minMatch: 4},
		cvSpec{userID: 6003, cvID: "cv-m", cvHash: "hash-m",
			profileLine: "rol:developer|exp:1a|nivel:junior|skills:go|idiomas:es|ubic:remoto|busca:tiempo completo (cv-m)",
			keywords:    cvKeywords([]string{"developer"}, []string{"go"}), minMatch: 4},
	)

	fake := &fakeProvider{responses: []string{`[{"i":1,"s":1},{"i":2,"s":2},{"i":3,"s":3}]`}}
	motor, err := NewMotor(Options{Store: s, LLM: fake})
	if err != nil {
		t.Fatalf("NewMotor() = %v", err)
	}

	offer := Offer{ID: "job-6", Portal: "trabajando.com", Title: "Senior Go Developer",
		Description: "Buscamos desarrollador", GuildIDs: []int64{1}}
	offerHash := OfferHash(offer.Portal, offer.Title, offer.Description)
	if _, err := motor.EvaluateOffers(ctx, []Offer{offer}); err != nil {
		t.Fatalf("EvaluateOffers() = %v", err)
	}
	if fake.callCount() != 1 {
		t.Errorf("provider calls = %d, want 1", fake.callCount())
	}
	req := fake.lastRequest()
	lines := strings.Split(req.User, "\n")
	// ids locales: cv-a=1, cv-m=2, cv-z=3 (orden determinista por cv_id).
	if len(lines) < 4 {
		t.Fatalf("prompt demasiado corto: %q", req.User)
	}
	if !strings.HasPrefix(lines[1], "1|") || !strings.Contains(lines[1], "(cv-a)") {
		t.Errorf("primera línea de perfiles debe ser cv-a (id 1): %q", lines[1])
	}
	if !strings.HasPrefix(lines[2], "2|") || !strings.Contains(lines[2], "(cv-m)") {
		t.Errorf("segunda línea de perfiles debe ser cv-m (id 2): %q", lines[2])
	}
	if !strings.HasPrefix(lines[3], "3|") || !strings.Contains(lines[3], "(cv-z)") {
		t.Errorf("tercera línea de perfiles debe ser cv-z (id 3): %q", lines[3])
	}
	// Los puntajes se atreven por cv_id, no por el orden de inserción.
	scZ, _ := s.GetEvalScore(ctx, offerHash, "hash-z", "1")
	scA, _ := s.GetEvalScore(ctx, offerHash, "hash-a", "1")
	scM, _ := s.GetEvalScore(ctx, offerHash, "hash-m", "1")
	if scZ == nil || scZ.Score != 3 {
		t.Errorf("cv-z (id 3) score = %v, want 3", scZ)
	}
	if scA == nil || scA.Score != 1 {
		t.Errorf("cv-a (id 1) score = %v, want 1", scA)
	}
	if scM == nil || scM.Score != 2 {
		t.Errorf("cv-m (id 2) score = %v, want 2", scM)
	}
}

func TestEvalDailyCapPriorityByHits(t *testing.T) {
	run := func(t *testing.T, order []string) {
		t.Helper()
		ctx := context.Background()
		s, cleanup := newEvalStore(t)
		defer cleanup()

		// Tope: 1 oferta enviada a la IA por día.
		seedGuild(t, s, 1, 1,
			cvSpec{userID: 7001, cvID: "cv-c", cvHash: "hash-c",
				profileLine: "rol:developer|exp:4a|nivel:senior|skills:go,developer,python,java,ruby|idiomas:es|ubic:remoto|busca:tiempo completo",
				keywords:    cvKeywords(nil, []string{"go", "developer", "python", "java", "ruby"}), minMatch: 4},
		)

		fake := &fakeProvider{responses: []string{`[{"i":1,"s":5}]`}}
		notifier := &fakeNotifier{}
		motor, err := NewMotor(Options{Store: s, LLM: fake, Notifier: notifier})
		if err != nil {
			t.Fatalf("NewMotor() = %v", err)
		}

		offerA := Offer{ID: "offer-a", Portal: "linkedin", Title: "Go Developer Python Java Ruby",
			Description: "Se necesita desarrollador senior con go y ruby", GuildIDs: []int64{1}} // 5 hits
		offerB := Offer{ID: "offer-b", Portal: "linkedin", Title: "Go", Description: "Developer",
			GuildIDs: []int64{1}} // 2 hits

		var ordered []Offer
		for _, id := range order {
			if id == "a" {
				ordered = append(ordered, offerA)
			} else {
				ordered = append(ordered, offerB)
			}
		}
		outcomes, err := motor.EvaluateOffers(ctx, ordered)
		if err != nil {
			t.Fatalf("EvaluateOffers() = %v", err)
		}
		if fake.callCount() != 1 {
			t.Errorf("orden %v: provider calls = %d, want 1 (tope diario)", order, fake.callCount())
		}
		if len(outcomes) != 2 {
			t.Fatalf("outcomes = %d, want 2", len(outcomes))
		}
		first := outcomes[0]
		second := outcomes[1]
		if len(first.Results) != 1 || first.Results[0].Score != 5 {
			t.Errorf("orden %v: primera oferta debe evaluarse; results=%v", order, first.Results)
		}
		if len(second.Results) != 0 {
			t.Errorf("orden %v: segunda oferta debe omitirse por tope; results=%v", order, second.Results)
		}
		sent, _ := s.DailyOffers(ctx, 1, store.SantiagoDay(time.Now()))
		if sent != 1 {
			t.Errorf("orden %v: DailyOffers = %d, want 1", order, sent)
		}
	}

	t.Run("mayor hits primero", func(t *testing.T) { run(t, []string{"a", "b"}) })
	t.Run("menor hits primero", func(t *testing.T) { run(t, []string{"b", "a"}) })
}

func TestEvalBYOKScopesAreSeparate(t *testing.T) {
	ctx := context.Background()
	s, cleanup := newEvalStore(t)
	defer cleanup()

	seedGuild(t, s, 1, 10,
		cvSpec{userID: 8001, cvID: "cv-hosted", cvHash: "hash-hosted",
			profileLine: "rol:developer|exp:3a|nivel:semi|skills:go|idiomas:es|ubic:remoto|busca:tiempo completo",
			keywords:    cvKeywords([]string{"developer"}, []string{"go"}), minMatch: 4},
	)
	seedGuild(t, s, 2, 10,
		cvSpec{userID: 8002, cvID: "cv-byok", cvHash: "hash-byok",
			profileLine: "rol:developer|exp:3a|nivel:semi|skills:go|idiomas:es|ubic:remoto|busca:tiempo completo",
			keywords:    cvKeywords([]string{"developer"}, []string{"go"}), minMatch: 4},
	)
	if err := s.SaveBYOKKey(ctx, store.BYOKKey{
		DiscordUserID: 8002,
		Provider:      store.BYOKProviderGemini,
		Model:         "gemini-x",
		SupportsPDF:   false,
		KeyEnc:        []byte{1, 2, 3},
		Nonce:         []byte{4, 5, 6},
		CreatedAt:     time.Now(),
	}); err != nil {
		t.Fatalf("SaveBYOKKey() = %v", err)
	}

	fake := &fakeProvider{responses: []string{`[{"i":1,"s":4}]`, `[{"i":1,"s":2}]`}}
	byOK := func(userID int64) llm.Provider {
		if userID == 8002 {
			return fake
		}
		return nil
	}
	motor, err := NewMotor(Options{Store: s, LLM: fake, BYOK: byOK})
	if err != nil {
		t.Fatalf("NewMotor() = %v", err)
	}

	offerHash := OfferHash("laborum", "Developer", "Buscamos desarrollador")
	outcomes, err := motor.EvaluateOffers(ctx, []Offer{{
		ID:          "job-7",
		Portal:      "laborum",
		Title:       "Developer",
		Description: "Buscamos desarrollador",
		GuildIDs:    []int64{1, 2},
	}})
	if err != nil {
		t.Fatalf("EvaluateOffers() = %v", err)
	}
	o := outcomes[0]
	if o.Calls != 2 {
		t.Errorf("outcome.Calls = %d, want 2 (un lote hosted + un lote byok)", o.Calls)
	}
	if fake.callCount() != 2 {
		t.Errorf("provider calls = %d, want 2 (un lote hosted + un scope byok separado)", fake.callCount())
	}
	scHosted, _ := s.GetEvalScore(ctx, offerHash, "hash-hosted", "1")
	scByok, _ := s.GetEvalScore(ctx, offerHash, "hash-byok", "1")
	if scHosted == nil || scHosted.Score != 4 {
		t.Errorf("hosted score = %v, want 4", scHosted)
	}
	if scByok == nil || scByok.Score != 2 {
		t.Errorf("byok score = %v, want 2", scByok)
	}
}

func mathAbs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// Compile-time check that fakeProvider implements llm.Provider.
var _ llm.Provider = (*fakeProvider)(nil)

func TestEvalOfferHashIsDeterministic(t *testing.T) {
	h1 := OfferHash("linkedin", "Go Dev", "desc")
	h2 := OfferHash("linkedin", "Go Dev", "desc")
	h3 := OfferHash("linkedin", "go dev", "DESC   ")
	if h1 != h2 {
		t.Errorf("OfferHash debe ser determinista")
	}
	if h1 != h3 {
		t.Errorf("OfferHash debe ignorar mayúsculas y espacios (normalización)")
	}
	if h1 == OfferHash("computrabajo", "Go Dev", "desc") {
		t.Errorf("OfferHash debe diferenciar el portal")
	}
}
