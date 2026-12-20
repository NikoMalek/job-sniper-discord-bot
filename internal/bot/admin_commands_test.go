package bot

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/config"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/scrapers"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
	"github.com/bwmarrin/discordgo"
)

func TestAdminCommandDefinitions(t *testing.T) {
	commands := AdminCommandDefinitions(PortalChoices(basicRegistry()))
	wantNames := []string{
		"set-channel", "set-location", "add-location", "remove-location", "set-max-age",
		"add-keyword", "remove-keyword", "add-blacklist-company", "remove-blacklist-company",
		"add-blacklist-keyword", "remove-blacklist-keyword", "add-blacklist-origin",
		"remove-blacklist-origin", "help", "add-language",
		"remove-language", "add-portal", "remove-portal", "list-languages", "list-portals",
		"list-locations", "list-keywords", "status",
	}
	gotNames := make([]string, 0, len(commands))
	for _, command := range commands {
		gotNames = append(gotNames, command.Name)
		if command.DefaultMemberPermissions == nil ||
			*command.DefaultMemberPermissions != int64(discordgo.PermissionManageGuild) {
			t.Errorf("%s: manage_guild default permission missing", command.Name)
		}
		if command.DMPermission == nil || *command.DMPermission {
			t.Errorf("%s: command is not guild-only", command.Name)
		}
		if command.Description == "" {
			t.Errorf("%s: empty description", command.Name)
		}
	}
	if !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("command names = %v, want %v", gotNames, wantNames)
	}

	byName := make(map[string]*discordgo.ApplicationCommand, len(commands))
	for _, command := range commands {
		byName[command.Name] = command
	}
	if option := byName["set-channel"].Options[0]; option.Type != discordgo.ApplicationCommandOptionChannel ||
		!option.Required || len(option.ChannelTypes) != 1 || option.ChannelTypes[0] != discordgo.ChannelTypeGuildText {
		t.Errorf("set-channel option = %#v", option)
	}
	for _, name := range []string{"remove-location", "remove-keyword", "remove-blacklist-keyword", "remove-blacklist-company", "remove-blacklist-origin", "add-portal", "remove-portal"} {
		if !byName[name].Options[0].Autocomplete {
			t.Errorf("%s option is not autocomplete", name)
		}
	}
	aliasChoices := byName["add-blacklist-keyword"].Options[1].Choices
	if len(aliasChoices) != 2 || aliasChoices[0].Name != "Sí (incluir alias comunes)" ||
		aliasChoices[1].Name != "No (solo las palabras indicadas)" {
		t.Errorf("alias choices = %#v", aliasChoices)
	}
	languageChoices := byName["add-language"].Options[0].Choices
	if len(languageChoices) != 5 || languageChoices[0].Name != "Español (spanish)" {
		t.Errorf("language choices = %#v", languageChoices)
	}
}

func TestAddAndRemoveLanguage(t *testing.T) {
	st := &fakeStore{}
	admin := newTestAdmin(t, st, basicRegistry())
	response, err := admin.AddLanguage(context.Background(), 1, "es, english")
	if err != nil {
		t.Fatalf("AddLanguage() error = %v", err)
	}
	if got, want := responseContent(t, response), "Idiomas agregados: **spanish, english**."; got != want {
		t.Fatalf("add = %q, want %q", got, want)
	}
	response, err = admin.AddLanguage(context.Background(), 1, "klingon")
	if err != nil {
		t.Fatalf("AddLanguage(unsupported) error = %v", err)
	}
	if got, want := responseContent(t, response), "Idiomas no soportados: **klingon**. Usa español, inglés, portugués, francés o alemán."; got != want {
		t.Fatalf("unsupported = %q, want %q", got, want)
	}
	response, err = admin.RemoveLanguage(context.Background(), 1, "es")
	if err != nil {
		t.Fatalf("RemoveLanguage() error = %v", err)
	}
	if got, want := responseContent(t, response), "Idiomas eliminados: **spanish**."; got != want {
		t.Fatalf("remove = %q, want %q", got, want)
	}
}

func TestAddRemoveAndAutocompleteBlacklistOrigin(t *testing.T) {
	st := &fakeStore{}
	admin := newTestAdmin(t, st, basicRegistry())

	response, err := admin.AddBlacklistOrigin(context.Background(), 1, "🌐 WhatJobs, Pandapé, whatjobs")
	if err != nil {
		t.Fatalf("AddBlacklistOrigin() error = %v", err)
	}
	if got, want := responseContent(t, response), "Orígenes ignorados agregados: **whatjobs, pandape**."; got != want {
		t.Fatalf("add = %q, want %q", got, want)
	}

	response, err = admin.AddBlacklistOrigin(context.Background(), 1, "WHATJOBS")
	if err != nil {
		t.Fatalf("AddBlacklistOrigin(dup) error = %v", err)
	}
	if got, want := responseContent(t, response), "Todos esos orígenes ya estaban en la lista de exclusión."; got != want {
		t.Fatalf("dup = %q, want %q", got, want)
	}

	response, err = admin.AddBlacklistOrigin(context.Background(), 1, "what🌐jobs")
	if err != nil {
		t.Fatalf("AddBlacklistOrigin(interior emoji) error = %v", err)
	}
	if got, want := responseContent(t, response), "Todos esos orígenes ya estaban en la lista de exclusión."; got != want {
		t.Fatalf("interior emoji = %q, want %q", got, want)
	}

	response, err = admin.AddBlacklistOrigin(context.Background(), 1, "🌐")
	if err != nil {
		t.Fatalf("AddBlacklistOrigin(emoji only) error = %v", err)
	}
	if got, want := responseContent(t, response), "Debes indicar al menos un origen válido para excluir (ej. whatjobs, reddit, social)."; got != want {
		t.Fatalf("emoji = %q, want %q", got, want)
	}

	choices, err := admin.RemoveBlacklistOriginAutocomplete(context.Background(), 1, "🌐 What")
	if err != nil {
		t.Fatalf("RemoveBlacklistOriginAutocomplete() error = %v", err)
	}
	if len(choices) != 1 || choices[0].Value != "whatjobs" {
		t.Fatalf("autocomplete choices = %#v, want [whatjobs]", choices)
	}

	listResp, err := admin.ListKeywords(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListKeywords() error = %v", err)
	}
	if got := responseContent(t, listResp); !strings.Contains(got, "**Orígenes ignorados:** whatjobs, pandape") {
		t.Fatalf("ListKeywords() missing blacklisted origins: %q", got)
	}

	response, err = admin.RemoveBlacklistOrigin(context.Background(), 1, "🌐 WhatJobs, desconocido")
	if err != nil {
		t.Fatalf("RemoveBlacklistOrigin() error = %v", err)
	}
	if got, want := responseContent(t, response), "Orígenes excluidos eliminados: **whatjobs**."; got != want {
		t.Fatalf("remove = %q, want %q", got, want)
	}

	response, err = admin.RemoveBlacklistOrigin(context.Background(), 1, "whatjobs")
	if err != nil {
		t.Fatalf("RemoveBlacklistOrigin(missing) error = %v", err)
	}
	if got, want := responseContent(t, response), "No encontré ninguno de esos orígenes en la lista de exclusión."; got != want {
		t.Fatalf("missing = %q, want %q", got, want)
	}
}

func TestBlacklistOriginResponsesRespectDiscordLimit(t *testing.T) {
	channelID := int64(555)
	st := &fakeStore{config: store.GuildMonitorConfig{
		ChannelID:   &channelID,
		Portals:     []string{"linkedin"},
		Locations:   []string{"Chile"},
		Keywords:    []string{"python"},
		MaxAgeHours: 24,
	}}
	admin := newTestAdmin(t, st, basicRegistry())

	longOrigins := make([]string, 0, 25)
	for i := 0; i < 25; i++ {
		longOrigins = append(longOrigins, fmt.Sprintf("origen%02d%s", i, strings.Repeat("x", 85)))
	}
	csv := strings.Join(longOrigins, ", ")

	addResp, err := admin.AddBlacklistOrigin(context.Background(), 1, csv)
	if err != nil {
		t.Fatalf("AddBlacklistOrigin(large) error = %v", err)
	}
	addContent := responseContent(t, addResp)
	if utf8.RuneCountInString(addContent) > maxDiscordContentRunes {
		t.Fatalf("add content length = %d, want <= %d", utf8.RuneCountInString(addContent), maxDiscordContentRunes)
	}
	if want := "Orígenes ignorados agregados: **25**."; addContent != want {
		t.Fatalf("add content = %q, want %q", addContent, want)
	}

	listResp, err := admin.ListKeywords(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListKeywords(large origins) error = %v", err)
	}
	listContent := responseContent(t, listResp)
	if utf8.RuneCountInString(listContent) > maxDiscordContentRunes {
		t.Fatalf("list content length = %d, want <= %d", utf8.RuneCountInString(listContent), maxDiscordContentRunes)
	}
	for _, want := range []string{
		"**Canal:** <#555>",
		"**Palabras clave:** python",
		"**Orígenes ignorados:** ",
		" más)",
		"**Idiomas:** Todos",
	} {
		if !strings.Contains(listContent, want) {
			t.Errorf("ListKeywords(large) missing %q in %q", want, listContent)
		}
	}

	removeResp, err := admin.RemoveBlacklistOrigin(context.Background(), 1, csv)
	if err != nil {
		t.Fatalf("RemoveBlacklistOrigin(large) error = %v", err)
	}
	removeContent := responseContent(t, removeResp)
	if utf8.RuneCountInString(removeContent) > maxDiscordContentRunes {
		t.Fatalf("remove content length = %d, want <= %d", utf8.RuneCountInString(removeContent), maxDiscordContentRunes)
	}
	if want := "Orígenes excluidos eliminados: **25**."; removeContent != want {
		t.Fatalf("remove content = %q, want %q", removeContent, want)
	}
}

func TestAddPortal(t *testing.T) {
	st := &fakeStore{config: store.GuildMonitorConfig{
		Portals:   []string{"linkedin"},
		Locations: []string{"Chile"},
	}}
	registry := basicRegistry()
	admin := newTestAdmin(t, st, registry)
	response, err := admin.AddPortal(context.Background(), 1, "linkedin", "LinkedIn")
	if err != nil {
		t.Fatalf("AddPortal(active) error = %v", err)
	}
	if got, want := responseContent(t, response), "El portal **LinkedIn** ya estaba activo."; got != want {
		t.Fatalf("active = %q, want %q", got, want)
	}

	st.config.Locations = []string{"España"}
	response, err = admin.AddPortal(context.Background(), 1, "chiletrabajos", "ChileTrabajos")
	if err != nil {
		t.Fatalf("AddPortal(unsupported) error = %v", err)
	}
	got := responseContent(t, response)
	if !strings.HasPrefix(got, "No activé **ChileTrabajos**: solo cubre Chile y tus ubicaciones actuales son **España**.") {
		t.Fatalf("unsupported = %q", got)
	}

	st.config.Locations = []string{"Chile"}
	response, err = admin.AddPortal(context.Background(), 1, "chiletrabajos", "ChileTrabajos")
	if err != nil {
		t.Fatalf("AddPortal(success) error = %v", err)
	}
	if got, want := responseContent(t, response), "Portal activado: **ChileTrabajos**.\n\n• **ChileTrabajos** → Chile"; got != want {
		t.Fatalf("success = %q, want %q", got, want)
	}
}

func TestRemovePortal(t *testing.T) {
	st := &fakeStore{config: store.GuildMonitorConfig{Portals: []string{"linkedin"}}}
	admin := newTestAdmin(t, st, basicRegistry())
	response, err := admin.RemovePortal(context.Background(), 1, "chiletrabajos")
	if err != nil {
		t.Fatalf("RemovePortal(inactive) error = %v", err)
	}
	if got, want := responseContent(t, response), "El portal **ChileTrabajos** no estaba activo."; got != want {
		t.Fatalf("inactive = %q, want %q", got, want)
	}
	response, err = admin.RemovePortal(context.Background(), 1, "linkedin")
	if err != nil {
		t.Fatalf("RemovePortal(last) error = %v", err)
	}
	if got, want := responseContent(t, response), "No puedes desactivar el último portal. Activa otro antes de quitarlo."; got != want {
		t.Fatalf("last = %q, want %q", got, want)
	}
	st.config.Portals = append(st.config.Portals, "chiletrabajos")
	response, err = admin.RemovePortal(context.Background(), 1, "chiletrabajos")
	if err != nil {
		t.Fatalf("RemovePortal() error = %v", err)
	}
	if got, want := responseContent(t, response), "Portal desactivado: **ChileTrabajos**."; got != want {
		t.Fatalf("remove = %q, want %q", got, want)
	}
}

func TestPortalAutocomplete(t *testing.T) {
	st := &fakeStore{config: store.GuildMonitorConfig{Portals: []string{"linkedin", "chiletrabajos"}}}
	admin := newTestAdmin(t, st, basicRegistry())
	choices, err := admin.RemovePortalAutocomplete(context.Background(), 1, "CHILE")
	if err != nil {
		t.Fatalf("autocomplete error = %v", err)
	}
	want := []Choice{{Name: "ChileTrabajos", Value: "chiletrabajos"}}
	if !reflect.DeepEqual(choices, want) {
		t.Fatalf("choices = %#v, want %#v", choices, want)
	}
}

func TestAddPortalAutocompleteExcludesActivePortals(t *testing.T) {
	st := &fakeStore{config: store.GuildMonitorConfig{Portals: []string{"linkedin"}}}
	admin := newTestAdmin(t, st, basicRegistry())
	choices, err := admin.AddPortalAutocomplete(context.Background(), 1, "")
	if err != nil {
		t.Fatalf("autocomplete error = %v", err)
	}
	want := []Choice{{Name: "ChileTrabajos", Value: "chiletrabajos"}}
	if !reflect.DeepEqual(choices, want) {
		t.Fatalf("choices = %#v, want %#v", choices, want)
	}
}

func TestRemoveBlacklistCompanyAutocomplete(t *testing.T) {
	st := &fakeStore{config: store.GuildMonitorConfig{
		BlacklistedCompanies: []string{"Manpower Chile", "Evil Corp"},
	}}
	admin := newTestAdmin(t, st, basicRegistry())
	choices, err := admin.RemoveBlacklistCompanyAutocomplete(context.Background(), 1, "man")
	if err != nil {
		t.Fatalf("autocomplete error = %v", err)
	}
	want := []Choice{{Name: "Manpower Chile", Value: "Manpower Chile"}}
	if !reflect.DeepEqual(choices, want) {
		t.Fatalf("choices = %#v, want %#v", choices, want)
	}
}

func TestBlacklistKeywordAutocomplete(t *testing.T) {
	st := &fakeStore{config: store.GuildMonitorConfig{
		BlacklistedKeywords: []string{"Práctica", "docente"},
	}}
	admin := newTestAdmin(t, st, basicRegistry())
	choices, err := admin.RemoveBlacklistKeywordAutocomplete(context.Background(), 1, "practica")
	if err != nil {
		t.Fatalf("autocomplete error = %v", err)
	}
	want := []Choice{{Name: "Práctica", Value: "Práctica"}}
	if !reflect.DeepEqual(choices, want) {
		t.Fatalf("choices = %#v, want %#v", choices, want)
	}
}

func TestListLanguages(t *testing.T) {
	st := &fakeStore{config: store.GuildMonitorConfig{Languages: []string{"spanish", "german"}}}
	admin := newTestAdmin(t, st, basicRegistry())
	response, err := admin.ListLanguages(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListLanguages() error = %v", err)
	}
	got := responseContent(t, response)
	if !strings.HasPrefix(got, "**Idiomas disponibles**\n• **español** — `spanish`") {
		t.Fatalf("languages = %q", got)
	}
	if !strings.Contains(got, "**Activos en este servidor:** español, alemán") {
		t.Fatalf("languages = %q", got)
	}
	if !strings.HasSuffix(got, "Puedes usar el nombre o el código con `/add-language` y `/remove-language`.") {
		t.Fatalf("languages footer = %q", got)
	}
}

func TestListPortals(t *testing.T) {
	st := &fakeStore{config: store.GuildMonitorConfig{
		Portals:   []string{"linkedin", "chiletrabajos"},
		Locations: []string{"Chile"},
	}}
	admin := newTestAdmin(t, st, basicRegistry())
	response, err := admin.ListPortals(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListPortals() error = %v", err)
	}
	got := responseContent(t, response)
	for _, part := range []string{
		"• **LinkedIn** (`linkedin`) — ✅ activo · cobertura: cualquier país",
		"   ↳ Busca: Chile",
		"• **ChileTrabajos** (`chiletrabajos`) — ✅ activo · cobertura: Chile",
		"**Ejecutándose ahora:** 2 de 2",
		PAUSE_HELP,
		"Usa `/add-portal` y `/remove-portal` para cambiarlos.",
	} {
		if !strings.Contains(got, part) {
			t.Errorf("ListPortals() missing %q in %q", part, got)
		}
	}
}

func TestListLocationsAndKeywords(t *testing.T) {
	channelID := int64(555)
	st := &fakeStore{config: store.GuildMonitorConfig{
		ChannelID:   &channelID,
		Portals:     []string{"linkedin"},
		Locations:   []string{"Chile"},
		Keywords:    []string{"python"},
		MaxAgeHours: 24,
	}}
	admin := newTestAdmin(t, st, basicRegistry())
	locationsResponse, err := admin.ListLocations(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListLocations() error = %v", err)
	}
	if locationsResponse.Embed == nil || locationsResponse.Embed.Title != "Ubicaciones de búsqueda" {
		t.Fatalf("ListLocations() embed = %#v", locationsResponse.Embed)
	}
	if !strings.Contains(locationsResponse.Embed.Description, "**Tus ubicaciones (1/3)**\n• **Chile**") {
		t.Fatalf("ListLocations() description = %q", locationsResponse.Embed.Description)
	}
	if !strings.HasSuffix(locationsResponse.Embed.Description, PAUSE_HELP) {
		t.Fatalf("ListLocations() missing pause help: %q", locationsResponse.Embed.Description)
	}

	keywordsResponse, err := admin.ListKeywords(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListKeywords() error = %v", err)
	}
	got := responseContent(t, keywordsResponse)
	for _, part := range []string{
		"**Canal:** <#555>",
		"**Ubicaciones (1/3):** **Chile**",
		"**Portales:** LinkedIn ✅",
		"**Antigüedad máxima:** 24 horas",
		"**Palabras clave:** python",
		"**Palabras excluidas:** Ninguna",
		"**Empresas ignoradas:** Ninguna",
		"**Orígenes ignorados:** Ninguno",
		"**Idiomas:** Todos",
	} {
		if !strings.Contains(got, part) {
			t.Errorf("ListKeywords() missing %q in %q", part, got)
		}
	}
}

func TestStatus(t *testing.T) {
	st := &fakeStore{
		config: store.GuildMonitorConfig{
			Portals:     []string{"linkedin"},
			Locations:   []string{"Chile"},
			MaxAgeHours: 0.5,
		},
		notified: 7,
	}
	admin, err := NewAdmin(context.Background(), AdminOptions{
		Store:    st,
		Registry: basicRegistry(),
		Settings: config.Settings{CheckIntervalMinutes: 5},
		Latency:  func() time.Duration { return 120 * time.Millisecond },
	})
	if err != nil {
		t.Fatalf("NewAdmin() error = %v", err)
	}
	response, err := admin.Status(context.Background(), 1)
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	got := responseContent(t, response)
	for _, part := range []string{
		"**Estado:** online",
		"**Portales activos:** LinkedIn ✅",
		"**Latencia:** 120 ms",
		"**Ofertas enviadas:** 7",
		"**Intervalo:** 5 min",
		"**Antigüedad máxima:** 30 minutos",
	} {
		if !strings.Contains(got, part) {
			t.Errorf("Status() missing %q in %q", part, got)
		}
	}
}

func TestPauseWarningsAndRunningSummary(t *testing.T) {
	st := &fakeStore{config: store.GuildMonitorConfig{
		Portals:   []string{"chiletrabajos"},
		Locations: []string{"España"},
	}}
	admin := newTestAdmin(t, st, basicRegistry())
	response, err := admin.ListKeywords(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListKeywords() error = %v", err)
	}
	got := responseContent(t, response)
	if !strings.Contains(got, "**ChileTrabajos** está en pausa: sin cobertura.") || !strings.Contains(got, PAUSE_HELP) {
		t.Fatalf("ListKeywords() warnings = %q", got)
	}
	portals, err := admin.ListPortals(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListPortals() error = %v", err)
	}
	if !strings.Contains(responseContent(t, portals), "⚠️ Ningún portal se está ejecutando con las ubicaciones actuales. Revisa `/list-locations`.") {
		t.Fatalf("ListPortals() = %q", responseContent(t, portals))
	}
}

func TestPortalCoverageUsesCountryNames(t *testing.T) {
	registry := &fakeRegistry{portals: map[string]scrapers.Scraper{
		"linkedin": &fakeScraper{slug: "linkedin", source: "LinkedIn", covered: []string{"CL", "ES"}},
	}}
	admin := newTestAdmin(t, &fakeStore{}, registry)
	scraper := registry.Get("linkedin")
	if got, want := admin.coveredCountries(scraper), "Chile, España"; got != want {
		t.Fatalf("coveredCountries() = %q, want %q", got, want)
	}
	registry.portals["all"] = &fakeScraper{slug: "all", source: "All"}
	if got, want := admin.coveredCountries(registry.Get("all")), "cualquier país"; got != want {
		t.Fatalf("coveredCountries(all) = %q, want %q", got, want)
	}
}

func TestLocationKeyAndIntentsFallBackToWorldwide(t *testing.T) {
	admin := newTestAdmin(t, &fakeStore{}, basicRegistry())
	if got, want := admin.locationKey("worldwide"), "worldwide"; got != want {
		t.Fatalf("locationKey() = %q, want %q", got, want)
	}
	intents := admin.intents(nil)
	if len(intents) != 1 || intents[0].Label() != "Worldwide" {
		t.Fatalf("intents() = %#v", intents)
	}
}

func TestPortalOrderingUsesRegistryOrder(t *testing.T) {
	registry := scrapers.NewRegistry(
		&fakeScraper{slug: "zeta", source: "Zeta"},
		&fakeScraper{slug: "alpha", source: "Alpha"},
		&fakeScraper{slug: "mid", source: "Mid"},
	)

	choices := PortalChoices(registry)
	wantChoices := []Choice{
		{Name: "Zeta", Value: "zeta"},
		{Name: "Alpha", Value: "alpha"},
		{Name: "Mid", Value: "mid"},
	}
	if !reflect.DeepEqual(choices, wantChoices) {
		t.Fatalf("PortalChoices() = %#v, want %#v", choices, wantChoices)
	}

	admin, err := NewAdmin(context.Background(), AdminOptions{
		Store:    &fakeStore{},
		Registry: registry,
	})
	if err != nil {
		t.Fatalf("NewAdmin() error = %v", err)
	}
	if got, want := admin.orderedPortals(), []string{"zeta", "alpha", "mid"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("orderedPortals() = %v, want %v", got, want)
	}
	autocomplete, err := admin.AddPortalAutocomplete(context.Background(), 1, "")
	if err != nil {
		t.Fatalf("AddPortalAutocomplete() error = %v", err)
	}
	if !reflect.DeepEqual(autocomplete, wantChoices) {
		t.Fatalf("AddPortalAutocomplete() = %#v, want %#v", autocomplete, wantChoices)
	}
	listResp, err := admin.ListPortals(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListPortals() error = %v", err)
	}
	listText := responseContent(t, listResp)
	zetaIdx := strings.Index(listText, "`zeta`")
	alphaIdx := strings.Index(listText, "`alpha`")
	midIdx := strings.Index(listText, "`mid`")
	if !(zetaIdx >= 0 && zetaIdx < alphaIdx && alphaIdx < midIdx) {
		t.Fatalf("ListPortals() order wrong (zeta=%d alpha=%d mid=%d) in:\n%s", zetaIdx, alphaIdx, midIdx, listText)
	}

	overrideAdmin, err := NewAdmin(context.Background(), AdminOptions{
		Store:       &fakeStore{},
		Registry:    registry,
		PortalOrder: []string{"mid"},
	})
	if err != nil {
		t.Fatalf("NewAdmin(override) error = %v", err)
	}
	if got, want := overrideAdmin.orderedPortals(), []string{"mid", "alpha", "zeta"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("orderedPortals(override) = %v, want %v", got, want)
	}

	defaultChoices := PortalChoices(nil)
	defaultSlugs := make([]string, 0, len(defaultChoices))
	for _, choice := range defaultChoices {
		defaultSlugs = append(defaultSlugs, choice.Value)
	}
	if !reflect.DeepEqual(defaultSlugs, scrapers.OrderedSlugs()) {
		t.Fatalf("PortalChoices(nil) slugs = %v, want %v", defaultSlugs, scrapers.OrderedSlugs())
	}
}
