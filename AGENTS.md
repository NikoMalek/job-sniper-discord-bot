# AGENTS.md — Job Sniper Discord Bot

> Contexto operativo para agentes y desarrolladores. La documentación de usuario
> (instalación, comandos y uso en Discord) vive en [README.md](README.md);
> este archivo resume cómo trabajar sin romper el proyecto. El detalle técnico
> está en [docs/](docs/arquitectura.md).

## Resumen del Proyecto

Bot multi-servidor en Go que detecta vacantes recientes en LinkedIn,
ChileTrabajos, Computrabajo, Get on Board, FirstJob, Trabajando.com, Freehire, BNE, Laborum y Empleos Públicos, las
filtra por servidor (ubicaciones, palabras clave, idiomas, listas negras y
antigüedad) y las publica como embeds en un canal de Discord. Persistencia en
SQLite. Memoria del diseño: ver [docs/arquitectura.md](docs/arquitectura.md).

- Módulo: `github.com/NikoMalek/job-sniper-discord-bot` (`go.mod`, Go 1.27.5)
- Dependencias clave: `github.com/bwmarrin/discordgo` (fork fijado por pseudo-versión),
  `modernc.org/sqlite` (SQLite sin CGO), `github.com/PuerkitoBio/goquery`,
  `github.com/joho/godotenv`, `github.com/pemistahl/lingua-go`
- Binario único: `cmd/jobsniper` → `go build ./cmd/jobsniper`

## Estructura del Repositorio

| Ruta | Contenido |
|---|---|
| `cmd/jobsniper/main.go` | Punto de entrada: cablea config, store, catálogos, bot, monitor y apagado graceful |
| `internal/bot/` | Cliente de Discord, comandos slash de administración y zona experimental, onboarding, embeds |
| `internal/scrapers/` | Contrato `Scraper` (`scrapers.go`) + un archivo por portal: `linkedin.go`, `chiletrabajos.go`, `computrabajo.go`, `getonbrd.go`, `firstjob.go`, `trabajandocom.go`, `freehire.go`, `bne.go`, `laborum.go`, `empleospublicos.go` |
| `internal/monitor/` | Bucle por intervalo: recorre servidores, lanza portales, filtra y entrega avisos (`monitor.go`, `delivery.go`) |
| `internal/store/` | SQLite (`modernc.org/sqlite`): esquema y migraciones (`schema.go`), configuración por servidor, avisos notificados y tracking experimental |
| `internal/data/` | Catálogos JSON embebidos (`//go:embed *.json`) + loaders/validadores en Go. Ver [docs/portales-y-datos.md](docs/portales-y-datos.md) |
| `internal/httpclient/` | Cliente HTTP compartido de los scrapers, con proxy principal hacia el Worker (`JOB_PROXY_*`) y proxy de respaldo (`FALLBACK_PROXY_*`, ver `requestTargets`) |
| `internal/locations/`, `internal/matching/`, `internal/languages/`, `internal/dedupe/`, `internal/notifier/`, `internal/job/`, `internal/config/` | Parseo de ubicaciones, matching de palabras clave/idioma, detección de idioma, deduplicación por ciclo, envío a Discord, modelo `job.Job`, configuración y logging |
| `worker/job-sniper-proxy.js` | Proxy de salida para Cloudflare Workers (no es parte del binario Go) |
| `proxy/` | Proxy HTTP de respaldo en Go para Vercel (`proxy/api/index.go`, módulo aparte `jobsniper-proxy` en `proxy/go.mod`); no es parte del binario Go |
| `site/` | Sitio público en Astro (`site/package.json`); no participa en el build de Go ni en Docker |
| `.github/workflows/pipeline.yml` | CI: `go vet`, `go test -race`, build Docker y deploy a Dokploy; en PRs, detección de cambios con `dorny/paths-filter` para omitir test/build si no hay código |

## Entorno y Comandos

Requisitos: Go 1.27 o superior (`go.mod` fija 1.27.5) o Docker. Sin secretos en el repo: copiar `.env.example` a `.env` y completar solo en local.

```bash
go mod download
cp .env.example .env   # en Windows/PowerShell: Copy-Item .env.example .env
go run ./cmd/jobsniper
```

Variables de entorno (ver `.env.example` y `internal/config/config.go` / `internal/config/logging.go`):

| Variable | Defecto | Notas |
|---|---|---|
| `DISCORD_BOT_TOKEN` | — (obligatoria) | Falla al arrancar si está vacía |
| `DB_PATH` | `data/jobs.db` | Acepta `~` / `~/...`; el directorio se crea solo |
| `CHECK_INTERVAL_MINUTES` | `5` | Número positivo (puede ser decimal) |
| `LOG_LEVEL` | `INFO` | `DEBUG`, `INFO`, `WARN`/`WARNING`, `ERROR`; valor desconocido → `INFO` |
| `JOB_PROXY_URL` / `JOB_PROXY_TOKEN` | vacíos | Solo si se despliega el Worker de Cloudflare; en local déjalos vacíos |
| `JOB_PROXY_MODE` | `off` en `.env.example` | `off`, `fallback`, `always` o vacío = automático por portal. En local: `off` |
| `FALLBACK_PROXY_URL` / `FALLBACK_PROXY_TOKEN` | vacíos | Solo si se despliega el proxy de respaldo en Vercel (`proxy/`); en local déjalos vacíos |

Validación antes de abrir un PR (también corre en CI):

```bash
gofmt -l .
go vet ./...
go test ./...
go test -race ./...   # Linux/CI; es lo que ejecuta pipeline.yml
```

Docker local:

```bash
docker build -t job-sniper-bot .
docker run --env-file .env -v "$PWD/data:/app/data" job-sniper-bot
```

## Arquitectura y Convenciones

- **Flujo principal** (`cmd/jobsniper/main.go`): `config.LoadContext` → logging → `store.Open` (crea/abre SQLite y aplica migraciones) → `data.Load` (valida los JSON embebidos; si uno es inválido el bot **no arranca**) → `scrapers.DefaultRegistry()` (singleton: las cachés en memoria sobreviven entre ciclos) → cliente de Discord + `monitor` en paralelo → apagado por `SIGINT`/`SIGTERM` con timeout de 10 s.
- **Contrato de scraper** (`internal/scrapers/scrapers.go`): todo portal implementa `Slug()`, `Source()`, `Covers(*locations.LocationIntent)`, `PauseReason`, `Plan` y `FetchJobs(ctx, keywords, location, maxAgeHours, knownJobIDs)`. Devuelve `[]job.Job` normalizados (`internal/job/job.go`). Ver la checklist en [docs/portales-y-datos.md](docs/portales-y-datos.md) y la skill `job-sniper-scrapers`.
- **Filtrado y entrega**: el `monitor` aplica matching (título primero, descripción como respaldo), listas negras de empresas/keywords, filtro de idioma y deduplicación dentro del ciclo (`internal/dedupe/`). FirstJob ignora `max_age` porque el portal no publica fechas.
- **Base de datos**: SQLite en modo WAL, 1 conexión escritora y pool lector de 8 (`internal/store/store.go`). El esquema y las migraciones viven en `internal/store/schema.go` y deben ser idempotentes y seguras de re-ejecutar. Los avisos notificados se purgan a las 25 h (`NotifiedRetentionHours`).
- **Comandos**: los de administración se registran globales y exigen `Manage Server` (`internal/bot/commands.go`); los experimentales (`/experimental`, y por servidor `/snipers`, `/applications`, `/debug`) se sincronizan solo en servidores con la zona activada (`internal/bot/experimental.go`).
- **Textos visibles para el usuario del bot: en español.**
- **Catálogos editables**: países, ciudades, regiones y alias viven en JSON en `internal/data/`; no hardcodear slugs de ubicación en Go (especialmente Computrabajo, que exige el `slug` exacto del catálogo). Cada cambio debe pasar `go test ./internal/data/...` y arrancar el bot (la carga valida referencias).
- **Límites por portal**: respetar páginas/detalles máximos de cada scraper para no sobrecargar el portal ni disparar rate limits (p. ej. LinkedIn devuelve `429` y el ciclo se omite).
- **Proxy**: hay dos capas. El principal es el Worker de Cloudflare (`JOB_PROXY_*`, `worker/job-sniper-proxy.js`) y el respaldo es la función Go en `proxy/api/index.go` (`FALLBACK_PROXY_*`): Computrabajo va directo por el respaldo si está configurado y el resto lo usa como último recurso (ver `requestTargets` en `internal/httpclient/httpclient.go`). Solo se proxian los hosts declarados en `PROXY_HOSTS` de cada scraper; si se agrega un portal/host nuevo, agregarlo también a `ALLOWED_HOSTS` en ambas implementaciones (Worker y `proxy/api/index.go`). ChileTrabajos usa `always` por defecto en el proxy principal; el resto, `fallback`.

## Guardas (no hacer)

- No subir `.env`, tokens de Discord ni `JOB_PROXY_TOKEN`/`FALLBACK_PROXY_TOKEN` (ni el `PROXY_SECRET` del proxy de Vercel) (`.env*` está en `.gitignore`, salvo `.env.example`).
- No commitear `bin/`, `data/*.db` ni binarios `*.exe`.
- No dejar `cmd/scrapetest/` en commits: es una herramienta temporal local para probar un scraper sin Discord (ver README).
- No usar `README.md` como única fuente para cambiar el comportamiento interno: si cambia un portal, un comando o una variable, actualizar README y `docs/` en el mismo PR.
- No trabajar directo en `main` (producción, protegida) ni abrir PRs a `main` salvo `hotfix/...`: ramas desde `dev`, PR hacia `dev` (ver `CONTRIBUTING.md`).

## Flujo de trabajo

1. Rama desde `dev`: `feature/<nombre>` o `fix/<nombre>`; commits con Conventional Commits (`feat:`, `fix:`, `docs:`, …).
2. Si tocaste un scraper: pruébalo con `cmd/scrapetest` temporal o con sus tests; si tocaste comandos/mensajes, pruébalo en un servidor de Discord de prueba.
3. `gofmt -l .`, `go vet ./...`, `go test ./...` sin errores antes del PR.
4. PR pequeño y enfocado hacia `dev`, describiendo qué cambia y cómo se probó.

## Documentación y Skills Relacionadas

- [README.md](README.md) — onboarding de usuario, comandos, ubicaciones y uso en Discord.
- [CONTRIBUTING.md](CONTRIBUTING.md) — flujo de ramas, validación y aportes frecuentes.
- [docs/arquitectura.md](docs/arquitectura.md) — componentes, flujo de datos, esquema SQLite y zona experimental.
- [docs/desarrollo.md](docs/desarrollo.md) — entorno local, comandos, pruebas y depuración.
- [docs/despliegue-y-operacion.md](docs/despliegue-y-operacion.md) — Docker, CI/Dokploy, proxies (Cloudflare y Vercel) y troubleshooting.
- [docs/portales-y-datos.md](docs/portales-y-datos.md) — referencia de portales, límites, catálogos JSON y checklist de portal nuevo.
- `.opencode/skills/job-sniper-scrapers/SKILL.md` — procedimiento para agregar/modificar un portal.
- `.opencode/skills/job-sniper-datos-ubicaciones/SKILL.md` — procedimiento para editar los JSON de países/ciudades/alias.