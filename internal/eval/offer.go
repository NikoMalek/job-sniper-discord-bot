// Package eval implementa el motor de evaluación de CV contra ofertas
// (Parte 5: lotes, caché, validación).
//
// Flujo por oferta:
//  1. offer_hash = sha256(normalizar(portal|título|descripción)).
//  2. Por servidor: plan modo 'ai', ofertas del día por debajo del tope y
//     presupuesto no agotado; CVs activos que pasen el filtro de keywords
//     del usuario y que no tengan puntaje en eval_cache.
//  3. Los CVs se agrupan por scope: "hosted" o "byok:<user_id>" (nunca se
//     mezclan). Dentro de hosted se deduplican por cv_id y se parten en
//     lotes de a lo más 30, con ids locales 1..N ordenados por cv_id.
//  4. Una llamada a la IA por lote (máximo dos llamadas por oferta si un
//     lote supera los 30 CVs). Prompt fijo del Anexo B.2.
//  5. Validación estricta: array JSON, exactamente los ids pedidos,
//     s entero 1..5. Ante ids faltantes o JSON inválido, se divide el lote
//     en dos y se reintenta una vez; si sigue fallando, ErrBadOutput.
//  6. Se guarda eval_cache, se reparte el costo en usage_log por guild_id,
//     se incrementa daily_counters una vez por servidor y oferta enviada,
//     y se avisa por Notifier (Parte 8) solo cuando score >= min_match y
//     no hubo alerta previa para (servidor, CV, oferta).
package eval

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/matching"
)

var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

var entityReplacer = strings.NewReplacer(
	"&amp;", "&",
	"&lt;", "<",
	"&gt;", ">",
	"&quot;", "\"",
	"&#39;", "'",
	"&nbsp;", " ",
)

// Offer es una oferta candidata a evaluación por IA. GuildIDs son los
// servidores donde la oferta pasó el filtro de servidor, pasó el filtro de
// keywords de al menos un CV activo y el servidor todavía tiene cupo diario.
// El llamador debe ordenar las ofertas por hits de keywords (desc) para que,
// bajo un tope diario, se evalúen primero las más relevantes (Parte 5.4).
type Offer struct {
	ID          string
	Portal      string
	Title       string
	Description string
	Company     string
	URL         string
	GuildIDs    []int64
}

// OfferHash devuelve la llave de caché de una oferta: sha256 del texto
// normalizado "portal|título|descripción" (Parte 5.1).
func OfferHash(portal, title, description string) string {
	normalized := matching.Normalize(fmt.Sprintf("%s|%s|%s", portal, title, description))
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:])
}

// CleanDescription devuelve la descripción limpia (sin HTML ni entidades)
// y truncada a maxDesc runes (Parte 5.1).
func CleanDescription(description string, maxDesc int) string {
	text := htmlTagRe.ReplaceAllString(description, " ")
	text = entityReplacer.Replace(text)
	text = matching.Normalize(text)
	if maxDesc > 0 {
		runes := []rune(text)
		if len(runes) > maxDesc {
			text = string(runes[:maxDesc])
		}
	}
	return text
}
