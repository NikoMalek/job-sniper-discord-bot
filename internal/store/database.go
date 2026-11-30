package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// database routes reads and writes to separate SQLite pools. WAL mode allows
// many readers while a single writer commits, so the write pool stays at one
// connection and the read pool can serve concurrent queries.
type database struct {
	read  *sql.DB
	write *sql.DB
}

func (d *database) QueryContext(
	ctx context.Context, query string, args ...any,
) (*sql.Rows, error) {
	return d.read.QueryContext(ctx, query, args...)
}

func (d *database) QueryRowContext(
	ctx context.Context, query string, args ...any,
) *sql.Row {
	return d.read.QueryRowContext(ctx, query, args...)
}

func (d *database) ExecContext(
	ctx context.Context, query string, args ...any,
) (sql.Result, error) {
	return d.write.ExecContext(ctx, query, args...)
}

func (d *database) BeginTx(
	ctx context.Context, options *sql.TxOptions,
) (*sql.Tx, error) {
	return d.write.BeginTx(ctx, options)
}

func (d *database) Close() error {
	return errors.Join(d.write.Close(), d.read.Close())
}

func openPool(dsn string, maxOpen, maxIdle int) (*sql.DB, error) {
	pool, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	pool.SetMaxOpenConns(maxOpen)
	pool.SetMaxIdleConns(maxIdle)
	return pool, nil
}
