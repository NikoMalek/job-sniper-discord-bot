# Arquitectura

Job Sniper es un único binario Go (`cmd/jobsniper`) más dos piezas auxiliares que
no forman parte del binario: los proxies externos (`worker/job-sniper-proxy.js` en Cloudflare y `proxy/api/index.go` en Vercel) y el sitio público en `site/` (Astro). Este documento describe el flujo interno;
el uso como usuario está en [README.md](../README.md).

## Flujo de arranque

`cmd/jobsniper/main.go` (`run`) cablea todo en este orden:

1. `internal/config.LoadContext`: lee `.env` (con `joho/godotenv`; si no existe, se ignora) y el entorno. Exige `DISCORD_BOT_TOKEN`.
2. `internal/config.ConfigureLogging`: configura `log/slog` según `LOG_LEVEL`.
3. `store.Open`: abre/crea la SQLite en `DB_PATH`, aplica el esquema y las migraciones idempotentes de `internal/store/schema.go`.
4. `data.Load`: parsea y valida **todos** los JSON embebidos de `internal/data/`. Si hay una referencia inválida (p. ej. un alias a un país inexistente), el proceso termina con el error.
5. `matching.NewWithCatalog(catalog, nil)` y `scrapers.DefaultRegistry()` (singleton con `sync.Once`: los scrapers reutilizan cachés entre ciclos y servidores).
6. `llm.LoadChain(ctx, "LLM_CHAIN", os.LookupEnv)`: si la cadena está vacía o ausente devuelve un cliente `nil` y el bot arranca en modo heurístico; si hay proveedores construye `llm.ChainClient` con fallback y circuit breaker. Las entradas declaradas se validan y un error de configuración impide arrancar. Las API keys nunca se registran en logs.
7. `profiler.NewKeywordProfiler` con los límites de `KEYWORD_PROFILE_*` (defectos 20 llamadas/día UTC, 90 s de debounce, 5 llamadas/hora por servidor) y `judge.New` con los de `RELEVANCE_JUDGE_*` (modo `shadow`, 40 llamadas/día UTC, lote 10 por defecto). Se registra la configuración del juez (sin secretos) y `profiler.EnqueueMissingGuilds` encola los perfiles faltantes o desactualizados.
8. `bot.NewClient` (con el `KeywordProfiler` inyectado): sesión de Discord (scopes `bot` + `applications.commands`, permisos por defecto `Manage Server` en los comandos de administración).
9. `notifier.NewSender` con el store como tracking, y `monitor.New` con el registro de portales, el resolver de canales de Discord, el resolver de roles de Discord, el sender, el matcher, el `KeywordProfiler`, el `RelevanceJudge`, el modo del juez y el intervalo `CHECK_INTERVAL_MINUTES`.
10. `runServices` ejecuta bot y monitor en paralelo; ante `SIGINT`/`SIGTERM` cancela el contexto, cierra el cliente y espera al monitor con un timeout de 10 s (`shutdownTimeout`).

## Ciclo de monitoreo

`internal/monitor/monitor.go` corre un tick cada `CHECK_INTERVAL_MINUTES`
(minutos, admite decimales). En cada ciclo:

1. `store.GetMonitorConfigs` devuelve la configuración completa por servidor (`GuildMonitorConfig`: canal, ubicaciones, keywords, empresas/keywords/orígenes en lista negra, idiomas, `maxAgeHours`, portales activos).
2. Por cada portal activo del servidor se evalúa `Covers(intent)` / `Plan(intent)` para **cada** ubicación configurada (máx. 3, combinadas con OR). Si ninguna ubicación es compatible, el portal queda pausado (⏸️) y no se consulta.
3. `FetchJobs(ctx, keywords, location, maxAgeHours, knownJobIDs)` en el scraper registra en `scrapers.go` el contrato común. Devuelve `[]job.Job` normalizados.
4. Filtrado local (`internal/matching/`): tras agrupar las vacantes dentro del ciclo, se evalúan primero las exclusiones por empresa y por keyword en el título sobre el grupo completo (normalizando mayúsculas y acentos); luego se descartan por variante los orígenes de agregadores en lista negra (para no descartar variantes directas de otros portales); después se valida el filtro por idioma configurado (detección con `lingua-go` en `internal/matching/language.go`) y la coincidencia de keywords. El matcher usa las reglas del `KeywordProfiler` si existen (perfil del servidor → caché global → heurística Go) y clasifica cada grupo en `verde` (se publica), `gris` (ambigua, pasa al juez o a la política configurable) o `roja` (se descarta): es `roja` si solo hay match en cierre corporativo/D&I, si `it` es pronombre inglés o si una alerta junior tiene veto de seniority en el título. Los alias multipalabra del título exigen todas las palabras y las menciones negadas de la descripción se ignoran (`negation_cues.json`). Los envíos y decisiones de zona gris registran `match_keyword`, `match_field`, `match_zone`, `match_snippet` y el idioma detectado; los descartes sin coincidencia registran el motivo.
5. Deduplicación dentro del ciclo (`internal/dedupe/`): si la misma vacante aparece en varios portales en el mismo ciclo se envía un solo mensaje con un enlace por portal; en ciclos posteriores se vuelve a enviar.
6. Entrega (`internal/monitor/delivery.go` + `internal/notifier/`): acepta siempre `green`, descarta siempre `red` y, para `gray`, evalúa todas las ofertas dudosas del servidor en un lote único por flush con `internal/judge` según `RELEVANCE_JUDGE_MODE` (`off`, `shadow` que solo loguea `Shadow judge verdict`, o `enforce` que publica `relevant=true` y descarta `relevant=false`; sin veredicto cae a la política determinista `GrayZoneAllow`, por defecto permitir). Después construye los embeds, respeta el formato de la zona experimental si está activa (título sin enlace, botón **Ver oferta** con modal) y marca cada aviso como notificado (`notified_jobs`) para no repetirlo. El historial se purga a las 25 h y la caché del juez a los 7 días. Con la zona activa, además, se consultan las reglas de `/alert-role` (evaluadas con `EvaluateRoleAlert`: veto de seniority en títulos para perfiles junior y soporte de frases multipalabra en descripción): los roles activos cuyas keywords coincidan se agrupan por canal destino y reciben un solo mensaje con texto adicional y menciones reales (`allowed_mentions`), sin repetir el aviso en otro canal. Un rol que ya no existe se desactiva automáticamente. El aviso normal se envía siempre primero y, si falla, se revierte el marcado para no perder la vacante.
7. Cola de perfiles: al final del ciclo (después de programar los portales, para no retrasar el scraping) el monitor llama a `KeywordProfiler.ProcessPending` con lote por defecto de 3 perfiles y timeout de 90 s. El profiler aplica debounce, presupuesto diario, límite por servidor, caché global de términos, reintento al cambiar el día UTC y fallback heurístico; los errores no hacen fallar el ciclo.

Notas por portal que afectan al flujo:

- **FirstJob** no publica fecha, así que ignora `maxAgeHours` y deduplica solo por ID de aviso (`knownJobIDs`). El resto filtra por antigüedad configurada (defecto 24 h, rango válido 10 min–24 h).
- **LinkedIn**: ante `429` el ciclo del portal se omite y el bot continúa.
- **Computrabajo**: no acepta texto libre de ubicación; resuelve ciudad → región → `slug` exacto del catálogo. Descarga el detalle (`JobPosting`) solo tras filtrar por fecha de la tarjeta.

## Paquetes

| Paquete | Responsabilidad |
|---|---|
| `internal/bot` | Cliente Discord, registro de comandos, handlers, autocomplete, onboarding al entrar a un servidor, embeds y zona experimental (tracking por botón + modal, comando `/alert-role` y resolución de roles). |
| `internal/scrapers` | Interfaz `Scraper`, `BaseScraper` (cobertura/planes), `Registry` y una implementación por portal. |
| `internal/monitor` | Scheduler por intervalo, ejecución concurrente por servidor/portal (con semáforo), filtrado previo a entrega, agrupación de resultados, juez de zona gris y envío de avisos por rol. |
| `internal/store` | Persistencia SQLite: configuración por servidor, `notified_jobs`, tracking experimental, reglas `/alert-role`, perfiles/cachés LLM, presupuestos diarios, caché del juez y migraciones. |
| `internal/data` | Catálogos JSON embebidos y su validación; expone países, ciudades chilenas, ubicaciones de Computrabajo/FirstJob/Trabajando/BNE/Laborum/Empleos Públicos, alias de keywords y pistas de relevancia/seniority/negación. |
| `internal/locations` | Parseo y normalización del formato estándar de ubicación (`Worldwide`, `Remoto`, `Remoto, País`, `País`, `Ciudad, País`) a `LocationIntent`. |
| `internal/matching` | Coincidencia keyword↔vacante en 3 zonas (`green`/`gray`/`red`): alias estricto, variantes `backend`/`back-end`, respaldo en descripción, boilerplate/D&I, pronombre `it`, veto de seniority para alertas junior y filtro de idioma. |
| `internal/llm` | Cliente LLM compartido opcional: parseo de `LLM_CHAIN`/`LLM_CV_CHAIN`, proveedores `openai_compat` y `gemini`, fallback en cadena, circuit breaker y reloj inyectable. |
| `internal/profiler` | `KeywordProfiler`: heurística Go + perfilado LLM asíncrono por servidor con caché global de términos, debounce, caché por hash/versión, cuota diaria y por servidor, cola `pending` con reintento al día UTC y fallback. |
| `internal/judge` | `RelevanceJudge`: evaluación en lote de ofertas de zona gris con caché SQLite por `(job_hash, keywords_hash)`, extracto compacto, presupuesto diario y validación estricta de JSON. |
| `internal/languages` | Catálogo de idiomas soportados y sus etiquetas para comandos. |
| `internal/dedupe` | Deduplicación de vacantes entre portales dentro de un ciclo. |
| `internal/notifier` | Envío de embeds a Discord, logos de empresa y registro de tracking. |
| `internal/httpclient` | Cliente HTTP de los scrapers con aplicación de los proxies: principal por Worker (`off`/`fallback`/`always` según `JOB_PROXY_MODE`) y respaldo Vercel (`FALLBACK_PROXY_*`), con precedencia especial para Computrabajo en `requestTargets`. Ver [despliegue-y-operacion.md](despliegue-y-operacion.md). |
| `internal/job` | Modelo normalizado `Job` compartido por scrapers, matching y entrega. |
| `internal/config` | Carga de variables de entorno y logging estructurado (`log/slog`). |

## Persistencia (SQLite)

Driver `modernc.org/sqlite` (sin CGO). `store.Open` crea el directorio de `DB_PATH`,
activa WAL solo en el pool escritor (1 conexión) y abre un pool lector de 8 conexiones
(`ReadPoolSize`), ambos con `_busy_timeout=5000` y `_foreign_keys=1`.

Tablas definidas en `internal/store/schema.go` (`CREATE TABLE IF NOT EXISTS` + migraciones
incrementales idempotentes: columnas nuevas en `guild_configs`, renombrado
`observation`→`notes`, clamp de `max_age_hours`, reconstrucción de la PK de
`notified_jobs`, backfills y normalización de términos a minúsculas):

- `guild_configs`: `guild_id` (PK), `channel_id`, `location` legado, `max_age_hours` (def. 24), `setup_message_sent`, `experimental_enabled`.
- `guild_keywords`, `guild_blacklisted_companies`, `guild_blacklisted_keywords`, `guild_blacklisted_origins`, `guild_languages`: términos únicos por servidor.
- `guild_portals`: portales activos por servidor (defecto al crear el servidor: `linkedin`).
- `guild_locations`: hasta 3 ubicaciones por servidor, con `position` (orden).
- `notified_jobs`: PK `(guild_id, source, job_id)`; evita reenvíos entre ciclos. Purga a las 25 h.
- `tracked_jobs` y `job_interactions`: zona experimental (token por aviso, clics y respuesta del modal `Postulado`/`Omitido`/`sin responder`, con `notes` opcional visible en `/debug`).
- `guild_role_alert_settings`: canal opcional de los avisos por rol; si no hay fila, se usa `guild_configs.channel_id`.
- `guild_role_alerts` y `guild_role_alert_keywords`: una regla por `role_id` (con `active` para roles desaparecidos) y hasta 10 keywords normalizadas por regla, con unicidad por servidor/rol.
- `keyword_term_scores`: caché global por término normalizado (`weight` low/medium/high, `policy` normal/context_required/title_only, `source` heuristic/llm, `profile_version`, `reason`).
- `guild_keyword_profiles`: estado del perfil por servidor (`keywords_hash`, `profile_version`, `summary`, `status` heuristic/pending/llm_ready/failed, `attempts`, `last_error`, `recompute_after`) con índice `(status, recompute_after)` para la cola.
- `guild_keyword_profile_terms`: reglas efectivas por servidor (FK cascade a `guild_configs`), con precedencia sobre la caché global.
- `llm_daily_usage`: contador diario UTC por `scope` para cuotas de llamadas.
- `llm_daily_token_usage`: solicitudes y tokens de entrada/salida por día UTC, servidor, función LLM, proveedor y modelo. `guild_id = 0` representa el agregado global; `reported_requests` permite distinguir proveedores que no informaron tokens.
- `relevance_judge_cache`: veredictos de zona gris por `(job_hash, keywords_hash)` (`relevant`, `confidence`, `reason`, `provider`, `created_at`); se purga a los 7 días junto con la limpieza del monitor.

## Relevancia, perfiles y LLM

- **Heurística base**: el `Matcher` deriva reglas por keyword (`DefaultKeywordRule`): multi-palabra `high`/`normal`, hasta 3 caracteres `low`/`context_required`, genéricos del catálogo `relevance_cues.json` `low`/`context_required` y el resto `medium`/`normal`. Clasifica en `green` (keyword confiable o ≥2 distintas), `gray` (una sola baja/contexto o match ambiguo en título) y `red` (sin match, solo boilerplate/D&I, `it` pronombre o veto de seniority). `negation_cues.json` descarta menciones negadas y `seniority_cues.json` provee vetos senior y pistas junior.
- **Perfilador**: `MarkDirty` solo escribe SQLite (caché global + heurística + `pending` con debounce); `ProcessPending` consume hasta 3 perfiles por ciclo, respeta presupuesto global diario y límite horario por servidor, envía términos nuevos (los ya `llm` en caché van como contexto), valida el JSON (peso/policy permitidos, trunca `summary` y `reason`) y guarda el perfil. Al cambiar el día UTC reencola `pending`/`failed` vencidos para reintentar; si se agota cuota o presupuesto lo reprograma al siguiente inicio de día UTC. Sin LLM o con JSON inválido cae a heurística.
- **Cliente LLM**: `ChainClient` intenta proveedores en orden; ante 429/408/5xx/red abre cooldown escalonado (1 → 5 → 15 min, respetando `Retry-After` con tope de 15 min) tras 2 fallos consecutivos, y ante cuota diaria (`RESOURCE_EXHAUSTED`/`quota`) bloquea hasta el siguiente día UTC. `ResetDailyIfNeeded` se ejecuta antes de cada intento. Timeout por llamada 20 s, respuesta máxima 2 MiB; keys solo en headers y redactadas en `String()`/logs.
- **Juez**: `EvaluateGrayBatch` resuelve primero la caché (`job_hash` = hash normalizado de título/empresa/ubicación/descripción, independiente del portal; `keywords_hash` = keywords normalizadas, deduplicadas y ordenadas) y agrupa hasta `RELEVANCE_JUDGE_MAX_BATCH` ofertas únicas sin caché por llamada, con extracto de hasta ~700 runes centrado en la coincidencia. La caché se comparte entre servidores, pero solo coincide cuando tienen el mismo conjunto de keywords. Aplica `RELEVANCE_JUDGE_DAILY_BUDGET` por servidor y `RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET` global por día UTC (defecto 300 para ambos); los modos `off`/`shadow`/`enforce` se aplican en `delivery.go`, y al agotarse cualquier límite las ofertas no resueltas caen a la política determinista (`GrayZoneAllow` por defecto).
- **Medición de tokens**: cada respuesta exitosa del juez y del perfilador guarda su proveedor/modelo, llamadas y tokens informados en `llm_daily_token_usage`, tanto por servidor como globalmente. Si el proveedor no informa el uso, suma la llamada y deja los tokens en cero; los fallos y los intentos fallidos de fallback no tienen uso contabilizado. Esto mide tokens, no costo monetario: el costo depende de las tarifas vigentes de cada proveedor/modelo.

Consultas SQLite para revisar el histórico global o de un servidor (reemplaza `123456789` por su ID):

```sql
SELECT day_utc, SUM(requests) AS requests,
       SUM(reported_requests) AS requests_with_token_data,
       SUM(prompt_tokens) AS prompt_tokens,
       SUM(completion_tokens) AS completion_tokens,
       SUM(total_tokens) AS total_tokens
FROM llm_daily_token_usage
WHERE guild_id = 0 -- global; reemplaza 0 por el ID para un servidor
GROUP BY day_utc
ORDER BY day_utc;
```

Para calcular el promedio diario global de los días con uso registrado:

```sql
SELECT AVG(total_tokens) AS average_tokens_per_day
FROM (
    SELECT day_utc, SUM(total_tokens) AS total_tokens
    FROM llm_daily_token_usage
    WHERE guild_id = 0
    GROUP BY day_utc
);
```

## Zona experimental

Por servidor, activable con `/experimental accion:activar`. Al activarla, el bot
sincroniza en ese servidor (y solo ahí) `/snipers`, `/applications`, `/debug` y
`/alert-role`; al desactivarla desaparecen. Cada embed incluye un botón **Ver oferta**: el clic
registra la fila como `sin responder` en `job_interactions` y abre un modal privado
(✅ Sí, postulé / ❌ No, no aplica + observación opcional) que pasa la misma fila a
`Postulado` u `Omitido`. Si el usuario cierra el modal con ✕/Escape, Discord no
notifica al bot y el registro queda `sin responder`. Implementación:
`internal/bot/experimental.go` + `internal/store/experimental.go`.

`/alert-role` administra avisos por rol con `add` (acumulativo), `remove`
(quita keywords), `clear` (borra la regla), `list` y `channel`. Cada regla se
identifica por el `role_id`; el canal es opcional y por defecto apunta al canal
normal del servidor. Los avisos se entregan en `internal/monitor/delivery.go`
además del aviso estándar: se evalúan las keywords de cada rol activo sobre el
mismo grupo filtrado, se agrupan los roles por canal destino y se envía un solo
mensaje por canal con texto adicional y todas las menciones (`<@&role_id>`) en
`Content`; `AllowedMentions.Roles` queda restringido a esos IDs. El autocompletado
de `remove` ofrece las keywords ya registradas para el rol elegido. Los límites
(10 roles y 10 keywords por rol) viven en
`internal/store/role_alerts.go`. Implementación: `internal/store/role_alerts.go`,
`internal/bot/roles.go` y `internal/notifier/send.go`.

## Paginación de respuestas

Las respuestas de texto que superan el límite de 2000 caracteres de Discord
(por ejemplo `/list-portals` con muchos portales) se dividen en páginas. La
primera respuesta muestra la página 1 con botones **Anterior** / **Siguiente**;
cada clic edita la misma respuesta (`UpdateMessage`) en vez de crear mensajes
nuevos. Los botones se deshabilitan en la primera y la última página, y cada
mensaje paginado guarda su sesión en memoria por `message ID` con expiración.
Implementación: `internal/bot/pagination.go`.
