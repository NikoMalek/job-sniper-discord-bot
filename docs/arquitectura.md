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
6. `bot.NewClient`: sesión de Discord (scopes `bot` + `applications.commands`, permisos por defecto `Manage Server` en los comandos de administración).
7. `notifier.NewSender` con el store como tracking, y `monitor.New` con el registro de portales, el resolver de canales de Discord, el resolver de roles de Discord, el sender, el matcher y el intervalo `CHECK_INTERVAL_MINUTES`.
8. `runServices` ejecuta bot y monitor en paralelo; ante `SIGINT`/`SIGTERM` cancela el contexto, cierra el cliente y espera al monitor con un timeout de 10 s (`shutdownTimeout`).

## Ciclo de monitoreo

`internal/monitor/monitor.go` corre un tick cada `CHECK_INTERVAL_MINUTES`
(minutos, admite decimales). En cada ciclo:

1. `store.GetMonitorConfigs` devuelve la configuración completa por servidor (`GuildMonitorConfig`: canal, ubicaciones, keywords, empresas/keywords/orígenes en lista negra, idiomas, `maxAgeHours`, portales activos).
2. Por cada portal activo del servidor se evalúa `Covers(intent)` / `Plan(intent)` para **cada** ubicación configurada (máx. 3, combinadas con OR). Si ninguna ubicación es compatible, el portal queda pausado (⏸️) y no se consulta.
3. `FetchJobs(ctx, keywords, location, maxAgeHours, knownJobIDs)` en el scraper registra en `scrapers.go` el contrato común. Devuelve `[]job.Job` normalizados.
4. Filtrado local (`internal/matching/`): tras agrupar las vacantes dentro del ciclo, se evalúan primero las exclusiones por empresa y por keyword en el título sobre el grupo completo (normalizando mayúsculas y acentos); luego se descartan por variante los orígenes de agregadores en lista negra (para no descartar variantes directas de otros portales); y finalmente se valida la coincidencia de keywords (priorizando título con alias de `keyword_aliases.json` y descripción como respaldo, descartando menciones negadas de la descripción con `negation_cues.json`) y el filtro por idioma configurado (detección con `lingua-go` en `internal/matching/language.go`).
5. Deduplicación dentro del ciclo (`internal/dedupe/`): si la misma vacante aparece en varios portales en el mismo ciclo se envía un solo mensaje con un enlace por portal; en ciclos posteriores se vuelve a enviar.
6. Entrega (`internal/monitor/delivery.go` + `internal/notifier/`): construye los embeds, respeta el formato de la zona experimental si está activa (título sin enlace, botón **Ver oferta** con modal) y marca cada aviso como notificado (`notified_jobs`) para no repetirlo. El historial se purga a las 25 h. Con la zona activa, además, se consultan las reglas de `/alert-role`: los roles activos cuyas keywords coincidan se agrupan por canal destino y reciben un solo mensaje con texto adicional y menciones reales (`allowed_mentions`), sin repetir el aviso en otro canal. Un rol que ya no existe se desactiva automáticamente. El aviso normal se envía siempre primero y, si falla, se revierte el marcado para no perder la vacante.

Notas por portal que afectan al flujo:

- **FirstJob** no publica fecha, así que ignora `maxAgeHours` y deduplica solo por ID de aviso (`knownJobIDs`). El resto filtra por antigüedad configurada (defecto 24 h, rango válido 10 min–24 h).
- **LinkedIn**: ante `429` el ciclo del portal se omite y el bot continúa.
- **Computrabajo**: no acepta texto libre de ubicación; resuelve ciudad → región → `slug` exacto del catálogo. Descarga el detalle (`JobPosting`) solo tras filtrar por fecha de la tarjeta.

## Paquetes

| Paquete | Responsabilidad |
|---|---|
| `internal/bot` | Cliente Discord, registro de comandos, handlers, autocomplete, onboarding al entrar a un servidor, embeds y zona experimental (tracking por botón + modal, comando `/alert-role` y resolución de roles). |
| `internal/scrapers` | Interfaz `Scraper`, `BaseScraper` (cobertura/planes), `Registry` y una implementación por portal. |
| `internal/monitor` | Scheduler por intervalo, ejecución concurrente por servidor/portal (con semáforo), filtrado previo a entrega, agrupación de resultados y envío de avisos por rol. |
| `internal/store` | Persistencia SQLite: configuración por servidor, `notified_jobs`, tracking experimental, reglas `/alert-role` y migraciones. |
| `internal/data` | Catálogos JSON embebidos y su validación; expone países, ciudades chilenas, ubicaciones de Computrabajo/FirstJob/Trabajando/BNE/Laborum/Empleos Públicos y alias de keywords. |
| `internal/locations` | Parseo y normalización del formato estándar de ubicación (`Worldwide`, `Remoto`, `Remoto, País`, `País`, `Ciudad, País`) a `LocationIntent`. |
| `internal/matching` | Coincidencia keyword↔vacante (alias, variantes `backend`/`back-end`, respaldo en descripción) y filtro de idioma. |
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

El módulo de matching de CVs (migraciones idempotentes en `internal/store/matching_schema.go`,
acceso en `internal/store/matching.go`) agrega:

- `user_cv`: un CV procesado por usuario (`discord_user_id` único, `cv_id` estable entre reemplazos), con `cv_hash`, `profile_json`, `profile_line`, `keywords_json`, `pages` y el contador diario de subidas (`uploads_day`, `uploads_today`; tope 3/día). El PDF no se persiste.
- `guild_cv`: activación de un CV en un servidor (`active`) con `min_match` por defecto 4 y límite `max_cvs` al activar.
- `guild_plan`: plan del servidor (`plan`, `max_cvs`, `max_offers_day`, `monthly_budget_usd`) y `mode` (`ai` | `keywords_only`).
- `eval_cache`: puntajes de compatibilidad en caché por `(offer_hash, cv_hash, prompt_version)` con vigencia por TTL y limpieza periódica.
- `alerts_sent`: alertas enviadas por `(guild_id, cv_id, offer_hash)` para evitar duplicados.
- `usage_log`: contabilidad de llamadas a proveedores (tokens, costo, latencia, `ok`, `guild_id` opcional); costo mensual por servidor y global calculado por rango de mes en America/Santiago.
- `provider_state`: circuit breaker por proveedor (`cooldown_until`, `last_error`, `fail_count`).
- `daily_counters`: ofertas diarias enviadas a la IA por servidor, con `day` en America/Santiago.
- `byok_key`: API key propia cifrada (ciphertext + nonce) con proveedor elegido explícitamente (`gemini`, `anthropic`, `openai`, `deepseek`, `custom`) y `supports_pdf`.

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
