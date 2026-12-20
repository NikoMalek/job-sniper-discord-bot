package bot

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/bwmarrin/discordgo"
)

// RoleResolver reports whether a Discord role still exists in a guild.
type RoleResolver interface {
	RoleExists(ctx context.Context, guildID, roleID int64) (bool, error)
}

// DiscordRoleResolver checks the session cache first and falls back to REST.
type DiscordRoleResolver struct {
	session *discordgo.Session
}

// NewDiscordRoleResolver builds a resolver backed by a Discord session.
func NewDiscordRoleResolver(session *discordgo.Session) *DiscordRoleResolver {
	return &DiscordRoleResolver{session: session}
}

// RoleExists reports whether the role is still present in the guild.
func (r *DiscordRoleResolver) RoleExists(
	ctx context.Context, guildID, roleID int64,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if guildID == 0 || roleID == 0 || guildID == roleID {
		return false, nil
	}
	id := strconv.FormatInt(roleID, 10)
	guild := strconv.FormatInt(guildID, 10)
	if r != nil && r.session != nil && r.session.State != nil {
		role, _ := r.session.State.Role(guild, id)
		if role != nil {
			return true, nil
		}
	}
	if r == nil || r.session == nil {
		return false, errors.New("discord session is nil")
	}
	roles, err := r.session.GuildRoles(guild, discordgo.WithContext(ctx))
	if err != nil {
		var restErr *discordgo.RESTError
		if errors.As(err, &restErr) && restErr.Response != nil &&
			restErr.Response.StatusCode == http.StatusNotFound {
			return false, nil
		}
		return false, fmt.Errorf("fetch guild roles: %w", err)
	}
	for _, role := range roles {
		if role != nil && role.ID == id {
			return true, nil
		}
	}
	return false, nil
}
