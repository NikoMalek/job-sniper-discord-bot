// Package profiler scores keyword lists with a deterministic Go heuristic and
// an optional LLM profile, protecting LLM quota with global term caching,
// per-guild debounce, hash/version caching, per-guild limits and staggered
// backfill with daily retries.
package profiler

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
)

const (
	// shortKeywordMaxRunes matches the matcher's base heuristic: very short
	// terms (it, ti, qa, go, ...) require context.
	shortKeywordMaxRunes = 3
	// maxSummaryRunes bounds the generated per-guild summary.
	maxSummaryRunes = 400
	// maxReasonRunes bounds each per-term explanation.
	maxReasonRunes = 160
	// maxErrorRunes bounds persisted last_error values.
	maxErrorRunes = 300
)

// TermScore is the store's per-term score shape shared by the global cache and
// per-guild profile terms.
type TermScore = store.TermScore

// genericKeywords mirrors internal/data/relevance_cues.json generic_keywords
// so the standalone Go heuristic stays aligned with the matcher defaults
// without loading catalogs on every call.
var genericKeywords = map[string]struct{}{
	"desarrollo": {}, "soporte": {}, "datos": {}, "data": {}, "calidad": {},
	"seguridad": {}, "sistema": {}, "sistemas": {}, "redes": {},
	"tecnologia": {}, "tecnologias": {}, "informacion": {}, "procesos": {},
	"gestion": {}, "proyectos": {}, "operaciones": {}, "infraestructura": {},
	"analista": {}, "ingeniero": {}, "ingeniera": {}, "engineer": {},
	"practica": {}, "titulado": {}, "titulada": {}, "egresado": {},
	"egresada": {}, "digital": {}, "innovacion": {}, "solutions": {},
	"soluciones": {}, "platform": {}, "plataforma": {}, "product": {},
	"producto": {}, "service": {}, "services": {}, "servicios": {},
	"support": {}, "quality": {}, "security": {}, "system": {}, "systems": {},
	"development": {},
}

// normalizedKeywords normalizes, deduplicates and sorts keywords. It is the
// canonical input for hashing and deterministic processing.
func normalizedKeywords(keywords []string) []string {
	seen := make(map[string]struct{}, len(keywords))
	result := make([]string, 0, len(keywords))
	for _, keyword := range keywords {
		norm := matching.Normalize(keyword)
		if norm == "" {
			continue
		}
		if _, duplicate := seen[norm]; duplicate {
			continue
		}
		seen[norm] = struct{}{}
		result = append(result, norm)
	}
	sort.Strings(result)
	return result
}

// ComputeKeywordsHash normalizes, deduplicates and sorts keywords, then
// returns the SHA-256 hex digest of the canonical list. Reordering, casing or
// duplicate entries do not change the hash.
func ComputeKeywordsHash(keywords []string) string {
	canonical := normalizedKeywords(keywords)
	sum := sha256.Sum256([]byte(strings.Join(canonical, "\n")))
	return hex.EncodeToString(sum[:])
}

// HeuristicTermScore applies the deterministic base Go heuristic used before
// any LLM profile is available. Multiword phrases are high/normal, generic
// catalog terms and very short ambiguous terms need context, and the rest are
// medium/normal. titleOnly/contextRequired/normal are editable policy lists
// loaded from internal/data/keyword_policies.json; when empty, the function
// falls back to the length-based default rules.
func HeuristicTermScore(term string, titleOnly, contextRequired, normal map[string]struct{}) TermScore {
	norm := matching.Normalize(term)
	score := TermScore{
		Term:   norm,
		Weight: store.TermWeightMedium,
		Policy: store.TermPolicyNormal,
		Reason: "palabra clave estándar",
		Source: store.TermSourceHeuristic,
	}
	if norm == "" {
		score.Weight = store.TermWeightLow
		score.Policy = store.TermPolicyContextRequired
		score.Reason = "palabra clave vacía"
		return score
	}
	if len(strings.Fields(norm)) >= 2 {
		score.Weight = store.TermWeightHigh
		score.Policy = store.TermPolicyNormal
		score.Reason = "frase específica de varias palabras"
		return score
	}
	if titleOnly != nil {
		if _, ok := titleOnly[norm]; ok {
			score.Weight = store.TermWeightLow
			score.Policy = store.TermPolicyTitleOnly
			score.Reason = "sigla ultra corta ambigua; solo tiene sentido en el título"
			return score
		}
	}
	if contextRequired != nil {
		if _, ok := contextRequired[norm]; ok {
			score.Weight = store.TermWeightLow
			score.Policy = store.TermPolicyContextRequired
			score.Reason = "término genérico requiere contexto"
			return score
		}
	}
	if normal != nil {
		if _, ok := normal[norm]; ok {
			score.Weight = store.TermWeightMedium
			score.Policy = store.TermPolicyNormal
			score.Reason = "término de rol técnico estándar"
			return score
		}
	}
	if utf8.RuneCountInString(norm) <= shortKeywordMaxRunes {
		score.Weight = store.TermWeightLow
		score.Policy = store.TermPolicyContextRequired
		score.Reason = "palabra clave muy corta requiere contexto"
		return score
	}
	if _, generic := genericKeywords[norm]; generic {
		score.Weight = store.TermWeightLow
		score.Policy = store.TermPolicyContextRequired
		score.Reason = "término genérico requiere contexto"
		return score
	}
	return score
}

// HeuristicSummary builds a short, deterministic Spanish summary for a guild's
// keyword list without calling any LLM.
func HeuristicSummary(keywords []string) string {
	canonical := normalizedKeywords(keywords)
	if len(canonical) == 0 {
		return "Sin palabras clave configuradas."
	}
	const displayLimit = 8
	displayed := canonical
	suffix := ""
	if len(displayed) > displayLimit {
		displayed = displayed[:displayLimit]
		suffix = fmt.Sprintf(" y %d más", len(canonical)-displayLimit)
	}
	return truncateRunes(
		fmt.Sprintf("Búsqueda enfocada en %s%s.", strings.Join(displayed, ", "), suffix),
		maxSummaryRunes,
	)
}

func validWeight(value string) bool {
	switch value {
	case store.TermWeightLow, store.TermWeightMedium, store.TermWeightHigh:
		return true
	default:
		return false
	}
}

func validPolicy(value string) bool {
	switch value {
	case store.TermPolicyNormal, store.TermPolicyContextRequired, store.TermPolicyTitleOnly:
		return true
	default:
		return false
	}
}

func sanitizeText(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func truncateRunes(value string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	if limit == 1 {
		return string([]rune(value)[:1])
	}
	runes := []rune(value)
	return strings.TrimSpace(string(runes[:limit-1])) + "…"
}

func sanitizeSummary(value string) string {
	return truncateRunes(sanitizeText(value), maxSummaryRunes)
}

func sanitizeReason(value string) string {
	return truncateRunes(sanitizeText(value), maxReasonRunes)
}
