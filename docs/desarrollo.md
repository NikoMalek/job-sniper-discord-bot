# Desarrollo local

## Requisitos

- Go **1.27 o superior** (`go.mod` fija `go 1.27.4`); en Windows o Linux alcanza con tener `go` en el `PATH`.
- Un bot de Discord de prueba con el scope `bot` y `applications.commands`, y permisos `View Channel`, `Send Messages`, `Embed Links` y `Use Slash Commands` en el servidor de prueba.

## Puesta en marcha

```bash
go mod download
cp .env.example .env        # Windows/PowerShell: Copy-Item .env.example .env
# Editar .env: completar DISCORD_BOT_TOKEN con el token del bot de prueba
go run ./cmd/jobsniper
```

En local se recomienda el valor de `.env.example`: `JOB_PROXY_MODE=off` y
`JOB_PROXY_URL`/`JOB_PROXY_TOKEN`/`FALLBACK_PROXY_URL`/`FALLBACK_PROXY_TOKEN` vacíos, para que las pruebas nunca pasen por ningún proxy. El comportamiento en despliegue (modo vacío = automático por
portal) se explica en [despliegue-y-operacion.md](despliegue-y-operacion.md).

Para compilar un binario:

```bash
go build -o bin/jobsniper ./cmd/jobsniper   # en Windows: -o bin/jobsniper.exe
./bin/jobsniper
```

La base SQLite por defecto es `data/jobs.db` (`DB_PATH`); el intervalo de chequeo por
defecto es de 5 minutos (`CHECK_INTERVAL_MINUTES`, admite decimales como `0.5`).

## Validación

Antes de abrir un PR:

```bash
gofmt -l .          # no debe imprimir archivos
go vet ./...
go test ./...
go test -race ./... # recomendado en Linux/CI; en PRs con código es lo que corre pipeline.yml (job Tests)
```

Cada paquete tiene sus tests junto al código (`*_test.go`). Para un paquete puntual:

```bash
go test ./internal/scrapers/...
go test ./internal/data/...   # obligatorio tras editar JSON en internal/data/
```

## Probar un scraper sin Discord

Crear un `main` temporal en `cmd/scrapetest/main.go` (**no commitear**) y ejecutarlo.
Ejemplo con Computrabajo (patrón válido para cualquier portal cambiando el constructor):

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

```bash
go run ./cmd/scrapetest
```

Constructores disponibles: `NewLinkedInScraper`, `NewChileTrabajosScraper`,
`NewComputrabajoScraper`, `NewGetOnBoardScraper`, `NewFirstJobScraper`,
`NewTrabajandoScraper`, `NewFreehireScraper`, `NewBNEScraper`, `NewLaborumScraper`, `NewEmpleosPublicosScraper` (cada uno con su `...Options{}`). El cuarto argumento de
`FetchJobs` es la antigüedad máxima en horas y el quinto, los IDs ya conocidos.
FirstJob ignora la antigüedad porque el portal no publica fechas. Borra
`cmd/scrapetest` antes de cualquier commit.

## Reglas al desarrollar

- **Textos que ve el usuario del bot, en español** (comandos, embeds, onboarding).
- Commits con Conventional Commits: `feat:`, `fix:`, `docs:`, `chore:`, etc.
- Rama desde `dev` (`feature/<nombre>`, `fix/<nombre>`); PR hacia `dev`. `main` es
  producción protegida; `hotfix/...` sale desde `main` solo para urgencias.
- Nunca subir secretos (`.env`, tokens) ni artefactos (`bin/`, `data/*.db`).
- Cambios grandes (portal nuevo, comandos, base de datos): abrir issue antes del PR.
- Si editaste JSON en `internal/data/`, reinicia el bot: la carga valida el
  formato y falla al iniciar indicando el problema.
- Site público (`site/`): `npm run dev` / `npm run build` / `npm run preview` según
  `site/package.json` (`generate:og` regenera la imagen Open Graph). No afecta al
  binario Go ni a Docker.

## Depuración frecuente

- **El bot no arranca y menciona un JSON**: revisa el archivo de `internal/data/`
  indicado en el error (alias a un país/código inexistente, slug vacío, etc.) y corre
  `go test ./internal/data/...`.
- **No llegan avisos**: confirma canal con `/set-channel`, que el servidor tenga al
  menos un portal activo y compatible con sus ubicaciones (`/list-portals`), y sube
  `LOG_LEVEL=DEBUG` en local.
- **ChileTrabajos agota el tiempo en local**: con `JOB_PROXY_MODE=off` va directo;
  si tu red no llega, despliega el Worker o desactiva el portal en el servidor de prueba.
- **Tuve que tocar comandos**: pruébalos en un servidor de Discord de prueba propio
  (los comandos se sincronizan al arrancar y con `/experimental` por servidor).