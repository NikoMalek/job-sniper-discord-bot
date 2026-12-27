// Package eval implementa el motor de evaluación de CV contra ofertas
// (Parte 5: lotes, caché, validación).
package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/keywords"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/llm"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

const (
	defaultBatchSize     = 30 // máximo de CVs por llamada a la IA (Parte 5.3)
	defaultMaxDesc       = 3000
	defaultPromptVersion = "1"
	defaultUsageKind     = "eval"

	hostedScope = "hosted"
	byokPrefix  = "byok:"
)

// CVResult es el resultado de un CV en una oferta para un servidor.
type CVResult struct {
	GuildID int64
	CVID    string
	Score   int
	Cached  bool
	Alerted bool
}

type skipReason struct {
	GuildID int64
	CVID    string
	Reason  string
}

// OfferOutcome es el resultado de evaluar una oferta.
type OfferOutcome struct {
	ID        string
	OfferHash string
	Calls     int
	Results   []CVResult
	Skipped   []skipReason
	Err       error
}

// Notifier entrega una alerta de IA. La implementación real se suma en la
// Parte 8; hasta entonces se usa NoopNotifier o un fake en pruebas.
type Notifier interface {
	Notify(ctx context.Context, guildID, userID int64, cvID string, offer Offer, score int) error
}

// EvalStore es el subconjunto de store.Store que necesita el motor.
type EvalStore interface {
	GetGuildPlan(ctx context.Context, guildID int64) (*store.GuildPlan, error)
	ListGuildCVs(ctx context.Context, guildID int64, activeOnly bool) ([]store.GuildCV, error)
	GetEvalScore(ctx context.Context, offerHash, cvHash, promptVersion string) (*store.EvalScore, error)
	SaveEvalScore(ctx context.Context, offerHash, cvHash, promptVersion string, score int, model string) error
	MarkAlertSent(ctx context.Context, guildID int64, cvID, offerHash string, score int) (bool, error)
	WasAlertSent(ctx context.Context, guildID int64, cvID, offerHash string) (bool, error)
	DailyOffers(ctx context.Context, guildID int64, day string) (int, error)
	IncrementDailyOffers(ctx context.Context, guildID int64, day string) (int, error)
	RecordUsage(ctx context.Context, entry store.UsageEntry) error
	MonthlyCostByGuild(ctx context.Context, guildID int64, month string) (float64, error)
	GetBYOKKey(ctx context.Context, discordUserID int64) (*store.BYOKKey, error)
}

var _ EvalStore = (*store.Store)(nil)

// Options configura el motor de evaluación.
type Options struct {
	Store         EvalStore
	LLM           llm.Provider                                          // cadena hosteada (LLM_CHAIN)
	BYOK          func(userID int64) llm.Provider                       // nil: los CVs BYOK se saltan hasta la Parte 7
	Notifier      Notifier                                              // nil: igual que NoopNotifier
	PriceFunc     func(tokensIn, tokensCachedIn, tokensOut int) float64 // USD; nil => costo 0
	PromptVersion string
	BatchSize     int
	MaxDesc       int
	Now           func() time.Time
	Logger        *slog.Logger
	UsageKind     string
}

// NoopNotifier es un Notifier que no entrega nada (Parte 8 lo reemplaza).
type noopNotifier struct{}

func (noopNotifier) Notify(context.Context, int64, int64, string, Offer, int) error {
	return nil
}

// NoopNotifier devuelve un Notifier sin efecto.
func NoopNotifier() Notifier { return noopNotifier{} }

// perfil es una fila del bloque PERFILES del prompt del Anexo B.2.
type profile struct {
	localID     int
	cvID        string
	cvHash      string
	profileLine string
}

type cvEntry struct {
	cv    store.GuildCV
	scope string
}

type scopeBucket struct {
	scope      string
	cvs        []cvEntry
	guildsByCV map[string][]int64 // cv_id -> servidores donde es candidato
}

type Motor struct {
	store         EvalStore
	llm           llm.Provider
	byOK          func(int64) llm.Provider
	notifier      Notifier
	priceFunc     func(int, int, int) float64
	promptVersion string
	batchSize     int
	maxDesc       int
	now           func() time.Time
	log           *slog.Logger
	usageKind     string
}

func NewMotor(opts Options) (*Motor, error) {
	if opts.Store == nil {
		return nil, errors.New("eval: store is required")
	}
	if opts.LLM == nil {
		return nil, errors.New("eval: LLM provider is required")
	}
	m := &Motor{
		store:         opts.Store,
		llm:           opts.LLM,
		byOK:          opts.BYOK,
		notifier:      opts.Notifier,
		priceFunc:     opts.PriceFunc,
		promptVersion: strings.TrimSpace(opts.PromptVersion),
		batchSize:     opts.BatchSize,
		maxDesc:       opts.MaxDesc,
		now:           opts.Now,
		log:           opts.Logger,
		usageKind:     opts.UsageKind,
	}
	if m.notifier == nil {
		m.notifier = NoopNotifier()
	}
	if m.promptVersion == "" {
		m.promptVersion = defaultPromptVersion
	}
	if m.batchSize <= 0 {
		m.batchSize = defaultBatchSize
	}
	if m.maxDesc <= 0 {
		m.maxDesc = defaultMaxDesc
	}
	if m.now == nil {
		m.now = time.Now
	}
	if m.log == nil {
		m.log = slog.Default()
	}
	if m.usageKind == "" {
		m.usageKind = defaultUsageKind
	}
	return m, nil
}

// EvaluateOffers evalúa una lista de ofertas en el orden dado. El llamador
// debe ordenarlas por hits de keywords (desc) para respetar el tope diario
// con prioridad (Parte 5.4). Devuelve un outcome por oferta (incluso las
// omitidas o fallidas); los errores por oferta viven en OfferOutcome.Err.
func (m *Motor) EvaluateOffers(ctx context.Context, offers []Offer) ([]OfferOutcome, error) {
	outcomes := make([]OfferOutcome, 0, len(offers))
	for _, offer := range offers {
		if err := ctx.Err(); err != nil {
			return outcomes, fmt.Errorf("eval: ciclo cancelado: %w", err)
		}
		outcomes = append(outcomes, m.evaluateOffer(ctx, offer))
	}
	return outcomes, nil
}

func (m *Motor) evaluateOffer(ctx context.Context, offer Offer) OfferOutcome {
	outcome := OfferOutcome{
		ID:        offer.ID,
		OfferHash: OfferHash(offer.Portal, offer.Title, offer.Description),
	}
	cleanDesc := CleanDescription(offer.Description, m.maxDesc)
	now := m.now()
	day := store.SantiagoDay(now)
	month := now.In(store.SantiagoLocation()).Format("2006-01")

	// 1. Servidores participantes: plan AI, cupo diario y presupuesto no
	//    agotado.
	type guildInfo struct {
		guildID int64
		cvs     []cvEntry
	}
	guilds := make([]*guildInfo, 0)
	seen := make(map[int64]bool)
	ids := make([]int64, 0, len(offer.GuildIDs))
	for _, gid := range offer.GuildIDs {
		if !seen[gid] {
			seen[gid] = true
			ids = append(ids, gid)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	minMatch := make(map[string]int) // "guildID|cvID" -> puntaje mínimo del usuario
	type cachedScore struct {
		guildID int64
		cv      store.GuildCV
		score   int
	}
	var cachedList []cachedScore

	for _, gid := range ids {
		plan, err := m.store.GetGuildPlan(ctx, gid)
		if err != nil {
			m.log.Warn("eval: no se pudo leer el plan del servidor", "guild", gid, "error", err)
			continue
		}
		if plan == nil || plan.Mode != store.PlanModeAI {
			// Sin plan o modo keywords_only: la oferta sale solo por keywords.
			continue
		}
		if plan.MaxOffersDay > 0 {
			sent, err := m.store.DailyOffers(ctx, gid, day)
			if err != nil {
				m.log.Warn("eval: no se pudo leer el contador diario", "guild", gid, "error", err)
				continue
			}
			if sent >= plan.MaxOffersDay {
				continue // tope diario agotado
			}
		}
		if plan.MonthlyBudgetUSD > 0 {
			cost, err := m.store.MonthlyCostByGuild(ctx, gid, month)
			if err != nil {
				m.log.Warn("eval: no se pudo leer el consumo mensual", "guild", gid, "error", err)
				continue
			}
			if cost >= plan.MonthlyBudgetUSD {
				continue // presupuesto mensual agotado
			}
		}

		cvs, err := m.store.ListGuildCVs(ctx, gid, true)
		if err != nil {
			m.log.Warn("eval: no se pudieron leer los CVs del servidor", "guild", gid, "error", err)
			continue
		}
		info := &guildInfo{guildID: gid}
		for _, cv := range cvs {
			minMatch[guildKey(gid, cv.CVID)] = cv.MinMatch
			if cv.ProfileLine == "" {
				continue
			}
			kw, perr := keywords.ParseKeywords(cv.KeywordsJSON)
			if perr != nil {
				m.log.Warn("eval: CV con keywords inválidas, se omite", "guild", gid, "cv", cv.CVID, "error", perr)
				continue
			}
			matcher := keywords.NewMatcher([]keywords.Keywords{kw})
			if !matcher.Match(offer.Title, cleanDesc).Pass {
				continue // el CV no pasa el filtro de keywords de esta oferta
			}
			cached, gerr := m.store.GetEvalScore(ctx, outcome.OfferHash, cv.CVHash, m.promptVersion)
			if gerr != nil {
				m.log.Warn("eval: no se pudo leer la caché de puntajes", "guild", gid, "cv", cv.CVID, "error", gerr)
				continue
			}
			if cached != nil {
				// Puntaje en caché: no hay llamada a la IA ni consumo de cupo.
				cachedList = append(cachedList, cachedScore{guildID: gid, cv: cv, score: cached.Score})
				continue
			}
			scope := hostedScope
			if bkey, berr := m.store.GetBYOKKey(ctx, cv.DiscordUserID); berr == nil && bkey != nil {
				scope = byokPrefix + strconv.FormatInt(cv.DiscordUserID, 10)
			}
			info.cvs = append(info.cvs, cvEntry{cv: cv, scope: scope})
		}
		if len(info.cvs) > 0 {
			guilds = append(guilds, info)
		}
	}

	// 2. Agrupar por scope (hosted o byok:<user_id>), dedup de hosted por cv_id.
	buckets := make(map[string]*scopeBucket)
	addBucket := func(scope string) *scopeBucket {
		b, ok := buckets[scope]
		if !ok {
			b = &scopeBucket{scope: scope, guildsByCV: make(map[string][]int64)}
			buckets[scope] = b
		}
		return b
	}
	hosted := addBucket(hostedScope)
	hostedCVs := make(map[string]struct{})
	for _, info := range guilds {
		for _, entry := range info.cvs {
			if entry.scope == hostedScope {
				if _, dup := hostedCVs[entry.cv.CVID]; dup {
					// Un CV en varios servidores se evalúa una vez.
					hosted.guildsByCV[entry.cv.CVID] = append(hosted.guildsByCV[entry.cv.CVID], info.guildID)
					continue
				}
				hostedCVs[entry.cv.CVID] = struct{}{}
				hosted.cvs = append(hosted.cvs, entry)
				hosted.guildsByCV[entry.cv.CVID] = []int64{info.guildID}
			} else {
				b := addBucket(entry.scope)
				b.cvs = append(b.cvs, entry)
				b.guildsByCV[entry.cv.CVID] = append(b.guildsByCV[entry.cv.CVID], info.guildID)
			}
		}
	}

	// Orden determinista: hosted primero, luego los scopes byok ordenados;
	// dentro de cada scope, cvs ordenados por cv_id.
	sort.Slice(hosted.cvs, func(i, j int) bool { return hosted.cvs[i].cv.CVID < hosted.cvs[j].cv.CVID })
	ordered := make([]string, 0, len(buckets))
	if len(hosted.cvs) > 0 {
		ordered = append(ordered, hostedScope)
	}
	byokScopes := make([]string, 0, len(buckets))
	for scope := range buckets {
		if scope != hostedScope {
			byokScopes = append(byokScopes, scope)
		}
	}
	sort.Strings(byokScopes)
	ordered = append(ordered, byokScopes...)

	// 3. recordScore guarda el puntaje, dispara la alerta si corresponde.
	recordScore := func(gid int64, cv store.GuildCV, score int, cached bool) {
		outcome.Results = append(outcome.Results, CVResult{
			GuildID: gid, CVID: cv.CVID, Score: score, Cached: cached,
		})
		idx := len(outcome.Results) - 1
		mm := minMatch[guildKey(gid, cv.CVID)]
		if score < mm {
			return
		}
		sent, err := m.store.WasAlertSent(ctx, gid, cv.CVID, outcome.OfferHash)
		if err != nil {
			m.log.Warn("eval: no se pudo verificar la alerta previa", "guild", gid, "cv", cv.CVID, "error", err)
			return
		}
		if sent {
			return
		}
		var notifyErr error
		if m.notifier != nil {
			notifyErr = m.notifier.Notify(ctx, gid, cv.DiscordUserID, cv.CVID, offer, score)
		}
		if notifyErr != nil {
			m.log.Warn("eval: no se pudo enviar la alerta de IA", "guild", gid, "cv", cv.CVID, "error", notifyErr)
			return
		}
		if marked, merr := m.store.MarkAlertSent(ctx, gid, cv.CVID, outcome.OfferHash, score); merr == nil && marked {
			outcome.Results[idx].Alerted = true
		}
	}

	billed := make(map[int64]bool) // servidores ya contados en daily_counters de esta oferta

	// 4. Lotes de a lo más batchSize CVs por llamada a la IA.
	for _, scope := range ordered {
		bucket := buckets[scope]
		provider := m.llm
		if strings.HasPrefix(scope, byokPrefix) {
			if m.byOK == nil {
				m.log.Debug("eval: scope BYOK sin proveedor configurado, se omite", "scope", scope)
				continue
			}
			userID, perr := strconv.ParseInt(strings.TrimPrefix(scope, byokPrefix), 10, 64)
			if perr != nil {
				m.log.Warn("eval: scope BYOK inválido", "scope", scope, "error", perr)
				continue
			}
			provider = m.byOK(userID)
			if provider == nil {
				continue
			}
		}

		for i := 0; i < len(bucket.cvs); i += m.batchSize {
			batch := bucket.cvs[i:min(i+m.batchSize, len(bucket.cvs))]
			sort.Slice(batch, func(a, b int) bool { return batch[a].cv.CVID < batch[b].cv.CVID })

			profiles := make([]profile, 0, len(batch))
			for index, entry := range batch {
				profiles = append(profiles, profile{
					localID:     index + 1,
					cvID:        entry.cv.CVID,
					cvHash:      entry.cv.CVHash,
					profileLine: entry.cv.ProfileLine,
				})
			}

			result := m.llmComplete(ctx, provider, profiles, offer.Title, cleanDesc, false)
			outcome.Calls += result.calls
			if result.err != nil {
				for _, entry := range batch {
					for _, gid := range bucket.guildsByCV[entry.cv.CVID] {
						outcome.Skipped = append(outcome.Skipped, skipReason{
							GuildID: gid, CVID: entry.cv.CVID, Reason: result.err.Error(),
						})
					}
				}
				outcome.Err = errors.Join(outcome.Err, fmt.Errorf("lote de %d CVs: %w", len(batch), result.err))
				continue
			}

			// Contador diario: una vez por servidor y oferta enviada a la IA.
			guildCVs := make(map[int64]int)
			for _, entry := range batch {
				for _, gid := range bucket.guildsByCV[entry.cv.CVID] {
					guildCVs[gid]++
				}
			}
			for gid := range guildCVs {
				if !billed[gid] {
					if _, err := m.store.IncrementDailyOffers(ctx, gid, day); err != nil {
						m.log.Warn("eval: no se pudo incrementar el contador diario", "guild", gid, "error", err)
					}
					billed[gid] = true
				}
			}

			// Atribución de costo por servidor (Parte 5.8): parte fija de la
			// oferta en partes iguales; los perfiles a cada servidor.
			totalCost := 0.0
			if m.priceFunc != nil {
				totalCost = m.priceFunc(result.tokensIn, 0, result.tokensOut)
			}
			userFixed := "PERFILES\nOFERTA\ntitulo: " + offer.Title + "\ndesc: " + cleanDesc + "\n"
			fixedTokens := tokenEst(evalSystemPrompt) + tokenEst(userFixed)
			profileTokens := 0
			for _, p := range profiles {
				profileTokens += tokenEst(p.profileLine) + 3 // "id|\n"
			}
			shares := attributeCost(result.tokensIn, result.tokensOut, totalCost,
				fixedTokens, profileTokens, guildCVs)
			for gid, share := range shares {
				if err := m.store.RecordUsage(ctx, store.UsageEntry{
					TS:             now,
					Kind:           m.usageKind,
					Provider:       provider.Name(),
					Model:          result.model,
					GuildID:        &gid,
					TokensIn:       share.tokensIn,
					TokensCachedIn: 0,
					TokensOut:      share.tokensOut,
					CostUSD:        share.cost,
					OK:             true,
					LatencyMS:      0,
				}); err != nil {
					m.log.Warn("eval: no se pudo registrar el uso", "guild", gid, "error", err)
				}
			}

			// 5. Puntajes: caché y alertas por servidor.
			for _, entry := range batch {
				score, ok := result.scores[entry.cv.CVID]
				if !ok {
					for _, gid := range bucket.guildsByCV[entry.cv.CVID] {
						outcome.Skipped = append(outcome.Skipped, skipReason{
							GuildID: gid, CVID: entry.cv.CVID, Reason: "puntaje sin respuesta",
						})
					}
					continue
				}
				if err := m.store.SaveEvalScore(ctx, outcome.OfferHash, entry.cv.CVHash,
					m.promptVersion, score, result.model); err != nil {
					m.log.Warn("eval: no se pudo guardar el puntaje", "cv", entry.cv.CVID, "error", err)
					continue
				}
				for _, gid := range bucket.guildsByCV[entry.cv.CVID] {
					recordScore(gid, entry.cv, score, false)
				}
			}
		}
	}

	// 6. Puntajes en caché: no hay llamada a la IA ni consumo de cupo, pero
	//    sí se evalúa la alerta (el min_match es por servidor).
	for _, c := range cachedList {
		recordScore(c.guildID, c.cv, c.score, true)
	}

	return outcome
}

type batchResult struct {
	// scores clavea cada puntaje por cv_id (el id local solo tiene validez
	// dentro de una llamada, y se reinicia al dividir el lote).
	scores    map[string]int
	calls     int
	tokensIn  int
	tokensOut int
	model     string
	err       error
}

// llmComplete llama al proveedor para un lote de perfiles y valida la
// respuesta estrictamente (Parte 5.6). Ante ids faltantes o JSON inválido
// divide el lote en dos y reintenta una vez.
func (m *Motor) llmComplete(
	ctx context.Context, provider llm.Provider, profiles []profile, title, desc string, retried bool,
) batchResult {
	n := len(profiles)
	req := llm.CompleteRequest{
		System:       evalSystemPrompt,
		User:         buildUserPrompt(profiles, title, desc),
		MaxOutTokens: 12*n + 30,
		JSONMode:     true,
	}
	resp, err := provider.Complete(ctx, req)
	if err != nil {
		return batchResult{calls: 1, err: err}
	}
	positions, err := parseEvalOutput(resp.Text, n)
	if err != nil {
		if !retried && n > 1 {
			mid := n / 2
			left := m.llmComplete(ctx, provider, profiles[:mid], title, desc, true)
			right := m.llmComplete(ctx, provider, profiles[mid:], title, desc, true)
			result := batchResult{
				calls:     1 + left.calls + right.calls,
				tokensIn:  resp.TokensIn + left.tokensIn + right.tokensIn,
				tokensOut: resp.TokensOut + left.tokensOut + right.tokensOut,
				model:     resp.Model,
			}
			if left.err == nil && right.err == nil {
				merged := make(map[string]int, n)
				for k, v := range left.scores {
					merged[k] = v
				}
				for k, v := range right.scores {
					merged[k] = v
				}
				result.scores = merged
				return result
			}
			result.err = llm.ErrBadOutput
			return result
		}
		return batchResult{calls: 1, tokensIn: resp.TokensIn, tokensOut: resp.TokensOut,
			model: resp.Model, err: llm.ErrBadOutput}
	}
	scores := make(map[string]int, n)
	for position, score := range positions {
		scores[profiles[position-1].cvID] = score
	}
	return batchResult{
		scores:    scores,
		calls:     1,
		tokensIn:  resp.TokensIn,
		tokensOut: resp.TokensOut,
		model:     resp.Model,
	}
}

// evalSystemPrompt es el mensaje de sistema fijo del Anexo B.2.
const evalSystemPrompt = `Eres un evaluador de compatibilidad entre perfiles y una oferta de empleo. Puntúa CADA perfil de forma independiente del 1 al 5:
5 = el rol y los requisitos clave coinciden y el nivel encaja
4 = el rol coincide; faltan 1-2 requisitos secundarios
3 = rol afín o varias brechas
2 = pocos puntos en común
1 = sin relación
Si falta un requisito obligatorio (idioma, título, tecnología central) el máximo es 3. Si la diferencia de seniority es de 2 o más escalones, el máximo es 2.
Responde SOLO un JSON minificado con un objeto por perfil, sin texto adicional: [{"i":1,"s":4},{"i":2,"s":2}]`

func buildUserPrompt(profiles []profile, title, desc string) string {
	var b strings.Builder
	b.WriteString("PERFILES\n")
	for _, p := range profiles {
		b.WriteString(strconv.Itoa(p.localID))
		b.WriteByte('|')
		b.WriteString(p.profileLine)
		b.WriteByte('\n')
	}
	b.WriteString("OFERTA\n")
	b.WriteString("titulo: ")
	b.WriteString(title)
	b.WriteByte('\n')
	b.WriteString("desc: ")
	b.WriteString(desc)
	b.WriteByte('\n')
	return b.String()
}

// evalItem es un objeto de respuesta del Anexo B.2.
type evalItem struct {
	I int `json:"i"`
	S int `json:"s"`
}

// parseEvalOutput valida estrictamente: array JSON, exactamente los ids
// 1..n sin repetir, y s entero entre 1 y 5 (Parte 5.6).
func parseEvalOutput(text string, n int) (map[int]int, error) {
	var items []evalItem
	if err := json.Unmarshal([]byte(text), &items); err != nil {
		return nil, llm.ErrBadOutput
	}
	if len(items) != n {
		return nil, llm.ErrBadOutput
	}
	scores := make(map[int]int, n)
	seen := make(map[int]struct{}, n)
	for _, item := range items {
		if item.I < 1 || item.I > n {
			return nil, llm.ErrBadOutput
		}
		if _, dup := seen[item.I]; dup {
			return nil, llm.ErrBadOutput
		}
		if item.S < 1 || item.S > 5 {
			return nil, llm.ErrBadOutput
		}
		seen[item.I] = struct{}{}
		scores[item.I] = item.S
	}
	if len(seen) != n {
		return nil, llm.ErrBadOutput
	}
	return scores, nil
}

func guildKey(guildID int64, cvID string) string {
	return strconv.FormatInt(guildID, 10) + "|" + cvID
}

// tokenEst es una estimación aproximada de tokens (≈ 1 token por 4
// caracteres), usada solo para la atribución estimada de costo y tokens.
func tokenEst(text string) int {
	return (len([]rune(text)) + 3) / 4
}

// attributeCost reparte el costo y los tokens de una llamada entre los
// servidores participantes: la parte fija (sistema + plantilla + oferta) en
// partes iguales; los perfiles proporcional a los CVs de cada servidor.
// Los valores son estimativos (se derivan de la longitud del texto); la
// cadena ya registra el total real con guild_id nulo.
func attributeCost(
	tokensIn, tokensOut int, totalCost float64,
	fixedTokens, profileTokens int, guildCVs map[int64]int,
) map[int64]struct {
	tokensIn  int
	tokensOut int
	cost      float64
} {
	guilds := make([]int64, 0, len(guildCVs))
	for g := range guildCVs {
		guilds = append(guilds, g)
	}
	sort.Slice(guilds, func(i, j int) bool { return guilds[i] < guilds[j] })
	totalCVs := 0
	for _, n := range guildCVs {
		totalCVs += n
	}
	shares := make(map[int64]struct {
		tokensIn  int
		tokensOut int
		cost      float64
	}, len(guilds))
	totalEst := fixedTokens + profileTokens
	for _, g := range guilds {
		share := struct {
			tokensIn  int
			tokensOut int
			cost      float64
		}{}
		if totalEst > 0 {
			share.tokensIn = fixedTokens / len(guilds)
			share.cost = totalCost * float64(fixedTokens) / float64(totalEst) / float64(len(guilds))
			share.tokensIn += profileTokens * guildCVs[g] / totalCVs
			share.cost += totalCost * float64(profileTokens) / float64(totalEst) * float64(guildCVs[g]) / float64(totalCVs)
		} else {
			share.tokensIn = tokensIn / len(guilds)
			share.cost = totalCost / float64(len(guilds))
		}
		share.tokensOut = tokensOut * guildCVs[g] / totalCVs
		shares[g] = share
	}
	if totalEst > 0 {
		inAssigned, outAssigned := 0, 0
		for _, g := range guilds {
			inAssigned += shares[g].tokensIn
			outAssigned += shares[g].tokensOut
		}
		first := guilds[0]
		if inAssigned < tokensIn {
			s := shares[first]
			s.tokensIn += tokensIn - inAssigned
			shares[first] = s
		}
		if outAssigned < tokensOut {
			s := shares[first]
			s.tokensOut += tokensOut - outAssigned
			shares[first] = s
		}
	}
	return shares
}
