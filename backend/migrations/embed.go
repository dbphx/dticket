// Package migrations applies the dticket database migrations. The legacy chains (one database, schema public
// plus the six service schemas) live in package legacy; this file re-exports them for cmd/migrate and the
// tests, and keeps the dev seed and the hand-run ops grants (their files are under migrations/).
package migrations

import (
	"context"
	"database/sql"
	"embed"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/dticket/backend/migrations/legacy"
)

// The legacy chains (package legacy), re-exported.
var (
	// FS is the legacy chain (migrations/legacy/public: schema public, table public.goose_db_version).
	FS = legacy.FS
	// Schemas lists the service schemas' legacy chains in the order UpAll applies them.
	Schemas = legacy.Schemas

	UpAll       = legacy.UpAll
	Up          = legacy.Up
	DownService = legacy.DownService
	DownTo      = legacy.DownTo
)

// SchemaMigrations is one service schema's legacy goose chain.
type SchemaMigrations = legacy.SchemaMigrations

// OpsFS holds the hand-run rollback grants (ops/*.sql: never applied by a migration; tests and runbooks run them).
//
//go:embed ops/*.sql
var OpsFS embed.FS

// openDB opens url with search_path pinned to searchPath (a startup parameter: it wins over the role's
// default).
func openDB(url, searchPath string) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse pg url: %w", err)
	}
	cfg.RuntimeParams["search_path"] = searchPath
	return stdlib.OpenDB(*cfg), nil
}

//go:embed seed/dev.sql
var devSeedSQL string

// Seed applies the dev seed data (seed/dev.sql). Idempotent; never run by Up. Needs the migrated schema.
func Seed(ctx context.Context, url string) error {
	// the moved tables (Task 12) by their unambiguous names; ticket_type is qualified in the file
	db, err := openDB(url, "commerce,catalog,public")
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, devSeedSQL); err != nil {
		return fmt.Errorf("seed: %w", err)
	}
	return nil
}

//go:embed seed/roles-dev.sql
var rolesDevSQL string

// SeedRoles (dev, tests) gives every svc_* role LOGIN with password (seed/roles-dev.sql). The password comes
// from the caller (env SVC_DB_PASSWORD in cmd/migrate), never from SQL. Idempotent. Needs 00018.
func SeedRoles(ctx context.Context, url, password string) error {
	if password == "" {
		return fmt.Errorf("seed roles: empty password")
	}
	db, err := openDB(url, "public")
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `SELECT set_config('dticket.svc_password', $1, true)`, password); err != nil {
		return fmt.Errorf("seed roles: %w", err)
	}
	if _, err := tx.ExecContext(ctx, rolesDevSQL); err != nil {
		return fmt.Errorf("seed roles: %w", err)
	}
	return tx.Commit()
}
