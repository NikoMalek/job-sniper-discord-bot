# Job Sniper Discord Bot

Bot multi-servidor para detectar vacantes recientes de LinkedIn, ChileTrabajos,
Computrabajo, Get on Board, FirstJob, Trabajando.com, Freehire, BNE, Laborum y Empleos Públicos, y publicarlas en un canal de Discord.

## Requisitos

- Go 1.27 o superior (o Docker)
- Una aplicación/bot de Discord con el scope `bot` y `applications.commands`
- Permisos `View Channel`, `Send Messages`, `Embed Links` y `Use Slash Commands`

## Desarrollo local

```powershell
go mod download
Copy-Item .env.example .env
go run ./cmd/jobsniper
```

Completa `DISCORD_BOT_TOKEN` en `.env`. `DB_PATH` usa `data/jobs.db` por
defecto y `CHECK_INTERVAL_MINUTES` usa 5 minutos. `LOG_LEVEL` controla el
detalle de los logs (`DEBUG`, `INFO`, `WARNING`, `ERROR`); por defecto `INFO`.
Las variables opcionales del proxy (`JOB_PROXY_URL`, `JOB_PROXY_TOKEN` y
`JOB_PROXY_MODE`) se explican en la sección [Proxy opcional para
portales](#proxy-opcional-para-portales). Para pruebas locales, usa
`JOB_PROXY_MODE=off` y deja vacías la URL y el token del proxy.

Para compilar un binario:

```powershell
go build -o bin/jobsniper.exe ./cmd/jobsniper
.\bin\jobsniper.exe
```

## Pruebas

```powershell
go vet ./...
go test ./...
```

En Linux/CI también se ejecuta con detector de carreras:

```bash
go test -race ./...
```

## Docker

```powershell
docker build -t job-sniper-bot .
docker run --env-file .env -v ${PWD}/data:/app/data job-sniper-bot
```

La imagen usa un build multi-stage de Go con `CGO_ENABLED=0` y una imagen final
pequeña. Monta `/app/data` para persistir la base SQLite; `DB_PATH` conserva el
mismo comportamiento por defecto (`data/jobs.db`).

## Proxy opcional para portales

El proyecto incluye un Worker en
[`worker/job-sniper-proxy.js`](worker/job-sniper-proxy.js), diseñado para
desplegarse en Cloudflare Workers y actuar como proxy de salida hacia los
portales de empleo. Esto permite que un servidor o plataforma de despliegue (un VPS, un PaaS, etc.)
pueda consultar sitios a los que no llega directamente o cuya IP bloquea las peticiones.

El comportamiento actual es:

- **ChileTrabajos**: usa el Worker siempre cuando el proxy está configurado,
  porque la plataforma donde se ejecuta el bot puede sufrir timeouts al
  conectarse directamente.
- **LinkedIn**: intenta conectarse directamente y usa el Worker como fallback
  si recibe un bloqueo o un error temporal, como `429`.
- **Get on Board**: igual que LinkedIn, intenta directo y usa el Worker como
  fallback si la API pública falla o bloquea la petición.
- **Computrabajo**: igual que LinkedIn, intenta directo y usa el Worker como
  fallback; si el proxy de respaldo (Vercel) está configurado, va directo por él (ver abajo).
- **FirstJob**: igual que LinkedIn y Computrabajo, intenta directo y usa el
  Worker como fallback.
- **Trabajando.com**: igual que LinkedIn, intenta directo y usa el Worker como
  fallback.
- **Freehire**: igual que LinkedIn y Get on Board, intenta directo y usa el
  Worker como fallback.
- **BNE**: igual que LinkedIn, intenta directo y usa el Worker como fallback.
- **Laborum**: igual que LinkedIn, intenta directo y usa el Worker como
  fallback.
- **Empleos Públicos**: igual que LinkedIn, intenta directo y usa el Worker como
  fallback.

El Worker reenvía peticiones `GET` y `POST` hacia los hosts permitidos y requiere
un token compartido con el bot. `ALLOWED_HOSTS` acepta hosts exactos y
comodines de subdominio como `*.computrabajo.com`, que cubre todos los países
del portal. Para FirstJob se permiten `firstjob.me` y `www.firstjob.me`, para
Get on Board `www.getonbrd.com`, para Trabajando.com `www.trabajando.cl`, para
Freehire `freehire.me`, para BNE `www.bne.cl`, para Laborum `www.laborum.cl` y para
Empleos Públicos `www.empleospublicos.cl`.

### Modos

| `JOB_PROXY_MODE` | Comportamiento |
|---|---|
| vacío (automático) | Cada portal usa su modo por defecto |
| `off` | Desactiva el proxy para todos los portales |
| `fallback` | Intenta directo y, si falla, reintenta por el Worker |
| `always` | Todo el tráfico del portal pasa por el Worker |

| Portal | Modo por defecto |
|---|---|
| ChileTrabajos | `always` |
| LinkedIn | `fallback` |
| Computrabajo | `fallback` |
| Get on Board | `fallback` |
| FirstJob | `fallback` |
| Trabajando.com | `fallback` |
| Freehire | `fallback` |
| BNE | `fallback` |
| Laborum | `fallback` |
| Empleos Públicos | `fallback` |

Solo se proxean los hosts permitidos por cada scraper (`PROXY_HOSTS`) y el
Worker valida además su lista `ALLOWED_HOSTS`. Si el Worker no está
configurado (falta URL o token), todo funciona directo como antes.

### Configurar el bot

```powershell
JOB_PROXY_URL=https://<nombre>.<subdominio>.workers.dev
JOB_PROXY_TOKEN=<el mismo valor del Secret>
JOB_PROXY_MODE=
```

En un entorno desplegado (VPS, contenedor, etc.), `JOB_PROXY_MODE` vacío deja el
modo automático por portal. También se puede usar `fallback` o `always` para
forzar un comportamiento común.

### Proxy de respaldo en Vercel

Además del Worker, el proyecto incluye una función Go en [`proxy/api/index.go`](proxy/api/index.go) (módulo aparte en `proxy/go.mod`), desplegable en Vercel y pensada como respaldo. El bot la usa si configuras:

```powershell
FALLBACK_PROXY_URL=https://<proyecto>.vercel.app/api
FALLBACK_PROXY_TOKEN=<token>
```

Comportamiento (`requestTargets` en `internal/httpclient/httpclient.go`):

- **Computrabajo**: si el respaldo está configurado, va directo por él (tiene precedencia sobre `JOB_PROXY_MODE`).
- **Resto de portales**: se intenta primero según `JOB_PROXY_MODE` y el respaldo queda como último recurso.
- Si `FALLBACK_PROXY_URL`/`FALLBACK_PROXY_TOKEN` están vacíos, este proxy no se usa y el comportamiento anterior no cambia.

En Vercel, configura el Root Directory del proyecto en `proxy/`, el secreto `PROXY_SECRET` (debe coincidir con `FALLBACK_PROXY_TOKEN`; si no lo defines, la función no exige token) y, opcionalmente, `ALLOWED_HOSTS` (por defecto, los mismos hosts que el Worker). La función solo acepta URLs `http`/`https` hacia hosts permitidos y responde en 15 s como máximo.

En **local**, donde normalmente la conexión directa sí funciona, por ende se
debe configurar así:

```powershell
JOB_PROXY_URL=
JOB_PROXY_TOKEN=
JOB_PROXY_MODE=off
FALLBACK_PROXY_URL=
FALLBACK_PROXY_TOKEN=
```

Así las pruebas locales nunca pasan por ningún proxy.

## Relevancia de ofertas y LLM opcional

El bot funciona al 100% sin configurar ningún proveedor LLM: las reglas
deterministas de Go y las cachés locales de SQLite son la base. `LLM_CHAIN` es
opcional y solo mejora los perfiles de keywords y el juez de la zona gris.

### Zonas de relevancia (`verde` / `gris` / `roja`)

Cada grupo de vacantes se evalúa contra las keywords del servidor y se clasifica
en una de tres zonas (observable en los logs con `match_zone`, `match_keyword`,
`match_field` y `match_snippet`):

- **Verde**: coincidencia confiable, se publica siempre. Ocurre con una keyword
  de peso alto (o no marcada como baja/requiere contexto) en el título o fuera
  de texto corporativo, o con **2 o más keywords distintas válidas** en la
  vacante.
- **Gris**: coincidencia ambigua; por defecto se permite publicar, salvo que el
  juez de relevancia decida lo contrario (ver más abajo). Ocurre con una única
  keyword de peso bajo o que requiere contexto (por ejemplo `it`, `ti`, `qa` o
  términos genéricos como `desarrollo` o `soporte`), o con una keyword ambigua
  encontrada en el título.
- **Roja**: no hay coincidencia válida o fue descartada; no se publica. Incluye
  coincidencias que solo aparecen en el cierre corporativo/Diversidad e
  Inclusión, el pronombre inglés `it` y los títulos vetados para alertas junior.

Reglas deterministas implementadas:

- La heurística base en Go asigna `high`/`normal` a frases de varias palabras,
  `low`/`context_required` a términos de hasta 3 caracteres o al catálogo de
  términos genéricos (`internal/data/relevance_cues.json`), y `medium`/`normal`
  al resto. El perfilador puede ajustar peso (`low`/`medium`/`high`) y política
  (`normal`/`context_required`/`title_only`) por servidor.
- Los alias multipalabra del título exigen que **todas** sus palabras aparezcan
  (ya no se acepta un solapamiento parcial de 50 %); por ejemplo
  `"software engineer"` no coincide con un título que solo dice `"engineer"`.
- La detección de cierres corporativos/D&I usa
  `internal/data/relevance_cues.json` y descarta coincidencias aisladas en
  párrafos de cierre. Las menciones negadas en la descripción
  (`internal/data/negation_cues.json`) se ignoran y `it` se protege contra
  falsos positivos como pronombre en texto en inglés.
- `/alert-role` con un perfil junior (por nombre del rol o porque todas sus
  keywords son junior como `junior`, `jr`, `trainee`, `sin experiencia`,
  `primer empleo` o `titulado`) aplica un veto de seniority en el título
  (`senior`, `sr`, `staff`, `principal`, `lead`, `jefe/a`, `gerente`,
  `manager`, `director/a`, `arquitecto/a`, `coordinador/a`, `subgerente`,
  `head`; `semi senior`/`semi sr` quedan exceptuados). Esas frases multipalabra
  también se buscan en la descripción respetando las negaciones. El catálogo
  editable es `internal/data/seniority_cues.json`.

### Notas en `/list-keywords`

- Si existe un perfil asentado (`llm_ready` o `heuristic`) que coincide con el
  hash de las keywords actuales, la respuesta muestra arriba
  `**Perfil detectado:** <resumen>`.
- Cada keyword aparece como `• \`keyword\` — *nota*` con su peso en español
  (`alta`, `media` o `baja`). Si la política no es `normal`, se agrega al lado:
  `requiere contexto` o `solo en el título`. Ejemplos: `desarrollo` — *baja ·
  requiere contexto*, `it` — *baja · requiere contexto*; `normal` no agrega
  texto.
- Mientras la evaluación detallada con LLM esté en cola se muestra
  `⏳ _Evaluación detallada pendiente…_`.
- El contenido se pagina con botones si supera los 2000 caracteres de Discord y
  no realiza llamadas LLM.

Al agregar o quitar keywords con `/add-keyword` o `/remove-keyword`, el cambio
real marca el perfil como pendiente en SQLite de forma local e inmediata (nunca
bloquea el comando ni llama al LLM). El perfilador agrupa ediciones rápidas con
un debounce de 90 s por defecto, evalúa hasta 3 servidores pendientes por ciclo
del monitor y guarda el resultado en caché:

- Caché global por término normalizado en `keyword_term_scores`: si varios
  servidores usan `backend`, se evalúa una sola vez. Solo los términos nuevos se
  envían como `new_terms`; los ya cacheados van como contexto.
- Caché por hash de keywords ordenadas + versión de perfil: volver a la misma
  lista cuesta 0 llamadas.
- Límite global diario de llamadas exitosas (`KEYWORD_PROFILE_DAILY_BUDGET`,
  defecto 20), límite por servidor en ventana móvil de 1 hora
  (`KEYWORD_PROFILE_GUILD_HOURLY_LIMIT`, defecto 5).
- Cola persistente `pending`/`failed`: al agotarse el presupuesto diario o la
  cuota del proveedor, el perfil se reprograma para el siguiente inicio de día
  UTC y se retoma automáticamente; al arrancar se encolan servidores sin perfil
  o con keywords desactualizadas (backfill escalonado).
- Ante respuesta inválida o LLM no disponible cae a la heurística local; ante
  un fallo transitorio conserva la base heurística y reintenta tras el debounce.

Variables de entorno (vacías o ausentes usan el valor por defecto; un valor
inválido impide arrancar):

| Variable | Defecto | Descripción |
|---|---|---|
| `KEYWORD_PROFILE_DAILY_BUDGET` | `20` | Llamadas LLM exitosas por día UTC para perfiles de keywords. |
| `KEYWORD_PROFILE_DEBOUNCE_SECONDS` | `90` | Segundos de agrupación por servidor antes de evaluar con LLM (entero positivo). |
| `KEYWORD_PROFILE_GUILD_HOURLY_LIMIT` | `5` | Llamadas LLM por servidor en una hora móvil. |

### Juez de relevancia de la zona gris

Solo evalúa las ofertas de servidor que quedaron en zona gris; no interviene en
las alertas por rol. Las ofertas dudosas de cada envío por servidor se agrupan
en una sola evaluación por lote (hasta `RELEVANCE_JUDGE_MAX_BATCH`, defecto 10,
ofertas únicas sin caché por llamada LLM). El prompt incluye el resumen del
servidor, las keywords con su nota y, por oferta, título, empresa y un extracto
compacto de hasta ~700 caracteres centrado en la coincidencia.

- La caché SQLite se indexa por hash del contenido de la vacante (título,
  empresa, ubicación y descripción normalizados, sin portal ni URL, para que
  republicaciones compartan entrada) y hash de keywords. Las entradas se purgan
  automáticamente a los 7 días junto con la limpieza periódica del monitor.
- Hay un límite diario por servidor
  (`RELEVANCE_JUDGE_DAILY_BUDGET`, defecto 300) y otro global compartido por
  todos los servidores (`RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET`, defecto 300).
  Ambos cuentan llamadas LLM exitosas, no ofertas; una llamada puede evaluar
  hasta `RELEVANCE_JUDGE_MAX_BATCH` ofertas grises. Si se agota un límite, falla
  el LLM o la respuesta JSON no es válida, se usan los veredictos en caché
  disponibles y el resto cae a la política determinista (permitir por defecto).
- Modos (`RELEVANCE_JUDGE_MODE`, vacío = `shadow`):
  - `off`: no llama al juez; aplica la política determinista.
  - `shadow`: evalúa y registra en logs `Shadow judge verdict` con
    `relevant`, `confidence`, `reason`, `from_cache` y `provider`, sin alterar
    el envío. Es el modo recomendado para medir precisión primero.
  - `enforce`: publica las ofertas con `relevant=true`, descarta las
    `relevant=false` y, si no hay veredicto (error, cuota agotada o sin LLM),
    vuelve a la política determinista de permitir.

| Variable | Defecto | Descripción |
|---|---|---|
| `RELEVANCE_JUDGE_MODE` | `shadow` | `off`, `shadow` o `enforce`; un valor inválido impide arrancar. |
| `RELEVANCE_JUDGE_DAILY_BUDGET` | `300` | Llamadas LLM del juez por servidor y día UTC. |
| `RELEVANCE_JUDGE_GLOBAL_DAILY_BUDGET` | `300` | Límite total de llamadas LLM del juez por día UTC entre todos los servidores. |
| `RELEVANCE_JUDGE_MAX_BATCH` | `10` | Máximo de ofertas dudosas por llamada LLM. |

### `LLM_CHAIN` y proveedores

`LLM_CHAIN` es una lista de IDs separados por comas en orden de prioridad y
fallback. Cada ID se configura con `LLM_<ID>_KIND`, `LLM_<ID>_MODEL`,
`LLM_<ID>_API_KEY`, `LLM_<ID>_SUPPORTS_PDF` y, para proveedores compatibles con
OpenAI, `LLM_<ID>_BASE_URL` (en Gemini es opcional y usa
`https://generativelanguage.googleapis.com` por defecto). Tipos soportados:
`openai_compat` (`/chat/completions` con Bearer) y `gemini`
(`generateContent` con `x-goog-api-key` en header, nunca en la URL). La clave
nunca se imprime en logs ni errores.

`LLM_<ID>_THINKING` es opcional y acepta `true` o `false`. Si falta o queda
vacía, no se envía ningún parámetro de thinking. Actualmente se admite en
proveedores `openai_compat` que soporten `chat_template_kwargs.enable_thinking`.

- Si `LLM_CHAIN` está vacía o ausente, el bot arranca y funciona solo con
  heurística; las entradas declaradas se validan al arrancar y un error de
  configuración impide iniciar.
- Cada proveedor tiene circuit breaker: tras 2 fallos reintentables
  consecutivos (`429`, `408`, `5xx` o error de red) entra en cooldown de
  1 min → 5 min → 15 min (respeta `Retry-After` con tope de 15 min); si el
  error indica cuota diaria agotada (`RESOURCE_EXHAUSTED`/`quota`) queda
  bloqueado hasta el siguiente inicio de día UTC. Las llamadas usan timeout de
  20 s y límite de 2 MiB de respuesta.
- `LLM_CV_CHAIN` se parsea con el mismo formato pero está reservado para el
  futuro analizador de CV/modo premium; el arranque actual solo carga
  `LLM_CHAIN`.
- Los controles de presupuesto y el circuit breaker son compartidos por los
  consumidores a través de `internal/llm/`.

Ver `.env.example` para los placeholders sin secretos.

## Contribuir
Los aportes son bienvenidos. Lee [CONTRIBUTING.md](CONTRIBUTING.md) para ver el flujo de ramas, cómo probar cambios y qué tipos de aportes buscamos.

## Uso

Al unirse a un servidor, el
bot envía una guía con los comandos principales.

Todos los comandos requieren `Manage Server` por defecto. Para dar acceso a un
rol o usuario concreto, usa Ajustes del servidor → Integraciones → Job Sniper.
La guía de bienvenida también lo indica.

Comandos:

- `/help`: muestra los pasos iniciales, la configuración avanzada y los
  comandos para consultar el estado del bot.
- `/set-channel`: selecciona el canal de avisos.
- `/set-location`: reemplaza tus ubicaciones por una sola, usando el formato
  estándar (ver [Ubicaciones](#ubicaciones)).
- `/add-location` y `/remove-location`: agrega o quita ubicaciones. Se pueden
  guardar hasta 3 y se combinan con lógica OR. Si quitas la última, quedan
  **0/3**: `Worldwide` se usa solo por defecto, sin contar como ubicación
  guardada.
- `/set-max-age`: define cuántas horas hacia atrás buscar, desde 10 minutos
  (0.1667 horas) hasta 24 horas. Por ejemplo `0.5` son 30 minutos. FirstJob no
  aplica este ajuste porque el portal no publica fechas; el aviso aparece en
  `/list-portals` y `/list-locations`.
- `/add-keyword` y `/remove-keyword`: administra los términos de búsqueda.
  `/add-keyword` acepta varias keywords separadas por comas, por ejemplo:
  `backend, frontend, python`. `/remove-keyword` acepta el mismo formato.
  El matching ignora keywords negadas en la descripción, por ejemplo
  `No buscamos necesariamente un experto`; si después aparece `buscamos un
  experto`, ese sí se considera un match. Los cambios reales de keywords marcan
  el perfil del servidor para actualizar sus notas sin bloquear el comando ni
  llamar al LLM de forma sincrónica.
- `/add-blacklist-company` y `/remove-blacklist-company`: ignora o reactiva
  empresas específicas, aceptando coincidencias parciales sin distinguir
  mayúsculas. `/remove-blacklist-company` sugiere las empresas guardadas en el
  servidor.
- `/add-blacklist-keyword` y `/remove-blacklist-keyword`: excluye o vuelve a
  permitir vacantes cuyo título contenga ciertas palabras clave (por ejemplo
  `practicante, docente`), normalizando mayúsculas y acentos. Acepta varias
  palabras separadas por comas. El comando tiene la opción **`incluir_alias`**:
  si eliges **Sí**, agrega automáticamente variantes comunes relacionadas (por
  ejemplo, `practica` agrega también `practicante`, `pasante`, `intern`,
  `trainee`, etc.); si eliges **No**, solo se agregan las palabras indicadas.
  Los grupos de alias se pueden editar en
  `internal/data/blacklist_keyword_alias_groups.json`.
- `/add-blacklist-origin` y `/remove-blacklist-origin`: ignora o vuelve a
  permitir orígenes de portales agregadores como Freehire (por ejemplo
  `whatjobs, reddit, social`), aceptando coincidencias parciales normalizadas
  (sin distinguir mayúsculas, tildes ni emojis) y varios valores separados por
  comas. No afecta a portales directos sin origen.
- `/add-language` y `/remove-language`: configura idiomas permitidos,
  por ejemplo `español, inglés`. La lista aparece en `/list-keywords`.
- `/list-languages`: muestra los idiomas disponibles y los activos.
- `/add-portal` y `/remove-portal`: activa o desactiva portales de empleo
  (`linkedin`, `chiletrabajos`, `computrabajo`, `getonbrd`, `firstjob`,
  `trabajandocom`, `freehire`, `bne`, `laborum`, `empleospublicos`).
  Cada servidor debe conservar al menos uno activo. `/add-portal` sugiere solo
  los portales que aún no están activos y rechaza uno incompatible con las
  ubicaciones actuales, explicando cómo corregirlo. `/remove-portal` solo ofrece
  los portales configurados en el servidor, tanto activos (✅) como pausados (⏸️).
- `/list-portals`: muestra cada portal como `activo (✅)` o `pausado(⏸️)`, con la
  búsqueda resultante y su cobertura. Si la respuesta supera el límite de
  Discord, se divide en páginas navegables con botones **Anterior** y
  **Siguiente**.
- `/list-locations`: muestra las ubicaciones actuales, cómo se traducen en
  cada portal y los formatos aceptados.
- `/list-keywords`: muestra la configuración actual, incluidas las ubicaciones,
  los portales y su estado. También muestra el **Perfil detectado**, la nota de
  relevancia de cada keyword (`alta`/`media`/`baja` y política) y un aviso si la
  evaluación detallada está pendiente; ver
  [Relevancia de ofertas y LLM opcional](#relevancia-de-ofertas-y-llm-opcional).
- `/status`: muestra latencia, portales (con su estado) y número de avisos
  enviados.

### Zona Experimental

`/experimental` muestra la información y el estado del tracking por
servidor; usa `/experimental accion:activar` o `accion:desactivar` para cambiarlo.
Cuando está activa, se habilitan botones en los avisos que abren un **modal privado**
que contiene el enlace real, un selector `✅ Sí, postulé` / `❌ No, no aplica` y
un campo opcional de **Observación / debug** (este se guarda con el registro, pero
solo se muestra en `/debug`, ejemplos de uso: “el enlace no abrió”, “la oferta estaba en inglés” o
“busco solo ofertas en español”).
Al presionar **Ver oferta** la oferta queda registrada como `sin responder`;
al enviar el modal, esa misma fila pasa a `Postulado` u `Omitido` al responder. Si se cierra con la X/Escape, Discord no avisa
al bot y la oferta se mantiene como `sin responder`.

En el modo experimental aparecen cuatro
comandos adicionales, que se sincronizan solo en el servidor que activó la
función y desaparecen al desactivarla:

- `/snipers`: un único ranking del servidor con un resumen global y medallas
  (`🥇`, `🥈`, `🥉`) para el top 3; el resto se numera. Cada usuario muestra sus
  postulaciones y vistas, ordenado por postulaciones y, en empate, por vistas.
- `/applications`: muestra **solo tus** ofertas en una única lista ordenada de
  la más reciente a la más antigua, con los totales arriba y botones
  `◀ Anterior` / `Siguiente ▶` si hay más de una página. Cada línea incluye
  fecha y hora, título enlazado, empresa, portal y estado. La fecha y hora usan
  timestamps dinámicos de Discord (`<t:...:d> · <t:...:t>`), así que cada
  persona las ve en su propia hora local sin que el bot tenga que saber su zona.
- `/applications @user`: muestra **solo las ofertas de ese usuario**, con el
  mismo orden, totales, portal, hora y paginación.
- `/debug [source]`: lista las observaciones más recientes con fecha, usuario,
  portal, cargo enlazado, estado (*Postulado*, *Omitido* o *Sin responder*) y el texto dejado. El
  parámetro opcional `source` sugiere portales activos en el servidor (por
  ejemplo, `LinkedIn`).
- `/alert-role`: configura avisos adicionales que mencionan a un rol cuando una
  vacante coincide con sus palabras clave. El rol es el identificador de la
  regla: no hay nombre ni etiqueta extra. Subcomandos:
  - `/alert-role add rol:@junior keywords:junior, jr, trainee` crea la regla o
    **suma** palabras clave a una existente; nunca reemplaza lo anterior.
  - `/alert-role remove rol:@junior keywords:trainee` quita solo esas palabras.
  - `/alert-role clear rol:@junior` elimina la regla completa.
  - `/alert-role list` muestra cada `@rol` con sus palabras clave y el canal
    destino. Si no hay canal propio, indica que se enviará en el canal actual
    (`<#canal>`) y cómo cambiarlo con `/alert-role channel`.
  - `/alert-role channel canal:#avisos-roles` define un canal dedicado; si se
    omite `canal`, vuelve a usar el canal normal de avisos.

  El límite es de **10 roles por servidor** y **10 palabras clave por rol**. El
  aviso normal sigue llegando como siempre: si varios roles coinciden, se
  mencionan todos en un solo mensaje por canal destino, con texto adicional y
  menciones reales. No se repite el mismo aviso en otro canal. Si el rol
  configurado deja de existir, la regla se marca automáticamente como no
  disponible y deja de enviar avisos hasta que se corrija. Ejemplos: `@junior`
  con `junior, jr, trainee` (por nivel) y `@GoDevs` con `go, golang, backend go`
  (por tecnología/cargo). Las alertas de perfil junior rechazan títulos con
  seniority contradictoria (por ejemplo `Senior`, `Staff`, `Jefe` o `Gerente`;
  `Semi Senior` no se bloquea) y reconocen frases como `sin experiencia` o
  `primer empleo` en la descripción.

Con la Zona Experimental activada, el título de la tarjeta no es un enlace y la
descripción termina solo en `…`: la URL de la oferta está dentro del botón
**Ver oferta** (y de la sección “Disponible en” cuando hay varios portales).
Al desactivar el modo se restaura el formato original: título y `Ver más...`
enlazados a la oferta y sin botón. La interfaz de la zona experimental usa el
primer idioma configurado que el bot soporte, con `español` como respaldo.

## Ubicaciones

`/set-location` y `/add-location` aceptan un formato estándar:

| Formato | Ejemplo | Alcance |
|---|---|---|
| `Worldwide` | `Worldwide` | Cualquier modalidad, sin filtro geográfico |
| `Remoto` | `Remoto` | Solo ofertas remotas en todo el mundo |
| `Remoto, país` | `Remoto, Chile` | Remoto en un país |
| `País` | `Chile`, `España` | Todo el país |
| `Ciudad, país` | `Santiago, Chile` | Esa ciudad |

`Worldwide` es la ubicación por defecto: busca ofertas de cualquier modalidad
en todos los países, y cada portal aporta lo que puede. También se aceptan
`Todo el mundo`, `Global`, `Anywhere` y `Cualquier lugar` como alias.

- Se pueden guardar hasta **3** ubicaciones y se combinan con lógica **OR**.
- También se acepta una ciudad chilena sola (`Santiago`): se completa como
  `Santiago, Chile`, pero el formato recomendado es `ciudad, país`.
- Si el país no se reconoce (por ejemplo `Narnia`) o la modalidad no es válida
  (por ejemplo `online`), el bot pide corregirla y sugiere usar un país real,
  `Remoto` o `Worldwide`.
- Cada portal tiene su propia cobertura. Si **todas** las ubicaciones quedan
  fuera de la cobertura de un portal, ese portal queda **pausado (⏸️)** y se
  reactiva solo al volver a una ubicación compatible. `/list-portals`,
  `/list-keywords`, `/status` y `/list-locations` muestran ese estado.
- Por ejemplo, ChileTrabajos solo cubre Chile. Además ofrece 58 ciudades: si
  escribes una ciudad chilena que no está en esa lista, se busca todo Chile y
  se avisa; si hay una equivalencia (por ejemplo `Viña del Mar` →
  `Valparaíso`, `Providencia` → `Santiago`), se usa el bucket correspondiente
  y también se avisa.
- LinkedIn usa el nombre del país en inglés por dentro, pero el bot conserva y
  muestra lo que escribiste.

### Datos de países y ciudades

Los datos editables viven en JSON; permite agregar
países, alias o equivalencias de ciudades:

- `internal/data/countries.json`
  - `countries`: lista de `{ "code", "name_es", "name_en" }`.
  - `aliases`: pares `"texto que escribe el usuario": "CÓDIGO"`. Se normalizan
    mayúsculas y acentos, así que `"EE.UU."` o `"eeuu"` funcionan igual.
    También existe el código `CAM` (`Centroamérica`), porque FirstJob trata
    Centroamérica como una sola búsqueda regional.
- `internal/data/chiletrabajos_cities.json`
  - Lista de `{ "name", "bucket", "region", "aliases" }`.
  - `bucket` es el valor que usa ChileTrabajos para esa ciudad.
  - `aliases` agrega equivalencias, por ejemplo `"Viña del Mar"` dentro de
    `Valparaíso`.
- `internal/data/computrabajo_locations.json`
  - `default_country`: país usado con `Worldwide`, `Remoto` o ubicaciones no
    reconocidas (`CL` por defecto).
  - `countries`: por código ISO, `label`, `subdomain`, `aliases` y `locations`.
  - Cada `location` tiene `slug` (el segmento exacto que exige el portal),
    `label`, `region`, `city` y `aliases`. El `slug` se usa textualmente:
    `...-en-<slug>`, nunca se genera a partir de texto libre.
- `internal/data/firstjob_locations.json`
  - `default_country`: país usado con `Worldwide`, `Remoto` o ubicaciones no
    reconocidas (`CL` por defecto).
  - `countries`: por código, `label`, `country_id` (el valor exacto de
    `country[]`), `aliases`, `regions`, `note` y, solo para Centroamérica,
    `countries_covered` y `country_codes_covered`.
  - Cada `region` tiene `id` (el valor exacto de `region[]`), `label` y
    `aliases`. FirstJob no usa comunas ni ciudades: una ciudad se resuelve a
    una región cuando hay equivalencia y, si no, se busca todo el país.
  - `CAM` no tiene regiones: sus países se documentan en `countries_covered` y
    sus códigos ISO en `country_codes_covered`. Esos países también se pueden
    usar como ubicación y se agrupan en la misma búsqueda `country[]=cam`.
- `internal/data/trabajando_locations.json`
  - `regions`: lista de `{ "id", "label", "aliases" }` con los IDs exactos de
    las 16 regiones de Chile aceptados por el parámetro `region` de
    Trabajando.cl, junto con alias de ciudades y comunas que se resuelven a su
    región correspondiente.
- `internal/data/bne_locations.json`
  - `regions`: lista de `{ "id", "label", "aliases" }` con los IDs numéricos
    exactos de las 16 regiones de Chile aceptados por `idsRegion` en la API de
    BNE (`www.bne.cl`), junto con alias de ciudades y comunas que se resuelven
    a su región correspondiente.
- `internal/data/laborum_locations.json`
  - `regions`: lista de `{ "slug", "label", "aliases" }` con los slugs
    semánticos exactos de las 16 regiones de Chile aceptados por el filtro
    `provincia` en Laborum.cl (por ejemplo `chile|region-metropolitana`), junto
    con alias de ciudades y comunas.
- `internal/data/empleospublicos_locations.json`
  - `regions`: lista de `{ "value", "label", "aliases" }` con los nombres
    exactos de las 16 regiones de Chile aceptados por el parámetro `region` de
    `apiConvocatorias.ashx` en Empleos Públicos, junto con alias de ciudades y
    comunas.

Después de editar un JSON, reinicia el bot para que tome los cambios. Si el
JSON tiene un error (por ejemplo, un alias apunta a un país inexistente), el
bot falla al iniciar indicando el problema.

Cada servidor tiene sus propias ubicaciones, canal, keywords, portales e
historial de vacantes notificadas. El bot consulta las ofertas publicadas
durante las últimas 24 horas y evita reenviar la misma vacante del mismo
portal. El historial de avisos se purga automáticamente después de 25 horas y
la caché del juez de relevancia después de 7 días, para no llenar la base de
datos.

FirstJob es la excepción: el portal no publica fecha de publicación en el
listado, en el detalle, en su API ni en feeds (no hay `datePublished`,
`created_at`, `Last-Modified` ni parámetros de orden por fecha). Por eso no
puede aplicar `max_age` y solo evita duplicados por ID de aviso. El bot lo
indica en `/list-portals`, `/list-locations`, `/list-keywords` y `/status`.

Si una misma vacante aparece en varios portales dentro del mismo ciclo, se envía
un solo mensaje con un link por portal. Si aparece en otro portal en un ciclo
posterior, se envía de nuevo, porque puede ser el portal que más le interese al
servidor.

El filtro local prioriza coincidencias en el título, reconoce variantes como
`backend`/`back-end` y `ingeniero de software`/`software engineer` (en alias
multipalabra deben aparecer todas las palabras relevantes), y usa la
descripción como respaldo para términos técnicos. El resultado se clasifica en
zona `verde`, `gris` o `roja` según las reglas descritas en
[Relevancia de ofertas y LLM opcional](#relevancia-de-ofertas-y-llm-opcional).

La API guest de LinkedIn puede aplicar rate limits o modificar su HTML. En
caso de `429`, el ciclo se omite y el worker continúa ejecutándose.

ChileTrabajos se consulta con las mismas keywords y se puede activar con
`/add-portal` (por ejemplo `chiletrabajos`). Usa la fecha exacta del aviso para
respetar la antigüedad configurada, por lo que el primer ciclo puede tardar algo
más. Revisa hasta 5 páginas de 30 avisos por keyword; para términos de rol
normalmente basta la primera. Para ese portal conviene priorizar keywords de rol
(`backend`, `frontend`, `desarrollador`, `programador`, `fullstack`, `devops`,
`qa`) antes que términos genéricos como `informatica`.

Get on Board se puede activar con `/add-portal` usando `getonbrd`. Usa su API
pública (`https://www.getonbrd.com/api/v0/`), que no requiere token, y trae la
descripción completa y la empresa en la misma búsqueda, así que no necesita una
petición extra por aviso. La API no permite filtrar por país ni ciudad ni
ordenar por fecha: el bot revisa hasta 3 páginas de 50 resultados por keyword y
filtra localmente por antigüedad y ubicación. Cubre cualquier país, aunque su
catálogo se concentra en Latinoamérica y ofertas remotas. Para `Remoto` se
incluyen las remotas globales y las limitadas a un país; para `País` se incluyen
las presenciales de ese país y las remotas disponibles para él. Ignora los
avisos sin fecha. Consulta la API directamente y, si falla o bloquea la petición,
reintenta por el Worker del proxy (`fallback`).

ChileTrabajos **solo publica ofertas de Chile**. Si el servidor configura una
ubicación de otro país, el portal busca en todo Chile y `/add-portal` y
`/list-portals` muestran ese aviso.

Computrabajo se activa con `/add-portal` (`computrabajo`) y cubre los países
`cl`, `ar`, `mx`, `pe`, `co`, `ec`, `uy`, `ve`, `gt`, `cr`, `pa`, `do`, `sv`,
`hn`, `ni`, `bo` y `py`. **No admite texto libre para la ubicación**: cada país
tiene un catálogo de slugs exactos extraídos de sus propios filtros, guardado en
`internal/data/computrabajo_locations.json`.

El formato de la URL depende del país:

- **Chile y Perú**: `-en-<región>-en-<ciudad>`.
  `Santiago, Chile` → `-en-rmetropolitana-en-santiago-centro`;
  `Concepción, Chile` → `-en-biobio-en-concepcion`;
  `Trujillo, Perú` → `-en-la-libertad-en-trujillo`;
  `Lima, Perú` → `-en-lima-en-lima`.
- **México**: los slugs de ciudad son de un solo nivel e incluyen el contexto
  del estado. `Guadalajara, México` → `-en-guadalajara`;
  `Puebla, México` → `-en-puebla-ciudad`;
  `Miguel Hidalgo, México` → `-en-miguel-hidalgo`.
- **País solo** (`Chile`, `Perú`, `México`, ...): se usa el subdominio
  correspondiente sin filtro de ubicación, por ejemplo
  `pe.computrabajo.com/trabajo-de-python`.
- Con `Worldwide` o `Remoto` se busca en todo Chile por defecto; con
  `Remoto, México` se usa `mx.computrabajo.com`. Computrabajo no filtra por
  modalidad, así que esas búsquedas incluyen ofertas presenciales y remotas.
- Una ciudad que no esté en el catálogo de ese país no se convierte en slug:
  se busca en todo el país y `/list-portals` lo advierte. Un país sin portal
  (por ejemplo `España`) deja el portal **pausado (⏸️)**.

Lee hasta 3 páginas por keyword, filtra por la fecha de la tarjeta antes de
descargar cada aviso y usa el `JobPosting` del detalle para la descripción y la
empresa. Revisa `computrabajoMaxPages` y `computrabajoMaxDetails` en
`internal/scrapers/computrabajo.go`, y el JSON indicado arriba para agregar países,
regiones, ciudades o alias.

FirstJob se activa con `/add-portal` (`firstjob`) y cubre Chile (CL), Perú
(PE), Colombia (CO), México (MX), Argentina (AR), Ecuador (EC) y Centroamérica
(CAM, que agrupa Belice, Costa Rica, El Salvador, Guatemala, Honduras,
Nicaragua y Panamá). Los códigos de esos países también se aceptan como
ubicación y se agrupan en la misma búsqueda regional.

A diferencia de los otros portales, **no usa comunas ni ciudades**: filtra por
regiones con `country[]` y `region[]`. Los ids exactos viven en
`internal/data/firstjob_locations.json` y se pueden editar sin tocar Go:

- `Santiago, Chile` → `country[]=43&region[]=13` (Región Metropolitana de
  Santiago).
- `Lima, Perú` → `country[]=168&region[]=94`.
- `Bogotá, Colombia` → `country[]=47&region[]=119` (Cundinamarca).
- `Chile` → `country[]=43`, sin `region[]`.
- `Centroamérica` (o `Costa Rica`, `Guatemala`, ...) → `country[]=cam`, sin
  región; se busca en toda la región.
- Con `Worldwide` o `Remoto` se busca en Chile por defecto; con
  `Remoto, México` se usa `country[]=138`. FirstJob no filtra por modalidad,
  así que esas búsquedas pueden incluir ofertas presenciales.
- Una ciudad sin equivalencia regional se busca en todo el país y
  `/list-portals` lo advierte. Un país fuera del catálogo (por ejemplo
  `España`) deja el portal **pausado (⏸️)**.

Las URLs son `https://firstjob.me/ofertas?title=<keyword>&country[]=<id>` (con
`region[]=<id>` y `page=<n>` cuando aplica). Lee hasta 3 páginas por keyword y
hasta 25 detalles por ciclo. **FirstJob no publica fecha de publicación**, así
que no se aplica `max_age`: el control de duplicados se hace por id de aviso
(`knownJobIDs`) y el embed muestra «Fecha no disponible». Para ampliar
países, regiones o equivalencias, edita el JSON indicado arriba; los límites
están en `internal/scrapers/firstjob.go`.

Trabajando.com se activa con `/add-portal` (`trabajandocom`) y **solo cubre
ofertas de Chile** (`www.trabajando.cl`). Consulta su API JSON de búsqueda
(`/api/searchjob`) ordenada por fecha de publicación (`orden=FECHA_PUBLICACION`)
con fecha y hora exactas en hora de Chile (`America/Santiago`), por lo que
filtra por `max_age` antes de descargar cada detalle (`/api/ofertas/<id>`):

- Filtra por región de Chile usando el catálogo editable en
  `internal/data/trabajando_locations.json` (por ejemplo, `Santiago, Chile` o
  `Providencia, Chile` → `region=1`; `Viña del Mar, Chile` → `region=6`;
  `Concepción, Chile` → `region=9`). Una ciudad no reconocida se busca en todo
  Chile y `/list-portals` lo advierte.
- Soporta filtro nativo de modalidad remota mediante `jornadas=9`
  (*Teletrabajo*) cuando la ubicación es `Remoto` o `Remoto, Chile`.
- Con `Worldwide` o `Chile` busca en todo Chile sin filtro de modalidad.
- Si el servidor solo tiene ubicaciones fuera de Chile (por ejemplo `España`),
  el portal queda **pausado (⏸️)**.
- Lee hasta 3 páginas de 15 avisos por keyword y hasta 25 detalles por ciclo;
  para evitar ruido del buscador de Trabajando.cl (que aplica *stemming* y
  busca en toda la descripción), filtra los avisos exigiendo coincidencia de
  las palabras clave (o sus alias) en el **título** antes de descargar cada
  detalle. Los límites están en `internal/scrapers/trabajandocom.go`.

Freehire se activa con `/add-portal` (`freehire`) y **cubre cualquier país**
(`freehire.me`), con foco en empleos tecnológicos y corporativos recopilados
directamente desde sistemas ATS (Greenhouse, Lever, Ashby, Workday, etc.) y
portales remotos:

- Consulta su API pública `GET /api/v1/jobs/search` sin token, ordenada por
  fecha exacta de publicación (`sort=posted_at`, en UTC), trayendo el resumen y
  la descripción completa en la misma búsqueda (sin peticiones extra de
  detalle).
- Soporta filtros nativos de país por código ISO (`countries=cl`, etc., más
  Centroamérica) y modalidad remota (`work_mode=remote`). Cuando se configura
  una ciudad (por ejemplo `Santiago, Chile`), consulta por país en la API y
  filtra por ciudad localmente (incluyendo ofertas sin ciudad informada y
  remotas disponibles para ese país).
- Descarta vacantes cerradas (`closed_at`) y avisos marcados como republicados
  con frescura artificial (`reality.fake_freshness`).
- Lee hasta 3 páginas de 50 resultados por keyword, deteniendo la paginación en
  cuanto alcanza ofertas más antiguas que `max_age`. Los límites están en
  `internal/scrapers/freehire.go`.

BNE (Bolsa Nacional de Empleo) se activa con `/add-portal` (`bne`) y **solo
cubre ofertas de Chile** (`www.bne.cl`). Consulta su API JSON pública
(`POST /api/ofertas/busqueda`), que devuelve la descripción completa, empresa,
ubicación y fecha de publicación en la misma búsqueda (sin peticiones extra de
detalle):

- Filtra por región de Chile usando el catálogo editable en
  `internal/data/bne_locations.json` (por ejemplo, `Santiago, Chile` o
  `Providencia, Chile` → región `378`; `Viña del Mar, Chile` → `375`;
  `Concepción, Chile` → `384`). Una ciudad no reconocida se busca en todo Chile
  y `/list-portals` lo advierte.
- BNE no ofrece un filtro nativo de modalidad remota: con `Worldwide`, `Chile`,
  `Remoto` o `Remoto, Chile` busca en todo Chile.
- Si el servidor solo tiene ubicaciones fuera de Chile (por ejemplo `España`),
  el portal queda **pausado (⏸️)**.
- **Precisión de fecha**: BNE solo publica fecha calendario (`YYYY-MM-DD`, sin
  hora), por lo que `max_age` filtra por fecha en hora de Chile
  (`America/Santiago`) y el embed muestra la fecha (por ejemplo `10 dic 2026`).
- Lee hasta 3 páginas de 20 avisos por keyword. Los límites están en
  `internal/scrapers/bne.go`.

Laborum se activa con `/add-portal` (`laborum`) y **solo cubre ofertas de
Chile** (`www.laborum.cl`). Consulta su API JSON (`POST /api/avisos/searchV2`)
ordenada por fecha (`sort=RECIENTES`), que devuelve en una misma búsqueda la
descripción completa, empresa, logo y fecha/hora exacta en hora de Chile
(`America/Santiago`), sin peticiones extra de detalle:

- Filtra por región de Chile usando el catálogo editable en
  `internal/data/laborum_locations.json` (por ejemplo, `Santiago, Chile` o
  `Providencia, Chile` → `chile|region-metropolitana`; `Viña del Mar, Chile` →
  `chile|region-v`; `Concepción, Chile` → `chile|region-viii`). Una ciudad no
  reconocida se busca en todo Chile y `/list-portals` lo advierte.
- Soporta filtro nativo de modalidad remota mediante `modalidad_trabajo=remoto`
  cuando la ubicación es `Remoto` o `Remoto, Chile`.
- Con `Worldwide` o `Chile` busca en todo Chile sin filtro de modalidad.
- Si el servidor solo tiene ubicaciones fuera de Chile (por ejemplo `España`),
  el portal queda **pausado (⏸️)**.
- Lee hasta 3 páginas de 20 avisos por keyword y filtra localmente con fecha y
  hora exactas según `max_age`. Los límites están en
  `internal/scrapers/laborum.go`.

Empleos Públicos se activa con `/add-portal` (`empleospublicos`) y **solo cubre
convocatorias del Estado de Chile** (`www.empleospublicos.cl`). Consulta su API
JSON pública (`/apiConvocatorias.ashx?status=Abierta&sort=recent`) por keyword y
región:

- Filtra por región de Chile usando el catálogo editable en
  `internal/data/empleospublicos_locations.json` (por ejemplo,
  `Santiago, Chile` o `Providencia, Chile` → `Región Metropolitana de Santiago`;
  `Viña del Mar, Chile` → `Región de Valparaíso`; `Concepción, Chile` →
  `Región del Biobío`). Una ciudad no reconocida se busca en todo Chile y
  `/list-portals` lo advierte.
- Con `Worldwide`, `Chile`, `Remoto` o `Remoto, Chile` busca en todo Chile (el
  portal no tiene filtro de modalidad remota, por lo que incluye convocatorias
  presenciales y lo advierte en `/list-portals`).
- Si el servidor solo tiene ubicaciones fuera de Chile (por ejemplo `España`),
  el portal queda **pausado (⏸️)**.
- El portal solo publica la **fecha de inicio** sin hora exacta (en hora de
  Chile, `America/Santiago`), por lo que `max_age` se evalúa por fecha
  calendario antes de descargar detalles y el embed muestra la fecha (por
  ejemplo, `11 dic 2026`).
- Lee hasta 3 páginas de 20 convocatorias por keyword y hasta 25 detalles por
  ciclo para extraer el *Objetivo del cargo* (para convocatorias que redirigen a
  sitios externos del Estado, usa el resumen estructurado de la API con
  ministerio, área, renta bruta y fecha de cierre). Los límites están en
  `internal/scrapers/empleospublicos.go`.

### Probar un portal sin Discord

Para probar un scraper en local sin levantar el bot, crea un archivo temporal
`cmd/scrapetest/main.go` (no lo incluyas en commits) y ejecútalo con `go run`:

```go
package main

import (
	"context"
	"fmt"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/scrapers"
)

func main() {
	scraper := scrapers.NewComputrabajoScraper(scrapers.ComputrabajoOptions{})

	jobs, err := scraper.FetchJobs(
		context.Background(),
		[]string{"python"},
		"Santiago, Chile",
		24,
		map[string]struct{}{},
	)
	if err != nil {
		panic(err)
	}
	for _, job := range jobs {
		fmt.Println(job.PublishedAt, "|", job.Company, "|", job.Title, "|", job.URL)
	}
	fmt.Println("total:", len(jobs))
}
```

```powershell
go run ./cmd/scrapetest
```

Cambia el constructor (`NewChileTrabajosScraper`, `NewLinkedInScraper`,
`NewComputrabajoScraper`, `NewGetOnBoardScraper`, `NewFirstJobScraper`,
`NewTrabajandoScraper`, `NewFreehireScraper`, `NewBNEScraper`, `NewLaborumScraper` o `NewEmpleosPublicosScraper`, cada uno con su `...Options{}` vacío), la ubicación, las keywords y la antigüedad en
horas (cuarto argumento) según lo que quieras revisar. El último argumento son
los IDs de avisos ya conocidos. FirstJob ignora la antigüedad porque el portal
no publica fechas.


## Historial: de Python a Go

Job Sniper se escribió originalmente en Python y luego se migró a Go, manteniendo
los mismos comandos, reglas y base de datos. El código en Python se conserva como
referencia en la rama [`legacy/python`](https://github.com/NikoMalek/job-sniper-discord-bot/tree/legacy/python)
y en el tag [`v1.0-python`](https://github.com/NikoMalek/job-sniper-discord-bot/tree/v1.0-python).
La migración buscó aprovechar la concurrencia de Go y distribuir un único binario liviano.

## Licencia
Copyright (c) 2026 NikoMalek. Distribuido bajo la licencia AGPL-3.0. Ver [LICENSE](LICENSE).
