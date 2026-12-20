package scrapers

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/job"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/locations"
)

type stubScraper struct {
	BaseScraper
}

func (stubScraper) FetchJobs(
	context.Context, []string, string, float64, map[string]struct{},
) ([]job.Job, error) {
	return nil, nil
}

func TestBaseScraperCoverageAndPlanning(t *testing.T) {
	chile, err := locations.Parse("Chile")
	if err != nil {
		t.Fatalf("parse Chile: %v", err)
	}
	spain, err := locations.Parse("España")
	if err != nil {
		t.Fatalf("parse España: %v", err)
	}
	worldwide, err := locations.Parse("Worldwide")
	if err != nil {
		t.Fatalf("parse Worldwide: %v", err)
	}

	global := NewBaseScraper("global", "Global Portal", nil)
	if !global.Covers(&chile) || !global.Covers(&spain) || !global.Covers(&worldwide) {
		t.Fatal("global scraper must cover every country and worldwide")
	}
	plan := global.Plan(&chile)
	if !plan.Supported || plan.SearchLocation != chile.Label() {
		t.Fatalf("unexpected global plan: %+v", plan)
	}

	regional := NewBaseScraper("regional", "Regional Portal", []string{"CL"})
	if !regional.Covers(&chile) {
		t.Fatal("regional scraper must cover Chile")
	}
	if regional.Covers(&spain) {
		t.Fatal("regional scraper must not cover Spain")
	}
	if !regional.Covers(&worldwide) {
		t.Fatal("regional scraper must cover a country-less intent")
	}
	regionalPlan := regional.Plan(&spain)
	if regionalPlan.Supported || regionalPlan.SearchLocation != "" {
		t.Fatalf("unexpected regional plan: %+v", regionalPlan)
	}
	wantReason := "solo cubre Chile y la ubicación actual es España. Cambia la ubicación o agrega una compatible con `/add-location`."
	if regionalPlan.Reason != wantReason {
		t.Fatalf("pause reason = %q, want %q", regionalPlan.Reason, wantReason)
	}

	multi := NewBaseScraper("multi", "Multi Portal", []string{"CL", "AR"})
	multiPlan := multi.Plan(&spain)
	wantMultiReason := "solo cubre esos países y la ubicación actual es España. Cambia la ubicación o agrega una compatible con `/add-location`."
	if multiPlan.Reason != wantMultiReason {
		t.Fatalf("pause reason = %q, want %q", multiPlan.Reason, wantMultiReason)
	}
	countries := multi.CoveredCountries()
	countries[0] = "XX"
	if multi.CoveredCountries()[0] != "CL" {
		t.Fatal("CoveredCountries must return a copy")
	}
}

func TestRegistryAndPortalNames(t *testing.T) {
	registry := NewRegistry(
		stubScraper{NewBaseScraper("alpha", "Alpha Portal", nil)},
		NewGetOnBoardScraper(GetOnBoardOptions{}),
	)
	if got := registry.Get(GetOnBoardSlug); got == nil || got.Source() != GetOnBoardSource {
		t.Fatalf("Get(%q) = %v", GetOnBoardSlug, got)
	}
	if registry.Get("missing") != nil {
		t.Fatal("unknown slug must return nil")
	}
	names := registry.PortalNames([]string{"alpha", GetOnBoardSlug, "missing"})
	want := []string{"Alpha Portal", GetOnBoardSource, "missing"}
	for index := range want {
		if names[index] != want[index] {
			t.Fatalf("names[%d] = %q, want %q", index, names[index], want[index])
		}
	}

	if len(DefaultPortals) != 1 || DefaultPortals[0] != "linkedin" {
		t.Fatalf("unexpected default portals: %v", DefaultPortals)
	}
	if got := DefaultRegistry().Get(GetOnBoardSlug); got == nil {
		t.Fatal("default registry must contain the Get on Board singleton")
	}
	if got := DefaultRegistry().Get(ChileTrabajosSlug); got == nil || got.Source() != ChileTrabajosSource {
		t.Fatalf("default registry must contain the ChileTrabajos singleton: %v", got)
	}
	if got := DefaultRegistry().Get(TrabajandoSlug); got == nil || got.Source() != TrabajandoSource {
		t.Fatalf("default registry must contain the Trabajando.com singleton: %v", got)
	}
	if got := DefaultRegistry().Get(FreehireSlug); got == nil || got.Source() != FreehireSource {
		t.Fatalf("default registry must contain the Freehire singleton: %v", got)
	}
	if got := DefaultRegistry().Get(BNESlug); got == nil || got.Source() != BNESource {
		t.Fatalf("default registry must contain the BNE singleton: %v", got)
	}
	if got := DefaultRegistry().Get(LaborumSlug); got == nil || got.Source() != LaborumSource {
		t.Fatalf("default registry must contain the Laborum singleton: %v", got)
	}
	if got := DefaultRegistry().Get(EmpleosPublicosSlug); got == nil || got.Source() != EmpleosPublicosSource {
		t.Fatalf("default registry must contain the Empleos Públicos singleton: %v", got)
	}
	if got := PortalNames([]string{GetOnBoardSlug, ChileTrabajosSlug, TrabajandoSlug, FreehireSlug, BNESlug, LaborumSlug, EmpleosPublicosSlug}); len(got) != 7 ||
		got[0] != GetOnBoardSource || got[1] != ChileTrabajosSource ||
		got[2] != TrabajandoSource || got[3] != FreehireSource || got[4] != BNESource || got[5] != LaborumSource || got[6] != EmpleosPublicosSource {
		t.Fatalf("unexpected portal names: %v", got)
	}
}

func TestRegistryOrderedSlugs(t *testing.T) {
	var nilRegistry *Registry
	if got := nilRegistry.OrderedSlugs(); got != nil {
		t.Fatalf("nil.OrderedSlugs() = %v, want nil", got)
	}

	var zeroRegistry Registry
	zeroRegistry.Register(stubScraper{NewBaseScraper("zeta", "Zeta", nil)})
	zeroRegistry.Register(stubScraper{NewBaseScraper("alpha", "Alpha", nil)})
	zeroRegistry.Register(stubScraper{NewBaseScraper("zeta", "Zeta Updated", nil)})

	gotZero := zeroRegistry.OrderedSlugs()
	wantZero := []string{"zeta", "alpha"}
	if !reflect.DeepEqual(gotZero, wantZero) {
		t.Fatalf("zeroRegistry.OrderedSlugs() = %v, want %v", gotZero, wantZero)
	}
	if got := zeroRegistry.Get("zeta"); got == nil || got.Source() != "Zeta Updated" {
		t.Fatalf("re-registered scraper = %v, want updated source", got)
	}

	gotZero[0] = "mutated"
	if !reflect.DeepEqual(zeroRegistry.OrderedSlugs(), wantZero) {
		t.Fatal("OrderedSlugs must return a defensive copy")
	}

	wantDefault := []string{
		LinkedInSlug,
		ChileTrabajosSlug,
		ComputrabajoSlug,
		FirstJobSlug,
		GetOnBoardSlug,
		TrabajandoSlug,
		FreehireSlug,
		BNESlug,
		LaborumSlug,
		EmpleosPublicosSlug,
	}
	if got := OrderedSlugs(); !reflect.DeepEqual(got, wantDefault) {
		t.Fatalf("OrderedSlugs() = %v, want %v", got, wantDefault)
	}
	if got := len(DefaultRegistry().Scrapers()); got != len(wantDefault) {
		t.Fatalf("len(DefaultRegistry().Scrapers()) = %d, want %d", got, len(wantDefault))
	}
}

func TestScraperCardHostValidation(t *testing.T) {
	chileHTML := `<div class="job-item"><h2 class="title"><a href="http://169.254.169.254/trabajo-123">Bad</a></h2></div>` +
		`<div class="job-item"><h2 class="title"><a href="https://www.chiletrabajos.cl/trabajo/dev-456">Good</a></h2></div>`
	if jobs := chileParseCards(chileHTML); len(jobs) != 1 || jobs[0].ID != "456" {
		t.Fatalf("chileParseCards() = %+v, want only valid host job 456", jobs)
	}

	compHTML := `<article class="box_offer" data-id="1"><h2><a href="http://10.0.0.5/offer">Bad</a></h2></article>` +
		`<article class="box_offer" data-id="2"><h2><a href="/ofertas-de-trabajo/oferta-2">Good</a></h2></article>`
	if jobs := computrabajoParseCards(compHTML, "https://cl.computrabajo.com", time.Now()); len(jobs) != 1 || jobs[0].ID != "2" {
		t.Fatalf("computrabajoParseCards() = %+v, want only valid host job 2", jobs)
	}

	fjHTML := `<div class="card-job"><a href="http://169.254.169.254/x?/oferta/1"><div class="card-job-top--info-heading">Bad</div></a></div>` +
		`<div class="card-job"><a href="/oferta/2"><div class="card-job-top--info-heading">Good</div></a></div>`
	if jobs := firstJobParseCards(fjHTML, "https://firstjob.me"); len(jobs) != 1 || jobs[0].ID != "2" {
		t.Fatalf("firstJobParseCards() = %+v, want only valid host job 2", jobs)
	}

	if got := linkedInCleanURL("http://169.254.169.254/jobs/view/123"); got != "" {
		t.Fatalf("linkedInCleanURL(external) = %q, want empty", got)
	}
	if got := linkedInCleanURL("https://evil.example/jobs/view/123"); got != "" {
		t.Fatalf("linkedInCleanURL(evil) = %q, want empty", got)
	}
	if got := linkedInCleanURL("https://www.linkedin.com/jobs/view/123"); got == "" {
		t.Fatal("linkedInCleanURL(valid) = empty, want cleaned URL")
	}
}

func TestTrabajandoHTMLTextDoesNotAmplifyNestedLists(t *testing.T) {
	inline := trabajandoHTMLText("<p>Requisitos: <strong>Python</strong>, <em>Node</em>.js.</p>")
	if inline != "Requisitos: Python, Node.js." {
		t.Fatalf("inline HTML text = %q, want %q", inline, "Requisitos: Python, Node.js.")
	}

	var builder strings.Builder
	builder.WriteString("<p>Intro</p>")
	for i := 0; i < 20; i++ {
		builder.WriteString("<ul><li>")
	}
	builder.WriteString("UNIQUE_TOKEN")
	for i := 0; i < 20; i++ {
		builder.WriteString("</li></ul>")
	}
	got := trabajandoHTMLText(builder.String())
	if count := strings.Count(got, "UNIQUE_TOKEN"); count != 1 {
		t.Fatalf("UNIQUE_TOKEN repeated %d times, want 1 (got %q)", count, got)
	}
}
