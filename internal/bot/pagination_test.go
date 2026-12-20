package bot

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/NikoMalek/job-sniper-discord-bot/internal/scrapers"
	"github.com/NikoMalek/job-sniper-discord-bot/internal/store"
	"github.com/bwmarrin/discordgo"
)

func TestPaginateTextKeepsShortContent(t *testing.T) {
	content := "una sola página"
	pages := paginateText(content)
	if len(pages) != 1 || pages[0] != content {
		t.Fatalf("paginateText() = %#v, want the original content", pages)
	}
}

func TestPaginateTextRespectsDiscordLimit(t *testing.T) {
	var builder strings.Builder
	for index := 0; index < 120; index++ {
		fmt.Fprintf(&builder, "• **Portal %03d** (`portal-%03d`) — ✅ activo · cobertura: Chile, España\n", index, index)
		builder.WriteString("   ↳ Busca: Santiago, Chile · Remoto, España\n")
	}
	content := builder.String()
	if utf8.RuneCountInString(content) <= discordMessageLimit {
		t.Fatal("test content should exceed the Discord limit")
	}
	pages := paginateText(content)
	if len(pages) < 2 {
		t.Fatalf("paginateText() returned %d pages, want at least 2", len(pages))
	}
	for index, page := range pages {
		if got := utf8.RuneCountInString(page); got > discordMessageLimit {
			t.Errorf("page %d has %d characters, want at most %d", index+1, got, discordMessageLimit)
		}
		if suffix := fmt.Sprintf("Página %d/%d", index+1, len(pages)); !strings.HasSuffix(page, suffix) {
			t.Errorf("page %d does not end with %q", index+1, suffix)
		}
	}
	joined := strings.Join(pages, "\n")
	for _, want := range []string{"Portal 000", "Portal 060", "Portal 119"} {
		if !strings.Contains(joined, want) {
			t.Errorf("paginated content lost %q", want)
		}
	}
}

func TestPaginateTextKeepsBlocksTogether(t *testing.T) {
	content := strings.Repeat("x", 1800) + "\n\n" + PAUSE_HELP
	pages := paginateText(content)
	if len(pages) < 2 {
		t.Fatalf("paginateText() returned %d pages, want at least 2", len(pages))
	}
	found := false
	for _, page := range pages {
		if strings.Contains(page, PAUSE_HELP) {
			found = true
		}
	}
	if !found {
		t.Fatal("PAUSE_HELP was split across pages")
	}
}

func TestPaginateTextHardSplitsLongLines(t *testing.T) {
	content := strings.Repeat("a", 5000)
	pages := paginateText(content)
	if len(pages) < 3 {
		t.Fatalf("paginateText() returned %d pages, want at least 3", len(pages))
	}
	var rebuilt strings.Builder
	for index, page := range pages {
		if got := utf8.RuneCountInString(page); got > discordMessageLimit {
			t.Errorf("page %d has %d characters, want at most %d", index+1, got, discordMessageLimit)
		}
		cut := strings.LastIndex(page, "\n\nPágina ")
		if cut < 0 {
			t.Fatalf("page %d has no page indicator", index+1)
		}
		rebuilt.WriteString(page[:cut])
	}
	if rebuilt.String() != content {
		t.Fatalf("rebuilt content has %d characters, want %d", rebuilt.Len(), len(content))
	}
}

func TestListPortalsPaginatesLongResponses(t *testing.T) {
	portals := make(map[string]scrapers.Scraper)
	slugs := make([]string, 0, 40)
	for index := 0; index < 40; index++ {
		slug := fmt.Sprintf("portal-%02d", index)
		slugs = append(slugs, slug)
		portals[slug] = &fakeScraper{slug: slug, source: fmt.Sprintf("Portal %02d", index)}
	}
	st := &fakeStore{config: store.GuildMonitorConfig{
		Portals:   slugs,
		Locations: []string{"Chile"},
	}}
	admin := newTestAdmin(t, st, &fakeRegistry{portals: portals})
	response, err := admin.ListPortals(context.Background(), 1)
	if err != nil {
		t.Fatalf("ListPortals() error = %v", err)
	}
	if response.Pagination == nil {
		t.Fatal("ListPortals() did not paginate a long response")
	}
	pages := response.Pagination.Pages
	if len(pages) < 2 {
		t.Fatalf("ListPortals() returned %d pages, want at least 2", len(pages))
	}
	for index, page := range pages {
		if got := utf8.RuneCountInString(page); got > discordMessageLimit {
			t.Errorf("page %d has %d characters, want at most %d", index+1, got, discordMessageLimit)
		}
		if suffix := fmt.Sprintf("Página %d/%d", index+1, len(pages)); !strings.HasSuffix(page, suffix) {
			t.Errorf("page %d does not end with %q", index+1, suffix)
		}
	}
	joined := strings.Join(pages, "\n")
	for _, slug := range slugs {
		if !strings.Contains(joined, slug) {
			t.Errorf("paginated response lost portal %q", slug)
		}
	}
	for _, part := range []string{
		"**Ejecutándose ahora:** 40 de 40",
		PAUSE_HELP,
		"Usa `/add-portal` y `/remove-portal` para cambiarlos.",
	} {
		if !strings.Contains(joined, part) {
			t.Errorf("paginated response lost %q", part)
		}
	}
}

func TestRespondRegistersPaginationAndNavigates(t *testing.T) {
	client, _, _, _, sender := newTestClient(t)
	sender.originalID = "message-1"
	interaction := expCommandInteraction(10, 7, "list-portals")
	client.respond(context.Background(), interaction, Response{
		Ephemeral: true,
		Pagination: &Pagination{
			Kind: "list-portals",
			Pages: []string{
				"página uno\n\nPágina 1/3",
				"página dos\n\nPágina 2/3",
				"página tres\n\nPágina 3/3",
			},
		},
	})
	responses, followups := sender.snapshot()
	if len(responses) != 1 || len(followups) != 0 {
		t.Fatalf("initial responses = %d, followups = %d", len(responses), len(followups))
	}
	if responses[0].Data.Content != "página uno\n\nPágina 1/3" {
		t.Fatalf("initial content = %q", responses[0].Data.Content)
	}
	buttons := buttonsFrom(responses[0].Data.Components)
	if len(buttons) != 2 || !buttons[0].Disabled || buttons[1].Disabled {
		t.Fatalf("first page buttons = %#v", buttons)
	}
	if buttons[0].Label != "Anterior" || buttons[1].Label != "Siguiente" {
		t.Fatalf("button labels = %q, %q", buttons[0].Label, buttons[1].Label)
	}

	nextID := adminPaginationCustomID("list-portals", adminPaginationNext)
	client.onInteractionCreate(nil, &discordgo.InteractionCreate{Interaction: expComponentInteraction(10, 7, "message-1", nextID)})
	responses, _ = sender.snapshot()
	if len(responses) != 2 || responses[1].Type != discordgo.InteractionResponseUpdateMessage {
		t.Fatalf("next response = %#v", responses)
	}
	if responses[1].Data.Content != "página dos\n\nPágina 2/3" {
		t.Fatalf("middle content = %q", responses[1].Data.Content)
	}
	buttons = buttonsFrom(responses[1].Data.Components)
	if buttons[0].Disabled || buttons[1].Disabled {
		t.Fatalf("middle page buttons = %#v", buttons)
	}

	client.onInteractionCreate(nil, &discordgo.InteractionCreate{Interaction: expComponentInteraction(10, 7, "message-1", nextID)})
	responses, _ = sender.snapshot()
	if len(responses) != 3 || responses[2].Data.Content != "página tres\n\nPágina 3/3" {
		t.Fatalf("last response = %#v", responses)
	}
	buttons = buttonsFrom(responses[2].Data.Components)
	if buttons[0].Disabled || !buttons[1].Disabled {
		t.Fatalf("last page buttons = %#v", buttons)
	}

	previousID := adminPaginationCustomID("list-portals", adminPaginationPrevious)
	client.onInteractionCreate(nil, &discordgo.InteractionCreate{Interaction: expComponentInteraction(10, 7, "message-1", previousID)})
	responses, followups = sender.snapshot()
	if len(responses) != 4 || len(followups) != 0 {
		t.Fatalf("after navigation responses = %d, followups = %d", len(responses), len(followups))
	}
	if responses[3].Data.Content != "página dos\n\nPágina 2/3" {
		t.Fatalf("previous content = %q", responses[3].Data.Content)
	}
}

func TestPaginationExpiredAnswersEphemeral(t *testing.T) {
	client, _, _, _, sender := newTestClient(t)
	interaction := expComponentInteraction(
		10, 7, "missing-message",
		adminPaginationCustomID("list-portals", adminPaginationNext),
	)
	client.onInteractionCreate(nil, &discordgo.InteractionCreate{Interaction: interaction})
	responses, followups := sender.snapshot()
	if len(responses) != 1 || len(followups) != 0 {
		t.Fatalf("responses = %d, followups = %d", len(responses), len(followups))
	}
	response := responses[0]
	if response.Type != discordgo.InteractionResponseChannelMessageWithSource ||
		response.Data.Content != expiredPaginationText ||
		response.Data.Flags != discordgo.MessageFlagsEphemeral {
		t.Fatalf("expired response = %#v", response)
	}
}

func TestPaginationRejectsOtherGuild(t *testing.T) {
	client, _, _, _, sender := newTestClient(t)
	client.putPagination("message-1", &paginationSession{
		Kind: "list-portals", GuildID: 10,
		Pages: []string{"uno", "dos"},
	})
	interaction := expComponentInteraction(
		11, 7, "message-1",
		adminPaginationCustomID("list-portals", adminPaginationNext),
	)
	client.onInteractionCreate(nil, &discordgo.InteractionCreate{Interaction: interaction})
	responses, _ := sender.snapshot()
	if len(responses) != 1 || responses[0].Data.Content != expiredPaginationText {
		t.Fatalf("responses = %#v", responses)
	}
}

func TestCommandResponseWithoutPaginationHasNoComponents(t *testing.T) {
	response := commandResponse(textResponse("hola"))
	if response.Data.Content != "hola" || response.Data.Components != nil {
		t.Fatalf("response = %#v", response.Data)
	}
}
