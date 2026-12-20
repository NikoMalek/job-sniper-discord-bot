package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const (
	// MaxRoleAlertsPerGuild bounds the number of role rules per server.
	MaxRoleAlertsPerGuild = 10
	// MaxRoleAlertKeywords bounds the keywords stored for one role rule.
	MaxRoleAlertKeywords = 10
)

// RoleAlert is one role's rule and its configured keywords.
type RoleAlert struct {
	RoleID   int64
	Active   bool
	Keywords []string
}

// GetRoleAlertChannel returns the dedicated channel for role alerts. A nil
// result means role alerts use the guild's normal notification channel.
func (s *Store) GetRoleAlertChannel(ctx context.Context, guildID int64) (*int64, error) {
	var channelID sql.NullInt64
	err := s.db.QueryRowContext(ctx,
		"SELECT channel_id FROM guild_role_alert_settings WHERE guild_id = ?", guildID,
	).Scan(&channelID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read role alert channel: %w", err)
	}
	if !channelID.Valid {
		return nil, nil
	}
	value := channelID.Int64
	return &value, nil
}

// SetRoleAlertChannel stores a dedicated channel; nil restores the default
// (the guild's normal notification channel).
func (s *Store) SetRoleAlertChannel(ctx context.Context, guildID int64, channelID *int64) error {
	if channelID == nil {
		if _, err := s.db.ExecContext(ctx,
			"DELETE FROM guild_role_alert_settings WHERE guild_id = ?", guildID,
		); err != nil {
			return fmt.Errorf("clear role alert channel: %w", err)
		}
		return nil
	}
	if err := s.ensureGuild(ctx, guildID); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO guild_role_alert_settings (guild_id, channel_id)
		VALUES (?, ?)
		ON CONFLICT (guild_id) DO UPDATE SET channel_id = excluded.channel_id`,
		guildID, *channelID,
	); err != nil {
		return fmt.Errorf("set role alert channel: %w", err)
	}
	return nil
}

// EnsureRoleAlert creates a rule for a role, or reactivates an existing one.
func (s *Store) EnsureRoleAlert(ctx context.Context, guildID, roleID int64) error {
	if err := s.ensureGuild(ctx, guildID); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO guild_role_alerts (guild_id, role_id, active)
		VALUES (?, ?, 1)
		ON CONFLICT (guild_id, role_id) DO UPDATE SET active = 1`,
		guildID, roleID,
	); err != nil {
		return fmt.Errorf("ensure role alert: %w", err)
	}
	return nil
}

// CountRoleAlerts returns how many rules a guild has, active or not.
func (s *Store) CountRoleAlerts(ctx context.Context, guildID int64) (int64, error) {
	var count int64
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM guild_role_alerts WHERE guild_id = ?", guildID,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count role alerts: %w", err)
	}
	return count, nil
}

// AddRoleAlertKeywords appends keywords to an existing rule, deduplicating
// case-insensitively. It returns only the keywords that were newly inserted.
func (s *Store) AddRoleAlertKeywords(
	ctx context.Context, guildID, roleID int64, keywords []string,
) ([]string, error) {
	alertID, err := s.roleAlertID(ctx, guildID, roleID)
	if err != nil {
		return nil, err
	}
	added := make([]string, 0, len(keywords))
	for _, keyword := range uniqueTerms(keywords) {
		ok, err := s.changed(ctx, `
			INSERT OR IGNORE INTO guild_role_alert_keywords
				(guild_id, alert_id, keyword)
			VALUES (?, ?, ?)`, guildID, alertID, keyword,
		)
		if err != nil {
			return nil, fmt.Errorf("add role alert keyword: %w", err)
		}
		if ok {
			added = append(added, keyword)
		}
	}
	return added, nil
}

// RemoveRoleAlertKeywords deletes the named keywords from a rule.
func (s *Store) RemoveRoleAlertKeywords(
	ctx context.Context, guildID, roleID int64, keywords []string,
) ([]string, error) {
	alertID, err := s.roleAlertID(ctx, guildID, roleID)
	if err != nil {
		return nil, err
	}
	removed := make([]string, 0, len(keywords))
	for _, keyword := range uniqueTerms(keywords) {
		ok, err := s.changed(ctx, `
			DELETE FROM guild_role_alert_keywords
			WHERE alert_id = ? AND keyword = ?`, alertID, keyword,
		)
		if err != nil {
			return nil, fmt.Errorf("remove role alert keyword: %w", err)
		}
		if ok {
			removed = append(removed, keyword)
		}
	}
	return removed, nil
}

// RemoveRoleAlert deletes one rule and, through the foreign key, its keywords.
func (s *Store) RemoveRoleAlert(ctx context.Context, guildID, roleID int64) (bool, error) {
	return s.changed(ctx,
		"DELETE FROM guild_role_alerts WHERE guild_id = ? AND role_id = ?", guildID, roleID,
	)
}

// DeactivateRoleAlert marks a rule inactive when its Discord role disappears.
func (s *Store) DeactivateRoleAlert(ctx context.Context, guildID, roleID int64) error {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE guild_role_alerts SET active = 0
		WHERE guild_id = ? AND role_id = ? AND active = 1`, guildID, roleID,
	); err != nil {
		return fmt.Errorf("deactivate role alert: %w", err)
	}
	return nil
}

// GetRoleAlerts returns every rule for a guild with its keywords in the order
// they were added. Both active and inactive rules are returned.
func (s *Store) GetRoleAlerts(ctx context.Context, guildID int64) ([]RoleAlert, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, role_id, active FROM guild_role_alerts
		WHERE guild_id = ? ORDER BY role_id`, guildID,
	)
	if err != nil {
		return nil, fmt.Errorf("query role alerts: %w", err)
	}
	alerts := make([]RoleAlert, 0)
	byID := make(map[int64]int)
	for rows.Next() {
		var id int64
		var alert RoleAlert
		var active int
		if err := rows.Scan(&id, &alert.RoleID, &active); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan role alert: %w", err)
		}
		alert.Active = active != 0
		alert.Keywords = make([]string, 0)
		byID[id] = len(alerts)
		alerts = append(alerts, alert)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate role alerts: %w", err)
	}
	rows.Close()

	keywordRows, err := s.db.QueryContext(ctx, `
		SELECT alert_id, keyword FROM guild_role_alert_keywords
		WHERE guild_id = ? ORDER BY alert_id, id`, guildID,
	)
	if err != nil {
		return nil, fmt.Errorf("query role alert keywords: %w", err)
	}
	defer keywordRows.Close()
	for keywordRows.Next() {
		var alertID int64
		var keyword string
		if err := keywordRows.Scan(&alertID, &keyword); err != nil {
			return nil, fmt.Errorf("scan role alert keyword: %w", err)
		}
		if index, ok := byID[alertID]; ok {
			alerts[index].Keywords = append(alerts[index].Keywords, keyword)
		}
	}
	if err := keywordRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate role alert keywords: %w", err)
	}
	return alerts, nil
}

func (s *Store) roleAlertID(ctx context.Context, guildID, roleID int64) (int64, error) {
	var id int64
	if err := s.db.QueryRowContext(ctx,
		"SELECT id FROM guild_role_alerts WHERE guild_id = ? AND role_id = ?", guildID, roleID,
	).Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("role alert for role %d is not configured", roleID)
		}
		return 0, fmt.Errorf("read role alert: %w", err)
	}
	return id, nil
}

func uniqueTerms(values []string) []string {
	result := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		term := lowerTerm(value)
		if term == "" {
			continue
		}
		if _, ok := seen[term]; ok {
			continue
		}
		seen[term] = struct{}{}
		result = append(result, term)
	}
	return result
}
