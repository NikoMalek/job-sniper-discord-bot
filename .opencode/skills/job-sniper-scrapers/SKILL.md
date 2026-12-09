---
name: job-sniper-scrapers
description: Agregar o modificar un portal de empleo en Job Sniper (nuevo scraper en internal/scrapers, registro en DefaultRegistry, proxy y documentación) o depurar uno existente sin romper límites ni el contrato Scraper. Usar cuando se pida un portal nuevo, un ajuste de cobertura/fechas/límites de un portal, o probar un scraper sin Discord.
---

# Job Sniper — Portales (scrapers)

Procedimiento para crear o modificar un portal siguiendo los patrones del repo.
Referencia general: `docs/portales-y-datos.md` y `AGENTS.md`. El uso como usuario
(commands, cobertura narrada) se documenta en `README.md`.

## Contexto previo obligatorio

1. Leer primero `README.md` (sección del portal más parecido) y el scraper análogo
   en `internal/scrapers/` (p. ej. `firstjob.go` si no hay fechas; `computrabajo.go`
   si hay catálogo de ubicaciones; `getonbrd.go` si es API pública).
2. Revisar el contrato en `internal/scrapers/scrapers.go`: interfaz `Scraper`,
   `BaseScraper`, `PortalPlan` y `DefaultRegistry()`.
3. Buscar un slug existente en todo el repo (`grep -rn firstjob .`) para encontrar
   todos los lugares donde debe registrarse un portal nuevo.

## Pasos — portal nuevo

1. Crear `internal/scrapers/<portal>.go`:
   - Constantes `<Portal>Slug`, `<Portal>Source`, `<Portal>ProxyMode` (`always` solo si el portal se corta directo de forma sistemática, como ChileTrabajos; en caso contrario `fallback`) y `<Portal>ProxyHost(s)`.
   - `type <Portal>Options struct { /* p. ej. Fetcher */ }` y constructor `New<P>Scraper(options)`.
   - `BaseScraper` con la lista de países cubiertos (`nil` = todos) o derivada del catálogo.
   - Límites explícitos de páginas por keyword y de detalles por ciclo como constantes (ver `computrabajoMaxPages`, `firstJobMaxDetails`, etc.); filtrar por fecha de la tarjeta **antes** de pedir cada detalle.
   - `FetchJobs(ctx, keywords, location, maxAgeHours, knownJobIDs)` devolviendo `[]job.Job` normalizados. Si el portal no publica fecha, ignorar `maxAgeHours` y deduplicar por `knownJobIDs` (patrón FirstJob) — y decirlo en la documentación.
2. Registrarlo en `DefaultRegistry()` (`internal/scrapers/scrapers.go`): crear su `httpclient.NewClient(httpclient.Options{Source, ProxyMode, ProxyHosts})` y agregarlo a `NewRegistry(...)`.
3. Si necesita catálogo de ubicaciones: ver la skill `job-sniper-datos-ubicaciones`.
4. Agregar los hosts a `DEFAULT_ALLOWED_HOSTS` en `worker/job-sniper-proxy.js` y a `defaultAllowedHosts` en `proxy/api/index.go` (la misma lista por defecto en ambas implementaciones; cada una acepta además `ALLOWED_HOSTS` por entorno).
5. Replicar el registro en los demás lugares que nombre el `grep` del paso 3 de contexto: textos/ayudas en `internal/bot/` si nombran portales, defaults en `internal/store/` si aplica, y `site/` solo si se publicita el portal.
6. Tests: crear `internal/scrapers/<portal>_test.go` junto al scraper (reusa patrones de los otros `*_test.go` y, si hay fixtures HTTP, `internal/httpclient/replay.go`).
7. Documentar en `README.md` (cobertura, filtros, limitaciones) y en la tabla de `docs/portales-y-datos.md`.

## Pasos — modificar un portal existente

1. Identificar si el cambio es de cobertura (`BaseScraper`/`CoveredCountries`/`Covers`/`Plan`), de límites (constantes `*MaxPages`/`*MaxDetails`), de fechas/`max_age`, de URL/params o de proxy (`ProxyMode`/`ProxyHosts`).
2. Mantener el contrato: no cambiar la firma de `FetchJobs` ni el slug de un portal ya en producción (el slug vive en `guild_portals.source` en BDs existentes).
3. Si cambia la cobertura, verificar que `pauseReason`/`Plan` sigan produciendo un texto claro (patrón en `BaseScraper.PauseReason`) y actualizar tests.
4. Si cambia un host, actualizar también `ProxyHosts`, `worker/job-sniper-proxy.js`, `proxy/api/index.go` y la doc.

## Probar sin Discord (obligatorio)

Crear un `main` temporal en `cmd/scrapetest/main.go` (nunca commitearlo), con el
patrón del README/`docs/desarrollo.md`: instanciar el scraper con `...Options{}`
vacío y llamar `FetchJobs(ctx, []string{"python"}, "Santiago, Chile", 24, map[string]struct{}{})`
imprimiendo título/empresa/fecha/URL y el total. Cambiar constructor, ubicación,
keywords y horas según el portal. Borrar el directorio al terminar.

## Verificación y criterios de aceptación

```bash
gofmt -l .
go vet ./...
go test ./internal/scrapers/...
go test ./...
```

Aceptar el cambio solo si: el scraper respeta sus límites, no pide detalles de avisos
fuera de la ventana de fechas (cuando el portal publica fecha), el `grep` por slug no
deja registros olvidados, los tests nuevos/actualizados pasan y README + `docs/portales-y-datos.md`
describen la cobertura real. No commitear `cmd/scrapetest/`, `.env` ni binarios.