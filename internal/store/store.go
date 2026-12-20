// Package store persists guild configuration and per-cycle notification state.
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrLimitReached is returned when a guild-scoped collection reaches its cap.
var ErrLimitReached = errors.New("guild limit reached")

const (
	// MinMaxAgeHours is the lower bound applied by the startup migration.
	MinMaxAgeHours = 10.0 / 60.0
	// MaxMaxAgeHours is both the schema default and the upper bound.
	MaxMaxAgeHours = 24.0
	// NotifiedRetentionHours is the default cleanup window.
	NotifiedRetentionHours = MaxMaxAgeHours + 1.0
	// DefaultLocation is the implicit location when none is configured.
	DefaultLocation = "Worldwide"
	// ReadPoolSize bounds concurrent SQLite readers. WAL keeps readers from
	// blocking the single writer, so eight connections cover a burst of guild
	// interactions without keeping an excessive number of file handles open.
	ReadPoolSize = 8
	// MaxLocationsPerGuild bounds saved search locations per guild.
	MaxLocationsPerGuild = 3
	// MaxKeywordsPerGuild bounds configured search keywords per guild.
	MaxKeywordsPerGuild = 50
	// MaxBlacklistedCompaniesPerGuild bounds excluded companies per guild.
	MaxBlacklistedCompaniesPerGuild = 100
	// MaxBlacklistedKeywordsPerGuild bounds excluded title keywords per guild.
	MaxBlacklistedKeywordsPerGuild = 100
	// MaxBlacklistedOriginsPerGuild bounds excluded upstream origins per guild.
	MaxBlacklistedOriginsPerGuild = 50
)

// GuildMonitorConfig is the complete configuration used by one guild monitor.
type GuildMonitorConfig struct {
	GuildID              int64
	ChannelID            *int64
	Locations            []string
	Keywords             []string
	BlacklistedCompanies []string
	Languages            []string
	MaxAgeHours          float64
	Portals              []string
	BlacklistedKeywords  []string
	BlacklistedOrigins   []string
}

// Location returns the first configured location or the implicit default.
func (c GuildMonitorConfig) Location() string {
	if len(c.Locations) > 0 {
		return c.Locations[0]
	}
	return DefaultLocation
}

// Store is a context-aware repository backed by SQLite.
type Store struct {
	db     *database
	tokens func() (string, error)
	now    func() time.Time
}

// Open initializes the database at path and returns a ready store.
func Open(ctx context.Context, path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("open store: empty database path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}

	// modernc.org/sqlite only honors PRAGMAs passed as _pragma=name(value);
	// mattn-style parameters such as _busy_timeout are silently ignored.
	// Only the writer switches the file to WAL; the mode persists in the
	// database header, so reader connections open it without extra locking.
	writePool, err := openPool(
		path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)", 1, 1,
	)
	if err != nil {
		return nil, err
	}
	if err := writePool.PingContext(ctx); err != nil {
		writePool.Close()
		return nil, fmt.Errorf("ping sqlite writer: %w", err)
	}

	readPool, err := openPool(
		path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)", ReadPoolSize, ReadPoolSize,
	)
	if err != nil {
		writePool.Close()
		return nil, err
	}
	if err := readPool.PingContext(ctx); err != nil {
		writePool.Close()
		readPool.Close()
		return nil, fmt.Errorf("ping sqlite reader: %w", err)
	}

	store := &Store{
		db: &database{read: readPool, write: writePool},
		tokens: func() (string, error) {
			buffer := make([]byte, 8)
			if _, err := rand.Read(buffer); err != nil {
				return "", fmt.Errorf("generate tracking token: %w", err)
			}
			return hex.EncodeToString(buffer), nil
		},
		now: func() time.Time { return time.Now().UTC() },
	}
	if err := store.Initialize(ctx); err != nil {
		store.db.Close()
		return nil, err
	}
	return store, nil
}

// Close releases the underlying connection pool.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("close store: %w", err)
	}
	return nil
}

func lowerTerm(value string) string {
	return strings.ToLower(value)
}

func (s *Store) ensureGuild(ctx context.Context, guildID int64) error {
	if _, err := s.db.ExecContext(ctx,
		"INSERT OR IGNORE INTO guild_configs (guild_id) VALUES (?)", guildID,
	); err != nil {
		return fmt.Errorf("ensure guild %d: %w", guildID, err)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO guild_portals (guild_id, source)
		SELECT ?, 'linkedin'
		WHERE NOT EXISTS (SELECT 1 FROM guild_portals WHERE guild_id = ?)`,
		guildID, guildID,
	); err != nil {
		return fmt.Errorf("ensure default portal for guild %d: %w", guildID, err)
	}
	return nil
}
