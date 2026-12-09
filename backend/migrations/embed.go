// Package migrations applies the dticket database migrations: one database per service (services.go: the
// registry, UpService; bootstrap.go: -create-databases; seed.go: the dev seed). The legacy chains (one database,
// schema public plus the six service schemas) live in package legacy; this file re-exports them for
// cmd/migrate's deprecated legacy mode and the tests, and keeps the hand-run ops grants (ops/*.sql).
package migrations

import (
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
