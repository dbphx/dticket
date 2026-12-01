// Package migrations embeds the goose SQL migrations and applies them.
package migrations

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"

	"github.com/dticket/backend/migrations/catalog"
	"github.com/dticket/backend/migrations/commerce"
	"github.com/dticket/backend/migrations/identity"
	"github.com/dticket/backend/migrations/notification"
	"github.com/dticket/backend/migrations/ticketing"
	"github.com/dticket/backend/migrations/waitingroom"
)

// FS is the legacy chain (schema public, table public.goose_db_version).
//
//go:embed *.sql
var FS embed.FS

// OpsFS holds the hand-run rollback grants (ops/*.sql: never applied by a migration; tests and runbooks run them).
//
//go:embed ops/*.sql
var OpsFS embed.FS

// SchemaMigrations is one service schema's goose chain (migrations/<schema>/, table <schema>.goose_db_version).
type SchemaMigrations struct {
	Schema string
	FS     fs.FS
}

// Schemas lists the service schemas in the order UpAll applies them (plan: identity, catalog, commerce,
// waitingroom, ticketing, notification). Each one's role is "svc_" + Schema.
var Schemas = []SchemaMigrations{
	{identity.Schema, identity.FS},
	{catalog.Schema, catalog.FS},
	{commerce.Schema, commerce.FS},
	{waitingroom.Schema, waitingroom.FS},
	{ticketing.Schema, ticketing.FS},
	{notification.Schema, notification.FS},
}

// openDB opens url with search_path pinned to searchPath (a startup parameter: it wins over the role's
// default, which for the dev owner lists the service schemas first).
func openDB(url, searchPath string) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse pg url: %w", err)
	}
	cfg.RuntimeParams["search_path"] = searchPath
	return stdlib.OpenDB(*cfg), nil
}

// UpAll applies the legacy chain, then the given service schemas' chains in Schemas order (none, or "all",
// means every schema). Idempotent: a second run applies nothing.
func UpAll(ctx context.Context, url string, services ...string) error {
	want, err := selectSchemas(services)
	if err != nil {
		return err
	}
	if err := Up(ctx, url); err != nil {
		return err
	}
	for _, s := range want {
		if err := upSchema(ctx, url, s); err != nil {
			return fmt.Errorf("%s: %w", s.Schema, err)
		}
	}
	return nil
}

func selectSchemas(services []string) ([]SchemaMigrations, error) {
	if len(services) == 0 {
		return Schemas, nil
	}
	pick := map[string]bool{}
	for _, name := range services {
		name = strings.TrimSpace(name)
		if name == "all" {
			return Schemas, nil
		}
		found := false
		for _, s := range Schemas {
			found = found || s.Schema == name
		}
		if !found {
			return nil, fmt.Errorf("unknown service schema %q (want all or one of identity, catalog, commerce, waitingroom, ticketing, notification)", name)
		}
		pick[name] = true
	}
	var out []SchemaMigrations
	for _, s := range Schemas {
		if pick[s.Schema] {
			out = append(out, s)
		}
	}
	return out, nil
}

func schemaProvider(url string, s SchemaMigrations) (*goose.Provider, *sql.DB, error) {
	db, err := openDB(url, s.Schema)
	if err != nil {
		return nil, nil, err
	}
	store, err := database.NewStore(database.DialectPostgres, s.Schema+".goose_db_version")
	if err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("goose store: %w", err)
	}
	p, err := goose.NewProvider("", db, s.FS, goose.WithStore(store))
	if err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("goose provider: %w", err)
	}
	return p, db, nil
}

func upSchema(ctx context.Context, url string, s SchemaMigrations) error {
	p, db, err := schemaProvider(url, s)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("goose up: %w", err)
	}
	return nil
}

// Up applies the pending migrations of the legacy chain (table public.goose_db_version).
func Up(ctx context.Context, url string) error {
	db, err := openDB(url, "public")
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer db.Close()
	if err := adoptPrisma(ctx, db); err != nil {
		return fmt.Errorf("adopt prisma migrations: %w", err)
	}
	p, err := goose.NewProvider(goose.DialectPostgres, db, FS)
	if err != nil {
		return fmt.Errorf("goose provider: %w", err)
	}
	if _, err := p.Up(ctx); err != nil {
		return fmt.Errorf("goose up: %w", err)
	}
	return nil
}

// prismaVersions maps the Prisma migration names (packages/db/prisma/migrations) to goose versions.
var prismaVersions = map[string]int64{"0001_waiting_room": 1, "0002_admin": 2}

// adoptPrisma: a database migrated by Prisma (`pnpm db:migrate` before the Go port) has the same schema
// but no goose_db_version. Record its applied migrations there (goose's own table DDL), so Up only runs
// the ones Prisma did not. No-op when goose_db_version exists or _prisma_migrations does not.
func adoptPrisma(ctx context.Context, db *sql.DB) error {
	var goose, prisma sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('goose_db_version')::text, to_regclass('_prisma_migrations')::text`).
		Scan(&goose, &prisma); err != nil {
		return err
	}
	if goose.Valid || !prisma.Valid {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT migration_name FROM _prisma_migrations
    WHERE finished_at IS NOT NULL AND rolled_back_at IS NULL`)
	if err != nil {
		return err
	}
	applied := map[int64]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		v, ok := prismaVersions[name]
		if !ok {
			rows.Close()
			return fmt.Errorf("unknown prisma migration %q", name)
		}
		applied[v] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `CREATE TABLE goose_db_version (
		id integer PRIMARY KEY GENERATED BY DEFAULT AS IDENTITY,
		version_id bigint NOT NULL,
		is_applied boolean NOT NULL,
		tstamp timestamp NOT NULL DEFAULT now()
	)`); err != nil {
		return err
	}
	// goose records version 0 when it creates the table; then each applied version, in order (a
	// prefix: Prisma applies in order)
	for v := int64(0); v == 0 || applied[v]; v++ {
		if _, err := tx.ExecContext(ctx, `INSERT INTO goose_db_version (version_id, is_applied) VALUES ($1, true)`, v); err != nil {
			return err
		}
	}
	return tx.Commit()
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

// DownService rolls one service schema's chain back to version 0 (its init objects are dropped; the goose
// table stays and records it). Run it before rolling the legacy chain below 00018 when a schema has
// migrations past 00001_init: 00018's Down refuses while any of them is applied.
func DownService(ctx context.Context, url, schema string) error {
	want, err := selectSchemas([]string{schema})
	if err != nil {
		return err
	}
	if schema == "all" {
		return fmt.Errorf("DownService takes one schema")
	}
	s := want[0]
	p, db, err := schemaProvider(url, s)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := p.DownTo(ctx, 0); err != nil {
		return fmt.Errorf("%s: goose down: %w", s.Schema, err)
	}
	return nil
}

// DownTo rolls one chain back to version target, newest migration first, and reports each step: the legacy
// chain (schema "" or "public", table public.goose_db_version) or one service schema's chain. It refuses a
// target above the chain's current version (it never applies anything) and a negative one. A target equal
// to the current version is a no-op. Ordering rules between chains are the caller's (operations runbook):
// e.g. a service chain is rolled back before the legacy migration that created its tables.
func DownTo(ctx context.Context, url, schema string, target int64, report func(string)) error {
	if target < 0 {
		return fmt.Errorf("down-to %d: the target must be >= 0", target)
	}
	if report == nil {
		report = func(string) {}
	}
	var (
		p     *goose.Provider
		db    *sql.DB
		chain = "legacy"
		err   error
	)
	switch schema {
	case "", "public":
		if db, err = openDB(url, "public"); err != nil {
			return fmt.Errorf("open: %w", err)
		}
		if p, err = goose.NewProvider(goose.DialectPostgres, db, FS); err != nil {
			db.Close()
			return fmt.Errorf("goose provider: %w", err)
		}
	case "all":
		return fmt.Errorf("down-to takes the legacy chain or one service schema, not all")
	default:
		want, err := selectSchemas([]string{schema})
		if err != nil {
			return err
		}
		chain = want[0].Schema
		if p, db, err = schemaProvider(url, want[0]); err != nil {
			return err
		}
	}
	defer db.Close()
	cur, err := p.GetDBVersion(ctx)
	if err != nil {
		return fmt.Errorf("%s: current version: %w", chain, err)
	}
	if target > cur {
		return fmt.Errorf("%s: down-to %d is above the current version %d (down-to never applies migrations)", chain, target, cur)
	}
	report(fmt.Sprintf("%s: version %d → %d", chain, cur, target))
	res, err := p.DownTo(ctx, target)
	for _, r := range res {
		if r != nil && r.Source != nil {
			report(fmt.Sprintf("%s: down %05d %s (%s)", chain, r.Source.Version, r.Source.Path, r.Duration))
		}
	}
	if err != nil {
		return fmt.Errorf("%s: goose down-to %d: %w", chain, target, err)
	}
	return nil
}
