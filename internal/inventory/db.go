// Package inventory implements the Stockroom inventory API, database access, and dashboard.
package inventory

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func poolConfig(name, raw string, maxConns int32) (*pgxpool.Config, error) {
	if err := validateDatabaseURL(name, raw); err != nil {
		return nil, err
	}
	cfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		return nil, fmt.Errorf("%s is not a valid Postgres connection string", name)
	}
	// PgBouncer transaction pooling cannot keep named prepared statements.
	// Exec mode sends unnamed queries and preserves the URL's TLS settings.
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	cfg.ConnConfig.StatementCacheCapacity = 0
	cfg.ConnConfig.DescriptionCacheCapacity = 0
	cfg.ConnConfig.ConnectTimeout = 10 * time.Second
	cfg.MaxConns = maxConns
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.MaxConnLifetime = 30 * time.Minute
	return cfg, nil
}

// Open creates a lazy pool so the HTTP server can start and report database
// health even when Postgres is temporarily unavailable.
func Open(ctx context.Context, name, raw string, maxConns int32) (*pgxpool.Pool, error) {
	cfg, err := poolConfig(name, raw, maxConns)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, errors.New("could not create the database pool")
	}
	return pool, nil
}

type migration struct {
	name     string
	sql      string
	checksum string
}

func loadMigrations() ([]migration, error) {
	names, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	out := make([]migration, 0, len(names))
	for _, n := range names {
		b, err := migrationFiles.ReadFile(n)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(b)
		out = append(out, migration{name: n, sql: string(b), checksum: hex.EncodeToString(sum[:])})
	}
	return out, nil
}

// Migrate applies pending migrations in one transaction. Only the user runs it.
func Migrate(ctx context.Context, pool *pgxpool.Pool, log func(string)) error {
	ms, err := loadMigrations()
	if err != nil {
		return err
	}
	return applyMigrations(ctx, pool, ms, log)
}

func applyMigrations(ctx context.Context, pool *pgxpool.Pool, ms []migration, log func(string)) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(73412001)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS stockroom_migrations (
			name text PRIMARY KEY,
			checksum text NOT NULL,
			applied_at timestamptz NOT NULL DEFAULT now()
		)`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, "SELECT name, checksum FROM stockroom_migrations")
		if err != nil {
			return err
		}
		applied := map[string]string{}
		for rows.Next() {
			var n, c string
			if err := rows.Scan(&n, &c); err != nil {
				rows.Close()
				return err
			}
			applied[n] = c
		}
		if err := rows.Err(); err != nil {
			return err
		}
		known := map[string]bool{}
		for _, m := range ms {
			known[m.name] = true
			if c, ok := applied[m.name]; ok {
				if c != m.checksum {
					return fmt.Errorf("migration %s changed after it was applied; add a new migration instead", m.name)
				}
				continue
			}
			if _, err := tx.Exec(ctx, m.sql, pgx.QueryExecModeSimpleProtocol); err != nil {
				return fmt.Errorf("apply %s: %w", m.name, err)
			}
			if _, err := tx.Exec(ctx, "INSERT INTO stockroom_migrations (name, checksum) VALUES ($1, $2)", m.name, m.checksum); err != nil {
				return err
			}
			if log != nil {
				log(m.name)
			}
		}
		for n := range applied {
			if !known[n] {
				return fmt.Errorf("database has migration %s, which this binary does not contain", n)
			}
		}
		return nil
	})
}

type queryBuilder struct {
	args  []any
	where []string
}

func (q *queryBuilder) arg(v any) string {
	q.args = append(q.args, v)
	return fmt.Sprintf("$%d", len(q.args))
}

func (q *queryBuilder) add(condition string) { q.where = append(q.where, condition) }

func (q *queryBuilder) sql() string {
	if len(q.where) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(q.where, " AND ")
}

func one[T any](ctx context.Context, db queryer, sql string, args ...any) (T, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		var zero T
		return zero, err
	}
	return pgx.CollectExactlyOneRow(rows, pgx.RowToStructByNameLax[T])
}

func many[T any](ctx context.Context, db queryer, sql string, args ...any) ([]T, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowToStructByNameLax[T])
	if out == nil {
		out = []T{}
	}
	return out, err
}
