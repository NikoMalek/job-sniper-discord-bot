# Despliegue y operación

## Docker

El `Dockerfile` hace un build multi-stage: compila con `golang:1.27-alpine` y
`CGO_ENABLED=0` (binario estático, `-trimpath -ldflags="-s -w"`) y copia solo el
binario a una imagen final `gcr.io/distroless/static-debian12`. No incluye `worker/`,
`site/` ni la documentación (ver `.dockerignore`).

```bash
docker build -t job-sniper-bot .
docker run --env-file .env -v "$PWD/data:/app/data" job-sniper-bot
# Windows/PowerShell: docker run --env-file .env -v ${PWD}/data:/app/data job-sniper-bot
```

- La imagen declara `VOLUME ["/app/data"]`; monta ese directorio para persistir la
  SQLite. `DB_PATH` conserva su defecto `data/jobs.db` (relativo a `/app` en el contenedor).
- Entrypoint: `/app/jobsniper`. Apagado graceful ante `SIGTERM` (10 s de timeout en `cmd/jobsniper/main.go`).
- Sin volumen, la base se pierde al recrear el contenedor: los avisos ya notificados se repetirían.

## CI/CD (`.github/workflows/pipeline.yml`)

Disparadores: `push` y `pull_request` a `dev`/`main` (filtrados por rutas
`**.go`, `internal/data/**`, `go.mod`/`go.sum`, `Dockerfile`, `.dockerignore` y el
propio workflow) y `workflow_dispatch` manual.

Jobs:

1. **test**: `go vet ./...` y `go test -race ./...` en `ubuntu-latest` con Go según `go.mod`.
2. **docker**: `docker build -t job-sniper-bot:ci .` (solo valida que la imagen construya).
3. **deploy**: depende de `test` y `docker`; corre solo en `push` o `workflow_dispatch`.
   Usa el entorno `production` si la rama es `main` y `dev` en caso contrario, y despliega
   vía API de Dokploy (secrets `DOKPLOY_URL`, `DOKPLOY_API_KEY`, `DOKPLOY_APPLICATION_ID`),
   esperando el resultado con un timeout de 20 minutos (polling de 10 s hasta 900 s).

No hay deploy automático en pull requests: ahí solo se validan tests y build de imagen.

## Variables en despliegue

Ver la tabla en [AGENTS.md](../AGENTS.md#entorno-y-comandos) y `.env.example`.
En un servidor/contenedor deja `JOB_PROXY_MODE` **vacío**: cada portal usa su modo por
defecto (ChileTrabajos `always`; el resto `fallback`). `JOB_PROXY_MODE=off` es solo para
desarrollo local.

## Proxy opcional (Cloudflare Worker)

`worker/job-sniper-proxy.js` es un Worker de Cloudflare que reenvía `GET` hacia los
hosts permitidos, para servidores cuya IP no llega a un portal o es bloqueada/rate-limited.

Puesta en marcha (resumen; el detalle completo está en los comentarios del propio archivo):

1. En Cloudflare → Workers & Pages → Create → Worker, pegar el contenido de `worker/job-sniper-proxy.js`.
2. Settings → Variables and Secrets: agregar el Secret `PROXY_TOKEN` con un valor largo y aleatorio.
3. Opcional: variable `ALLOWED_HOSTS` (separada por comas; exacta o comodín de subdominio
   `*.computrabajo.com`). Por defecto cubre ChileTrabajos, LinkedIn, Computrabajo,
   FirstJob, Get on Board y Trabajando.com.
4. Desplegar; la URL es `https://<nombre>.<subdominio>.workers.dev`. Comprobar con `curl https://<worker>/__health` → `ok`.
5. En el bot: `JOB_PROXY_URL=https://<worker>`, `JOB_PROXY_TOKEN=<mismo valor>` y `JOB_PROXY_MODE` vacío (automático) u `off`/`fallback`/`always` para forzar.

El bot envía `X-Proxy-Token` y `X-Target-Host`; el Worker valida ambos, solo acepta
`GET`, reenvía path y query sin cambios y tiene un timeout upstream de 25 s. Solo se
proxian los hosts declarados por cada scraper (`PROXY_HOSTS` en `internal/scrapers/`):
si el Worker no está configurado (falta URL o token), todo va directo.

Modos por portal:

| Portal | Modo por defecto (`JOB_PROXY_MODE` vacío) |
|---|---|
| ChileTrabajos | `always` |
| LinkedIn, Computrabajo, Get on Board, FirstJob, Trabajando.com | `fallback` |

## Operación y troubleshooting

- **LinkedIn devuelve `429`**: la API guest aplicó rate limit; el ciclo de ese portal se omite y el bot sigue. Si persiste, revisa el proxy (`fallback`/`always`) o la frecuencia (`CHECK_INTERVAL_MINUTES`).
- **ChileTrabajos tarda o agota el tiempo directo**: es esperable en algunos despliegues; por eso su defecto es `always` vía Worker. Sin Worker, activa el portal solo donde la conexión directa funcione.
- **El bot no arranca tras editar un JSON**: `data.Load` valida los catálogos al inicio y aborta indicando el archivo/problema. Corrige el JSON (ver [portales-y-datos.md](portales-y-datos.md)) y reinicia.
- **Avisos duplicados tras reiniciar**: suele significar que `DB_PATH` no apunta al volumen persistido (`/app/data` en Docker). Verifica `data/jobs.db` (y los `-wal`/`-shm`) dentro del volumen.
- **Un portal aparece pausado (⏸️)**: todas las ubicaciones del servidor quedan fuera de su cobertura. Revisa `/list-portals` y ajusta ubicaciones con `/add-location` o quita el portal con `/remove-portal`.
- **Logs**: `LOG_LEVEL=DEBUG` en local/entorno de staging da el detalle de scrapers y del monitor; `WARNING`/`ERROR` van a stderr según `internal/config/logging.go`.
- **Limpieza automática**: las filas de `notified_jobs` se purgan a las 25 h (`NotifiedRetentionHours`); no requiere cronjobs externos.