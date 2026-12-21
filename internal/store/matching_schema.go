package store

import (
	"context"
	"database/sql"
	"fmt"
)

// matchingDDL defines the tables of the CV matching module. Every statement is
// idempotent, so it can be applied to both new and existing databases on each
// startup. Rows owned by a guild or a CV cascade on delete; usage_log keeps no
// foreign key so accounting history survives guild removal.
const matchingDDL = `
CREATE TABLE IF NOT EXISTS user_cv (
    cv_id TEXT PRIMARY KEY,
    discord_user_id INTEGER NOT NULL UNIQUE,
    cv_hash TEXT NOT NULL,
    profile_json TEXT NOT NULL DEFAULT '',
    profile_line TEXT NOT NULL DEFAULT '',
    keywords_json TEXT NOT NULL DEFAULT '',
    prompt_version TEXT NOT NULL DEFAULT '',
    pages INTEGER NOT NULL DEFAULT 0,
    uploads_day TEXT NOT NULL DEFAULT '',
    uploads_today INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_user_cv_cv_hash ON user_cv(cv_hash);

CREATE TABLE IF NOT EXISTS guild_cv (
    guild_id INTEGER NOT NULL,
    cv_id TEXT NOT NULL,
    min_match INTEGER NOT NULL DEFAULT 4 CHECK (min_match BETWEEN 1 AND 5),
    active INTEGER NOT NULL DEFAULT 1 CHECK (active IN (0, 1)),
    PRIMARY KEY (guild_id, cv_id),
    FOREIGN KEY (guild_id) REFERENCES guild_configs(guild_id)
        ON DELETE CASCADE,
    FOREIGN KEY (cv_id) REFERENCES user_cv(cv_id)
        ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_guild_cv_cv_id ON guild_cv(cv_id);
CREATE INDEX IF NOT EXISTS idx_guild_cv_active ON guild_cv(guild_id, active);

CREATE TABLE IF NOT EXISTS guild_plan (
    guild_id INTEGER PRIMARY KEY,
    plan TEXT NOT NULL,
    max_cvs INTEGER NOT NULL DEFAULT 0,
    max_offers_day INTEGER NOT NULL DEFAULT 0,
    monthly_budget_usd REAL NOT NULL DEFAULT 0,
    mode TEXT NOT NULL DEFAULT 'ai' CHECK (mode IN ('ai', 'keywords_only')),
    FOREIGN KEY (guild_id) REFERENCES guild_configs(guild_id)
        ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS eval_cache (
    offer_hash TEXT NOT NULL,
    cv_hash TEXT NOT NULL,
    prompt_version TEXT NOT NULL,
    score INTEGER NOT NULL CHECK (score BETWEEN 1 AND 5),
    model TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    PRIMARY KEY (offer_hash, cv_hash, prompt_version)
);

CREATE INDEX IF NOT EXISTS idx_eval_cache_created_at ON eval_cache(created_at);

CREATE TABLE IF NOT EXISTS alerts_sent (
    guild_id INTEGER NOT NULL,
    cv_id TEXT NOT NULL,
    offer_hash TEXT NOT NULL,
    score INTEGER NOT NULL CHECK (score BETWEEN 1 AND 5),
    sent_at TEXT NOT NULL,
    PRIMARY KEY (guild_id, cv_id, offer_hash),
    FOREIGN KEY (guild_id) REFERENCES guild_configs(guild_id)
        ON DELETE CASCADE,
    FOREIGN KEY (cv_id) REFERENCES user_cv(cv_id)
        ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_alerts_sent_sent_at ON alerts_sent(sent_at);

CREATE TABLE IF NOT EXISTS usage_log (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    ts TEXT NOT NULL,
    kind TEXT NOT NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL DEFAULT '',
    guild_id INTEGER,
    tokens_in INTEGER NOT NULL DEFAULT 0,
    tokens_cached_in INTEGER NOT NULL DEFAULT 0,
    tokens_out INTEGER NOT NULL DEFAULT 0,
    cost_usd REAL NOT NULL DEFAULT 0,
    ok INTEGER NOT NULL DEFAULT 1 CHECK (ok IN (0, 1)),
    latency_ms INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_usage_log_ts ON usage_log(ts);
CREATE INDEX IF NOT EXISTS idx_usage_log_guild_ts ON usage_log(guild_id, ts);

CREATE TABLE IF NOT EXISTS provider_state (
    provider_name TEXT PRIMARY KEY,
    cooldown_until TEXT,
    last_error TEXT NOT NULL DEFAULT '',
    fail_count INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS daily_counters (
    guild_id INTEGER NOT NULL,
    day TEXT NOT NULL,
    offers_sent INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (guild_id, day),
    FOREIGN KEY (guild_id) REFERENCES guild_configs(guild_id)
        ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS byok_key (
    discord_user_id INTEGER PRIMARY KEY,
    provider TEXT NOT NULL CHECK (
        provider IN ('gemini', 'anthropic', 'openai', 'deepseek', 'custom')
    ),
    base_url TEXT,
    model TEXT NOT NULL,
    supports_pdf INTEGER NOT NULL DEFAULT 0 CHECK (supports_pdf IN (0, 1)),
    key_enc BLOB NOT NULL,
    nonce BLOB NOT NULL,
    created_at TEXT NOT NULL
);
`

// applyMatchingSchema creates the matching tables inside the migration
// transaction so a failure leaves the database untouched.
func applyMatchingSchema(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, matchingDDL); err != nil {
		return fmt.Errorf("apply matching schema: %w", err)
	}
	return nil
}
