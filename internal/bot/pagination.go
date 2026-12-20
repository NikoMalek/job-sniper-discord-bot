package bot

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"
)

const (
	// discordMessageLimit is the maximum number of characters Discord accepts
	// in the text content of one message.
	discordMessageLimit = 2000
	// pageIndicatorReserve leaves room for the "Página X/Y" suffix that is
	// appended to every page of a paginated response.
	pageIndicatorReserve = 24
	// adminPaginationTTL keeps a paginator usable for a while without leaving
	// its buttons active forever.
	adminPaginationTTL = 15 * time.Minute

	adminPaginationPrefix   = "admin_page:"
	adminPaginationPrevious = "previous"
	adminPaginationNext     = "next"

	expiredPaginationText = "La paginación expiró. Vuelve a ejecutar `/list-portals`."
)

// Pagination is a multi-page text response. Pages are already split to fit
// Discord's message limit; Page is the zero-based page shown first.
type Pagination struct {
	Kind  string
	Pages []string
	Page  int
}

// paginationSession is the state kept for one paginated message while its
// buttons are clickable.
type paginationSession struct {
	Kind    string
	GuildID int64
	Pages   []string
	Page    int
	Expires time.Time
}

// paginatedTextResponse splits content into pages when needed. Content that
// fits in one message is returned as a regular text response without buttons.
func paginatedTextResponse(kind, content string) Response {
	pages := paginateText(content)
	if len(pages) <= 1 {
		return textResponse(content)
	}
	return Response{
		Ephemeral:  true,
		Pagination: &Pagination{Kind: kind, Pages: pages},
	}
}

// paginateText splits content into pages that never exceed Discord's message
// limit. Blocks separated by blank lines stay together when possible, and the
// page indicator is appended to every page. The original text is preserved in
// order.
func paginateText(content string) []string {
	content = strings.TrimRight(content, "\n")
	if utf8.RuneCountInString(content) <= discordMessageLimit {
		return []string{content}
	}
	limit := discordMessageLimit - pageIndicatorReserve
	pages := make([]string, 0, 4)
	current := ""
	flush := func() {
		if current != "" {
			pages = append(pages, current)
			current = ""
		}
	}
	for _, block := range strings.Split(content, "\n\n") {
		separator := ""
		if current != "" {
			separator = "\n\n"
		}
		if utf8.RuneCountInString(current)+len(separator)+utf8.RuneCountInString(block) <= limit {
			current += separator + block
			continue
		}
		flush()
		if utf8.RuneCountInString(block) <= limit {
			current = block
			continue
		}
		parts := splitBlock(block, limit)
		pages = append(pages, parts[:len(parts)-1]...)
		current = parts[len(parts)-1]
	}
	flush()
	if len(pages) == 0 {
		pages = append(pages, "")
	}
	total := len(pages)
	for index, page := range pages {
		page = strings.TrimRight(page, "\n")
		pages[index] = fmt.Sprintf("%s\n\nPágina %d/%d", page, index+1, total)
	}
	return pages
}

// splitBlock splits one oversized block on line boundaries.
func splitBlock(block string, limit int) []string {
	pages := make([]string, 0, 2)
	current := ""
	flush := func() {
		if current != "" {
			pages = append(pages, current)
			current = ""
		}
	}
	for _, line := range strings.Split(block, "\n") {
		remaining := line
		for {
			available := limit - utf8.RuneCountInString(current)
			if current != "" {
				available-- // newline separator
			}
			if utf8.RuneCountInString(remaining) <= available {
				if current != "" {
					current += "\n"
				}
				current += remaining
				break
			}
			if current != "" {
				flush()
				continue
			}
			head, rest := splitRunes(remaining, available)
			pages = append(pages, head)
			remaining = rest
			if remaining == "" {
				break
			}
		}
	}
	flush()
	if len(pages) == 0 {
		pages = append(pages, "")
	}
	return pages
}

func splitRunes(value string, limit int) (string, string) {
	if limit <= 0 {
		return "", value
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value, ""
	}
	return string(runes[:limit]), string(runes[limit:])
}

func adminPaginationCustomID(kind, direction string) string {
	return adminPaginationPrefix + kind + ":" + direction
}

func parseAdminPaginationID(customID string) (kind, direction string, ok bool) {
	if !strings.HasPrefix(customID, adminPaginationPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(customID, adminPaginationPrefix)
	index := strings.LastIndex(rest, ":")
	if index <= 0 || index == len(rest)-1 {
		return "", "", false
	}
	kind = rest[:index]
	direction = rest[index+1:]
	if direction != adminPaginationPrevious && direction != adminPaginationNext {
		return "", "", false
	}
	return kind, direction, true
}

func adminPaginationComponents(kind string, page, pages int) []discordgo.MessageComponent {
	return []discordgo.MessageComponent{discordgo.ActionsRow{
		Components: []discordgo.MessageComponent{
			discordgo.Button{
				Label:    "Anterior",
				Style:    discordgo.SecondaryButton,
				CustomID: adminPaginationCustomID(kind, adminPaginationPrevious),
				Disabled: page <= 0,
			},
			discordgo.Button{
				Label:    "Siguiente",
				Style:    discordgo.SecondaryButton,
				CustomID: adminPaginationCustomID(kind, adminPaginationNext),
				Disabled: page >= pages-1,
			},
		},
	}}
}

func (c *Client) putPagination(messageID string, session *paginationSession) {
	if messageID == "" {
		return
	}
	c.paginationMu.Lock()
	defer c.paginationMu.Unlock()
	if c.paginationViews == nil {
		c.paginationViews = make(map[string]*paginationSession)
	}
	now := time.Now()
	for key, view := range c.paginationViews {
		if now.After(view.Expires) {
			delete(c.paginationViews, key)
		}
	}
	session.Expires = now.Add(adminPaginationTTL)
	c.paginationViews[messageID] = session
}

// advancePagination moves one page and returns a snapshot of the session, or
// nil when the message is unknown, expired or belongs to another guild.
func (c *Client) advancePagination(
	messageID, kind, direction string, guildID int64,
) *paginationSession {
	c.paginationMu.Lock()
	defer c.paginationMu.Unlock()
	session := c.paginationViews[messageID]
	now := time.Now()
	if session == nil || session.Kind != kind || session.GuildID != guildID {
		return nil
	}
	if now.After(session.Expires) {
		delete(c.paginationViews, messageID)
		return nil
	}
	switch direction {
	case adminPaginationPrevious:
		if session.Page > 0 {
			session.Page--
		}
	case adminPaginationNext:
		if session.Page < len(session.Pages)-1 {
			session.Page++
		}
	default:
		return nil
	}
	session.Expires = now.Add(adminPaginationTTL)
	snapshot := *session
	return &snapshot
}

// handleAdminPagination answers the navigation buttons of an admin paginator.
// It reports whether the interaction belonged to one of them.
func (c *Client) handleAdminPagination(
	ctx context.Context, interaction *discordgo.Interaction,
) bool {
	kind, direction, ok := parseAdminPaginationID(interaction.MessageComponentData().CustomID)
	if !ok {
		return false
	}
	messageID := ""
	if interaction.Message != nil {
		messageID = interaction.Message.ID
	}
	session := c.advancePagination(
		messageID, kind, direction, parseSnowflake(interaction.GuildID),
	)
	if session == nil {
		c.answerPagination(ctx, interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: expiredPaginationText,
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return true
	}
	page := session.Page
	c.answerPagination(ctx, interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content:    session.Pages[page],
			Components: adminPaginationComponents(kind, page, len(session.Pages)),
		},
	})
	return true
}

func (c *Client) answerPagination(
	ctx context.Context, interaction *discordgo.Interaction, response *discordgo.InteractionResponse,
) {
	if err := c.sender.Respond(ctx, interaction, response); err != nil {
		slog.Warn(
			"Could not answer pagination interaction",
			"interaction_id", interaction.ID, "error", err,
		)
	}
}
