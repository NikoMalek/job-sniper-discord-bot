---
name: job-sniper-datos-ubicaciones
description: Editar los catálogos JSON de ubicaciones y alias en internal/data (countries, ciudades de ChileTrabajos, Computrabajo, FirstJob, Trabajando, BNE, Laborum, Empleos Públicos, alias de keywords) sin tocar Go, validando referencias y arranque. Usar cuando se pida agregar un país, ciudad, región, alias o equivalencia, o cuando el bot falle al iniciar por un JSON inválido.
---

# Job Sniper — Datos de ubicaciones y alias

Los catálogos viven en `internal/data/*.json`, se embeben con `//go:embed *.json`
y los valida `data.Load` (`internal/data/data.go`) al arrancar: una referencia rota
(alias a un país inexistente, código duplicado, etc.) hace que el bot **no inicie**.
Referencia de esquemas: `docs/portales-y-datos.md`. Comportamiento visible: `README.md`.

## Mapa archivo → loader

| Archivo | Loader (`internal/data/`) | Qué se edita ahí |
|---|---|---|
| `countries.json` | `countries.go` | Países (`code`, `name_es`, `name_en`) y `aliases` texto→código. `CAM` = Centroamérica |
| `chiletrabajos_cities.json` | `chile_cities.go` | `name`, `bucket` exacto que usa el portal, `region`, `aliases` |
| `computrabajo_locations.json` | `computrabajo.go` | Por país: `label`, `subdomain`, `aliases`, `locations[]` con `slug` **exacto** (nunca generado), `region`, `city` |
| `firstjob_locations.json` | `firstjob.go` | Por país: `country_id` exacto, `regions[]` con `id` exacto; `CAM` sin regiones (`countries_covered`, `country_codes_covered`) |
| `trabajando_locations.json` | `trabajando.go` | `regions[]` de Chile: `id` exacto del parámetro `region`, `aliases` ciudad/comuna→región |
| `bne_locations.json` | `bne.go` | `regions[]` de Chile: `id` numérico exacto (`idsRegion`), `aliases` ciudad/comuna→región |
| `laborum_locations.json` | `laborum.go` | `regions[]` de Chile: `slug` exacto (`provincia`), `aliases` ciudad/comuna→región |
| `empleospublicos_locations.json` | `empleospublicos.go` | `regions[]` de Chile: `value` exacto del parámetro `region`, `aliases` ciudad/comuna→región |
| `keyword_aliases.json` | `keywords.go` | Variantes de keywords para matching |
| `blacklist_keyword_alias_groups.json` | `keywords.go` | Grupos de alias de `/add-blacklist-keyword` (`incluir_alias`) |

## Procedimiento

1. Leer primero la sección «Datos de países y ciudades» del `README.md` y el loader
   Go del archivo a tocar, para respetar el esquema exacto (nombres de campos y validaciones).
2. Editar **solo** el JSON necesario, con cambios mínimos:
   - Países/alias: el código debe existir en `countries`; los alias se normalizan (mayúsculas/acentos), no hace falta duplicar variantes por tilde.
   - Computrabajo: copiar el `slug` textual del filtro real del portal (`...-en-<slug>`); **nunca** construirlo desde texto libre. Una ciudad fuera del catálogo se busca en todo el país (el bot lo advierte), así que no inventar slugs aproximados.
   - FirstJob: usar los `country_id`/`region[].id` exactos del portal; sin equivalencia regional se busca todo el país.
   - ChileTrabajos/Trabajando/Empleos Públicos: la ciudad nueva va como alias del `bucket`/`region` correcto (p. ej. Viña del Mar → Valparaíso), no como entrada suelta si el portal no la tiene.
3. No tocar los `.go` salvo que el esquema necesite un campo nuevo (en ese caso, loader + tests en el mismo cambio).

## Verificación (obligatoria)

```bash
go test ./internal/data/...
go test ./...
# Y arrancar el bot en local: debe cargar los catálogos sin error
go run ./cmd/jobsniper
```

Si el arranque falla, el error de `data.Load` nombra el archivo y la causa: corregir
y repetir. Comprobar además en un servidor de prueba que `/list-locations` y
`/list-portals` muestran la ubicación nueva como se espera (portal activo, no pausado ⏸️).

## Criterios de aceptación

- Solo cambian los JSON (y tests/loaders si hubo campo nuevo); nada de slugs hardcodeados en Go.
- `go test ./internal/data/...`, `go test ./...` y un arranque local en verde.
- Nada de secretos ni archivos `cmd/scrapetest/` en el commit; si el cambio afecta a
  lo que ve el usuario, actualizar también `README.md` en el mismo PR.