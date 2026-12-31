# Despliegue y operación

## Docker

El `Dockerfile` hace un build multi-stage: compila con `golang:1.27.5-alpine` y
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

Disparadores: `push` a `dev`/`main` (filtrado por rutas de código: `**.go`,
`internal/data/**`, `go.mod`/`go.sum`, `Dockerfile`, `.dockerignore` y el propio
workflow), `pull_request` a `dev`/`main` **sin** filtro de rutas (siempre dispara) y
`workflow_dispatch` manual.

Jobs:

1. **changes** (solo en pull requests): `dorny/paths-filter@v3` (con permiso
   `pull-requests: read`) publica la salida `code`, verdadera si el PR toca
   `**/*.go`, `internal/data/**`, `go.mod`/`go.sum`, `Dockerfile`, `.dockerignore` o
   el propio workflow.
2. **test**: `go vet ./...` y `go test -race ./...` en `ubuntu-latest` con Go según
   `go.mod`. Depende de `changes`: en pull requests corre solo si `code=true`; en
   `push`/`workflow_dispatch` corre sin esa condición.
3. **docker**: `docker build -t job-sniper-bot:ci .` (solo valida que la imagen
   construya), con la misma condición que `test`.
4. **deploy**: depende de `test` y `docker`; corre solo en `push` o `workflow_dispatch`.
   Usa el entorno `production` si la rama es `main` y `dev` en caso contrario, y despliega
   vía API de Dokploy (secrets `DOKPLOY_URL`, `DOKPLOY_API_KEY`, `DOKPLOY_APPLICATION_ID`),
   esperando el resultado con un timeout de 20 minutos (polling de 10 s hasta 900 s).

No hay deploy automático en pull requests. En un PR sin cambios de código (p. ej.
solo `.md`), el job `changes` termina OK y `test`/`docker` se omiten (quedan
*skipped*) en vez de ejecutarse.

## Variables en despliegue

Ver la tabla en [AGENTS.md](../AGENTS.md#entorno-y-comandos) y `.env.example`.
En un servidor/contenedor deja `JOB_PROXY_MODE` **vacío**: cada portal usa su modo por
defecto (ChileTrabajos `always`; el resto `fallback`). `JOB_PROXY_MODE=off` es solo para
desarrollo local. Deja también `FALLBACK_PROXY_URL`/`FALLBACK_PROXY_TOKEN` vacíos si
no despliegas el proxy de respaldo en Vercel.

### LLM opcional, presupuestos y relevancia

El bot arranca y opera al 100 % sin variables `LLM_*`: los perfiles de keywords y la
zona gris usan la heurística Go y las cachés locales de SQLite. Configura los secretos
**solo** en el panel de Dokploy (o en `.env` local ignorado por git), nunca en el
repositorio.

- `LLM_CHAIN`: IDs separados por comas en orden de prioridad/fallback. Por cada `<ID>`
  se leen `LLM_<ID>_KIND` (`openai_compat` o `gemini`), `LLM_<ID>_MODEL`,
  `LLM_<ID>_API_KEY`, `LLM_<ID>_SUPPORTS_PDF` y `LLM_<ID>_BASE_URL` (obligatoria en
  `openai_compat`; en Gemini usa `https://generativelanguage.googleapis.com` por
  defecto). Una cadena vacía deshabilita el LLM; una entrada declarada con error
  (p. ej. falta `MODEL` o `KIND` inválido) impide el arranque.
- `LLM_<ID>_THINKING` es opcional (`true`/`false`) para endpoints `openai_compat`
  compatibles con `chat_template_kwargs.enable_thinking`. Si no se define, se omite
  del request y se mantiene el comportamiento predeterminado del modelo. No está
  soportado para `gemini`.
- `LLM_CV_CHAIN`: mismo formato, reservado para el futuro analizador de CV; no se usa
  todavía en el arranque actual.
- `KEYWORD_PROFILE_DAILY_BUDGET` (defecto `20`), `KEYWORD_PROFILE_DEBOUNCE_SECONDS`
  (defecto `90`) y `KEYWORD_PROFILE_GUILD_HOURLY_LIMIT` (defecto `5`): cuotas del
  perfilador. Valores vacíos usan el defecto; inválidos o ≤0 impiden arrancar.
- `RELEVANCE_JUDGE_MODE` (`off` | `shadow` | `enforce`, vacío = `shadow`),
  `RELEVANCE_JUDGE_DAILY_BUDGET` (defecto `300` por servidor),
  `RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET` (defecto `300` entre todos los servidores)
  y `RELEVANCE_JUDGE_MAX_BATCH` (defecto `10`): comportamiento y cuotas del juez
  de zona gris. Los presupuestos cuentan llamadas exitosas, no ofertas. La caché
  de veredictos se comparte entre servidores solo si coincide la oferta y el
  conjunto normalizado de keywords. Se recomienda desplegar primero en `shadow`,
  revisar `Shadow judge verdict` y solo después cambiar a `enforce`.
- Las API keys nunca se escriben en logs: los proveedores `openai_compat` usan el
  header `Authorization: Bearer` y los `gemini` usan `x-goog-api-key` (nunca query
  string). El cliente compartido aplica fallback por cadena, timeout de 20 s, límite
  de 2 MiB, cooldown escalonado (1 → 5 → 15 min) ante fallos reintentables y bloqueo
  del proveedor hasta el siguiente día UTC cuando se detecta cuota diaria agotada.
- Los presupuestos diarios se guardan en SQLite (`llm_daily_usage`, día UTC), la caché
  global de términos en `keyword_term_scores`, los perfiles y la cola en
  `guild_keyword_profiles`/`guild_keyword_profile_terms`, y los veredictos del juez en
  `relevance_judge_cache` (purga automática a los 7 días). Mantén persistido el volumen
  de `DB_PATH` para conservar esas cachés y cuotas entre reinicios.
- El consumo LLM por día, servidor, función, proveedor y modelo se acumula en
  `llm_daily_token_usage`; `guild_id = 0` contiene los agregados globales. Guarda el
  volumen de SQLite durante el período que quieras analizar. Se registran tokens si
  el proveedor los devuelve; las llamadas sin esa metadata quedan contadas con tokens
  en cero y `reported_requests` sin incrementar. Esto permite estimar promedios de
  tokens, pero no dólares, y no incluye intentos fallidos de fallback.
- Observabilidad: `LOG_LEVEL=INFO` muestra el estado del juez al arrancar, envíos con
  `match_keyword`/`match_field`/`match_zone`/`match_snippet`, decisiones de zona gris y
  `Shadow judge verdict`; `DEBUG` agrega detalles de perfiles de keywords, saltos de
  proveedores por cooldown/cuota y el filtro de idioma.

## Proxies opcionales

Hay dos capas complementarias: un proxy principal en Cloudflare Workers y un proxy de respaldo en Vercel.

### Proxy principal: Cloudflare Worker

`worker/job-sniper-proxy.js` es un Worker de Cloudflare que reenvía `GET` y `POST` hacia los
hosts permitidos, para servidores cuya IP no llega a un portal o es bloqueada/rate-limited.

> **Orden de despliegue al actualizar:** desplegar el bot **no** actualiza el Worker de Cloudflare (`worker/job-sniper-proxy.js`) ni el proxy de respaldo en Vercel (`proxy/api/index.go`). Antes de habilitar BNE, Laborum o Empleos Públicos, actualiza y despliega primero **cada proxy que use el bot** (Worker y/o Vercel), incluso si ya soportaban `POST` para BNE/Laborum, porque versiones anteriores rechazan los hosts nuevos (si un Worker antiguo responde `405`, el cliente igualmente intenta caer al proxy de respaldo en Vercel si está configurado y actualizado).

Puesta en marcha (resumen; el detalle completo está en los comentarios del propio archivo):

1. En Cloudflare → Workers & Pages → Create → Worker, pegar el contenido de `worker/job-sniper-proxy.js`.
2. Settings → Variables and Secrets: agregar el Secret `PROXY_TOKEN` con un valor largo y aleatorio.
3. Opcional: variable `ALLOWED_HOSTS` (separada por comas; exacta o comodín de subdominio
   `*.computrabajo.com`). Por defecto cubre ChileTrabajos, LinkedIn, Computrabajo,
   FirstJob, Get on Board, Trabajando.com, Freehire, BNE, Laborum y Empleos Públicos. **Importante:** cualquier lista personalizada no vacía en `ALLOWED_HOSTS` o `POST_ALLOWED_HOSTS` **reemplaza** (no complementa) su respectiva lista predeterminada de forma independiente. Si personalizas `ALLOWED_HOSTS`, debe incluir `www.bne.cl`, `www.laborum.cl` y `www.empleospublicos.cl` para esos portales; si personalizas `POST_ALLOWED_HOSTS` (por defecto `www.bne.cl,www.laborum.cl`), también debe incluir `www.laborum.cl` para aceptar peticiones `POST` de Laborum (y `www.bne.cl` para BNE).
4. Desplegar; la URL es `https://<nombre>.<subdominio>.workers.dev`. Comprobar con `curl https://<worker>/__health` → `ok`.
5. En el bot: `JOB_PROXY_URL=https://<worker>`, `JOB_PROXY_TOKEN=<mismo valor>` y `JOB_PROXY_MODE` vacío (automático) u `off`/`fallback`/`always` para forzar.

El bot envía `X-Proxy-Token` y `X-Target-Host`; el Worker valida ambos, acepta
`GET` y `POST`, reenvía path y query sin cambios y tiene un timeout upstream de 25 s. Solo se
proxian los hosts declarados por cada scraper (`PROXY_HOSTS` en `internal/scrapers/`):
si el Worker no está configurado (falta URL o token), todo va directo. Como detalle heredado, `proxyBase`/`proxyToken` aceptan los alias `CHILETRABAJOS_PROXY_URL`/`CHILETRABAJOS_PROXY_TOKEN` cuando las variables `JOB_PROXY_*` están vacías; prefiere siempre las `JOB_PROXY_*`.

Modos por portal:

| Portal | Modo por defecto (`JOB_PROXY_MODE` vacío) |
|---|---|
| ChileTrabajos | `always` |
| LinkedIn, Computrabajo, Get on Board, FirstJob, Trabajando.com, Freehire, BNE, Laborum, Empleos Públicos | `fallback` |

Nota: si el proxy de respaldo (Vercel) está configurado, Computrabajo **no** usa este modo: va directo por el respaldo (ver la sección siguiente).


### Proxy de respaldo en Vercel (`proxy/`)

`proxy/api/index.go` es una función serverless en Go (módulo aparte `jobsniper-proxy`, `proxy/go.mod`), pensada para desplegarse en Vercel con el Root Directory del proyecto en `proxy/`. Actúa como respaldo del Worker de Cloudflare; no forma parte del binario principal ni de la imagen Docker.

Contrato con el bot (`fallbackProxyRequest`/`requestTargets` en `internal/httpclient/httpclient.go`):

- El bot llama a `<FALLBACK_PROXY_URL>?url=<url de destino escapada>` con el header `X-Proxy-Token: <FALLBACK_PROXY_TOKEN>`.
- **Computrabajo** (`computrabajo.com` o `*.computrabajo.com`): si el respaldo está configurado, va **directo por él** y tiene precedencia sobre `JOB_PROXY_MODE` (incluido `off`).
- **Resto de portales**: se intenta primero según `JOB_PROXY_MODE` (directo, Worker en modo `always`, o directo con fallback al Worker) y el respaldo se agrega como **último recurso**.
- Si `FALLBACK_PROXY_URL` o `FALLBACK_PROXY_TOKEN` están vacíos, el respaldo no se usa y el comportamiento anterior no cambia.

Del lado de Vercel (`proxy/api/index.go`):

1. Definir el secreto `PROXY_SECRET`: si está definido, exige que `X-Proxy-Token` coincida (si no, responde `401`); si no está definido, `GET` no exige token pero **`POST` se rechaza con `403`**, así que conviene definir `PROXY_SECRET` siempre.
2. Opcional: `ALLOWED_HOSTS` y `POST_ALLOWED_HOSTS` (mismo formato que en el Worker: exactos o `*.dominio`). Por defecto, `ALLOWED_HOSTS` cubre la misma lista que el Worker (ChileTrabajos, LinkedIn, `*.computrabajo.com`, FirstJob, Get on Board, Trabajando.com, Freehire, BNE, Laborum y Empleos Públicos) y `POST_ALLOWED_HOSTS` cubre `www.bne.cl,www.laborum.cl`. Al igual que en el Worker, cada variable personalizada no vacía **reemplaza** su lista predeterminada de forma independiente: si personalizas `ALLOWED_HOSTS`, incluye `www.empleospublicos.cl`, `www.laborum.cl` y/o `www.bne.cl` según los portales que uses; si personalizas `POST_ALLOWED_HOSTS`, incluye `www.laborum.cl` y/o `www.bne.cl` para aceptar peticiones `POST`. Si el Worker rechaza BNE, Laborum o Empleos Públicos y Vercel está actualizado con `PROXY_SECRET` configurado, Vercel puede atender el respaldo.
3. Solo acepta destinos `http`/`https` hacia hosts permitidos (si no, `400`/`403`), reenvía con headers de navegador y tiene un timeout upstream de 15 s.

En el bot:

```bash
FALLBACK_PROXY_URL=https://<proyecto>.vercel.app/api
FALLBACK_PROXY_TOKEN=<el mismo valor que PROXY_SECRET en Vercel>
```

En local déjalos vacíos (igual que `JOB_PROXY_*`).

## Operación y troubleshooting

- **LinkedIn devuelve `429`**: la API guest aplicó rate limit; el ciclo de ese portal se omite y el bot sigue. Si persiste, revisa el proxy (`fallback`/`always`) o la frecuencia (`CHECK_INTERVAL_MINUTES`).
- **ChileTrabajos tarda o agota el tiempo directo**: es esperable en algunos despliegues; por eso su defecto es `always` vía Worker. Sin Worker, activa el portal solo donde la conexión directa funcione.
- **Computrabajo falla pese a tener `JOB_PROXY_*` correcto**: si `FALLBACK_PROXY_*` está configurado, Computrabajo va directo por el respaldo de Vercel y no por el Worker. Revisa `PROXY_SECRET`/`ALLOWED_HOSTS` en Vercel (un `401` suele ser token distinto entre `FALLBACK_PROXY_TOKEN` y `PROXY_SECRET`) antes que la configuración del Worker.
- **El bot no arranca tras editar un JSON**: `data.Load` valida los catálogos al inicio y aborta indicando el archivo/problema. Corrige el JSON (ver [portales-y-datos.md](portales-y-datos.md)) y reinicia.
- **Avisos duplicados tras reiniciar**: suele significar que `DB_PATH` no apunta al volumen persistido (`/app/data` en Docker). Verifica `data/jobs.db` (y los `-wal`/`-shm`) dentro del volumen.
- **Un portal aparece pausado (⏸️)**: todas las ubicaciones del servidor quedan fuera de su cobertura. Revisa `/list-portals` y ajusta ubicaciones con `/add-location` o quita el portal con `/remove-portal`.
- **El bot no arranca por configuración LLM**: algún proveedor declarado en `LLM_CHAIN` tiene `KIND` distinto de `openai_compat`/`gemini`, falta `MODEL` o `BASE_URL` en `openai_compat`, o `SUPPORTS_PDF`/presupuestos/modo no son válidos. El log de arranque indica la variable; si quieres desactivar el LLM, deja `LLM_CHAIN` vacía.
- **Perfiles de keywords quedan pendientes**: revisa el presupuesto diario (`KEYWORD_PROFILE_DAILY_BUDGET`), el límite horario por servidor y los logs de cooldown/cuota del proveedor. Al agotarse la cuota diaria o el presupuesto, el perfil queda `pending` y se reintenta automáticamente al cambiar el día UTC; no requiere reiniciar.
- **Ofertas dudosas en zona gris**: con `RELEVANCE_JUDGE_MODE=shadow` no se descartan (solo se loguea el veredicto); con `enforce` se descartan las `relevant=false` y, si el juez falla o se agota la cuota diaria, se aplica la política determinista por defecto (permitir). El modo `off` nunca llama al juez. Revisa `Shadow judge verdict` y los contadores `gray_zone_allowed`/`gray_zone_skips` del flush.
- **Presupuesto del juez agotado**: `RELEVANCE_JUDGE_DAILY_BUDGET` limita cada servidor y `RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET` limita el total diario del bot. Al agotarse cualquiera, las ofertas grises no resueltas usan el fallback determinista; las entradas de caché no consumen llamadas.
- **Logs**: `LOG_LEVEL=DEBUG` en local/entorno de staging da el detalle de scrapers y del monitor; `WARNING`/`ERROR` van a stderr según `internal/config/logging.go`.
- **Limpieza automática**: las filas de `notified_jobs` se purgan a las 25 h (`NotifiedRetentionHours`) y la caché del juez de relevancia (`relevance_judge_cache`) a los 7 días (`RelevanceCacheRetentionHours`), en cada ciclo del monitor; no requiere cronjobs externos.