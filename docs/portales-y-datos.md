# Portales y datos

Referencia interna de los diez portales y de los catálogos JSON editables. El
comportamiento visible para el usuario (comandos, cobertura narrada, formatos de
ubicación) está en [README.md](../README.md); aquí va el detalle para tocar código.

## Contrato común (`internal/scrapers/scrapers.go`)

Todo scraper implementa la interfaz `Scraper`:

```go
type Scraper interface {
	Slug() string
	Source() string
	CoveredCountries() []string
	Covers(intent *locations.LocationIntent) bool
	PauseReason(intent *locations.LocationIntent) string
	Plan(intent *locations.LocationIntent) PortalPlan
	BeginCycle()
	FetchJobs(ctx context.Context, keywords []string, location string,
		maxAgeHours float64, knownJobIDs map[string]struct{}) ([]job.Job, error)
}
```

- `Slug` es el identificador estable guardado en BD (`guild_portals.source`); `Source` es el nombre visible.
- `BaseScraper` implementa el comportamiento por defecto de cobertura/plan: con `coveredCountries == nil` cubre todo país; si no, compara el código ISO del intent. `Plan` devuelve `Supported` o una `Reason` lista para mostrar (`pauseReason`).
- `FetchJobs` recibe **una** ubicación ya resuelta como texto, la ventana `maxAgeHours` y los IDs ya conocidos por el caller (clave para FirstJob, que no tiene fechas). Devuelve `job.Job` normalizados (`internal/job/job.go`).
- `Registry` (con `DefaultRegistry()` como singleton) mapea slug → scraper, conserva el orden de registro (`OrderedSlugs()`) como orden canónico compartido por bot y monitor, y se construye una vez en `cmd/jobsniper/main.go`; cada scraper recibe su `httpclient.Client` con su `ProxyMode`/`ProxyHosts`.
- Al agregar un portal hay que registrarlo en los mismos lugares donde aparecen los demás (búsqueda de un slug existente como `firstjob` es el mapa más rápido).

## Portales

| Slug | Fuente | Cobertura | Proxy por defecto | Límites en código | Notas |
|---|---|---|---|---|---|
| `linkedin` | LinkedIn | Todos (`nil`) | `fallback` | `linkedInMaxSearchPages=10` en `linkedin.go` | API guest; ante `429` se omite el ciclo. Hosts: `www.linkedin.com`, `cl.linkedin.com` |
| `chiletrabajos` | ChileTrabajos | Solo `CL` | `always` | `chileMaxPagesPerKeyword=5`, `chileMaxDetailsPerCycle=25` | Usa fecha exacta (hora de Chile) para respetar `max_age`; 30 avisos/página por keyword |
| `computrabajo` | Computrabajo | Países del catálogo (17: `cl ar mx pe co ec uy ve gt cr pa do sv hn ni bo py`) | `fallback`; directo por el respaldo si `FALLBACK_PROXY_*` está configurado | `computrabajoMaxPages=3`, `computrabajoMaxDetails=25` | **Sin texto libre**: usa `slug` exacto por país/ciudad (`*_locations.json`); host `*.computrabajo.com` |
| `getonbrd` | Get on Board | Todos (`nil`) | `fallback` | `getOnBoardMaxPages=3` (50/página) | API pública `https://www.getonbrd.com/api/v0/` sin token; filtra fecha/ubicación en local; ignora avisos sin fecha |
| `firstjob` | FirstJob | Catálogo: `CL PE CO MX AR EC CAM` | `fallback` | `firstJobMaxPages=3`, `firstJobMaxDetails=25` | **Sin fechas**: ignora `max_age`, deduplica por `knownJobIDs`; filtra por `country[]`/`region[]`, no por ciudad |
| `trabajandocom` | Trabajando.com | Solo `CL` | `fallback` | `trabajandoMaxPages=3`, `trabajandoMaxDetails=25` (15/página) | API `/api/searchjob` ordenada por fecha (`America/Santiago`); exige keyword en el **título** antes del detalle; filtro remoto nativo `jornadas=9` |
| `freehire` | Freehire | Todos (`nil`) | `fallback` | `freehireMaxPages=3` (50/página) | API pública `GET https://freehire.me/api/v1/jobs/search` sin token (`sort=posted_at`, `countries`, `work_mode=remote`); descarta cerradas y `fake_freshness`; ciudad filtrada localmente |
| `bne` | BNE | Solo `CL` | `fallback` | `bneMaxPages=3` (20/página, sin detalles extra) | API pública `POST /api/ofertas/busqueda` en `www.bne.cl` con descripción completa en búsqueda; filtra por región (`idsRegion`) y fecha calendario (`America/Santiago`, sin hora) |
| `laborum` | Laborum | Solo `CL` | `fallback` | `laborumMaxPages=3` (20/página, sin detalles extra) | API pública `POST /api/avisos/searchV2` (`x-site-id: BMCL`) ordenada por fecha (`sort=RECIENTES`, `America/Santiago`); descripción y logo incluidos; filtro remoto nativo `modalidad_trabajo=remoto` y región por `provincia` |
| `empleospublicos` | Empleos Públicos | Solo `CL` | `fallback` | `epMaxPages=3`, `epMaxDetails=25` (20/página) | API `GET /apiConvocatorias.ashx`; filtra por región exacta del catálogo (`empleospublicos_locations.json`) y fecha calendario (`America/Santiago`, sin hora); extrae *Objetivo del cargo* del detalle |

Constantes de slug/fuente/proxy viven al inicio de cada archivo en `internal/scrapers/`
(`<Portal>Slug`, `<Portal>Source`, `<Portal>ProxyMode`, `<Portal>ProxyHost(s)`).

## Catálogos JSON (`internal/data/`)

Se embeben con `//go:embed *.json` y los valida `data.Load`
(`internal/data/data.go`) al arrancar: cualquier referencia rota hace fallar el inicio.

| Archivo | Loader en Go | Contenido |
|---|---|---|
| `countries.json` | `countries.go` | `countries[]` (`code`, `name_es`, `name_en`) y `aliases` texto→código ISO (normaliza mayúsculas/acentos). `CAM` = Centroamérica (FirstJob) |
| `chiletrabajos_cities.json` | `chile_cities.go` | Ciudades chilenas: `name`, `bucket` (valor que usa el portal), `region`, `aliases` (p. ej. Viña del Mar → Valparaíso) |
| `computrabajo_locations.json` | `computrabajo.go` | `default_country` (def. `CL`) y `countries` por código: `label`, `subdomain`, `aliases`, `locations[]` con `slug` **exacto**, `label`, `region`, `city`, `aliases` |
| `firstjob_locations.json` | `firstjob.go` | `default_country` y `countries` por código: `label`, `country_id` exacto, `aliases`, `regions[]` (`id` exacto, `label`, `aliases`); `CAM` sin regiones, con `countries_covered`/`country_codes_covered` |
| `trabajando_locations.json` | `trabajando.go` | `regions[]` de Chile: `id` exacto (param. `region`), `label`, `aliases` de ciudades/comunas → región |
| `bne_locations.json` | `bne.go` | `regions[]` de Chile: `id` numérico exacto (`idsRegion`), `label`, `aliases` de ciudades/comunas → región |
| `laborum_locations.json` | `laborum.go` | `regions[]` de Chile: `slug` exacto (`provincia`, ej. `chile\|region-metropolitana`), `label`, `aliases` de ciudades/comunas → región |
| `empleospublicos_locations.json` | `empleospublicos.go` | `regions[]` de Chile: `value` exacto (param. `region` de `apiConvocatorias.ashx`), `label`, `aliases` de ciudades/comunas → región |
| `keyword_aliases.json` | `keywords.go` | Alias de palabras clave para matching (p. ej. variantes de roles) |
| `blacklist_keyword_alias_groups.json` | `keywords.go` | Grupos de alias para `/add-blacklist-keyword` con `incluir_alias` |
| `negation_cues.json` | `negation.go` | Por idioma: `negations` (frases), `direct` (negadores de una palabra) y `resets` (contraste/requerimiento positivo) para descartar matches negados en la descripción |

Tras editar cualquier JSON: `go test ./internal/data/...` y reiniciar el bot
(la validación de referencias corre en `data.Load`). Procedimiento paso a paso en la
skill `.opencode/skills/job-sniper-datos-ubicaciones/SKILL.md`.

En `negation_cues.json` se pueden agregar o quitar frases y marcadores sin tocar
Go. El guard se aplica solo al fallback de descripción de `MatchesKeyword`: una
frase de `negations` gobierna hasta 6 palabras después de ella; un `direct` solo
si está pegado a la keyword; un `resets` posterior reactiva el match. Estas
distancias viven en `internal/matching/negation.go`.

## Agregar un portal nuevo (checklist)

1. Crear `internal/scrapers/<portal>.go` tomando uno existente como plantilla e implementando la interfaz `Scraper` completa (con `options` + `New<P>Scraper`), respetando límites de páginas/detalles por ciclo.
2. Declarar slug, fuente, `ProxyMode` y `ProxyHosts`; registrar el scraper en `DefaultRegistry()` (`internal/scrapers/scrapers.go`) con su `httpclient.NewClient`.
3. Si el portal necesita catálogo, agregarlo a `internal/data/` (JSON + loader validador en `data.go`/`Load`) o reutilizar el de países.
4. Buscar un slug existente (p. ej. `firstjob`) en todo el repo y replicar el registro nuevo: comandos `internal/bot/` (`PortalChoices` sale del registry, pero onboarding/ayudas/listados pueden nombrar portales), `internal/store/` (defaults si aplica), `worker/job-sniper-proxy.js` y `proxy/api/index.go` (`ALLOWED_HOSTS`/`defaultAllowedHosts` por defecto en ambas implementaciones) y `site/` si se publicita.
5. Cubrir con tests `*_test.go` junto al scraper (replay de HTTP en `internal/httpclient/replay.go` cuando aplique) y probarlo sin Discord con el patrón `cmd/scrapetest` de [desarrollo.md](desarrollo.md) — sin commitear ese directorio.
6. Documentar su cobertura, filtros y limitaciones en `README.md` (sección del portal) y en la tabla de este documento.

## Formato estándar de ubicación (resumen)

`Worldwide`, `Remoto`, `Remoto, <país>`, `<país>`, `<ciudad>, <país>` (ver `internal/locations/parse.go`).
Hasta 3 por servidor, combinadas con OR; sin ninguna guardada se usa `Worldwide` por
defecto (no cuenta como ubicación guardada). Si todas las ubicaciones quedan fuera de
la cobertura de un portal, este se pausa (⏸️). Detalle completo y ejemplos en README, sección «Ubicaciones».