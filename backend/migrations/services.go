package migrations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"

	"github.com/dticket/backend/migrations/catalog"
	"github.com/dticket/backend/migrations/commerce"
	"github.com/dticket/backend/migrations/identity"
	"github.com/dticket/backend/migrations/notification"
	"github.com/dticket/backend/migrations/ticketing"
	"github.com/dticket/backend/migrations/waitingroom"
)

// Kind tells who migrates a database (spec 2026-12-09-db-per-service §3.6).
type Kind int

const (
	// KindService is a dticket service's database: schema <name> owned by the migration owner, goose chain
	// migrations/<name>/, applied by UpService.
	KindService Kind = iota
	// KindExternal is a database another tool migrates (Ory Kratos: `kratos migrate sql`); dticket only creates
	// it, its role and ACL.
	KindExternal
)

// Database is one entry of the canonical database list (spec §1).
type Database struct {
	Name string
	Kind Kind
	FS   fs.FS // the goose chain; nil for KindExternal
}

// Role is the database's login role.
func (d Database) Role() string { return "svc_" + d.Name }

// OwnerEnv is the env var holding the owner DSN of the database (migrate, seed, backfill, audit).
func (d Database) OwnerEnv() string { return strings.ToUpper(d.Name) + "_OWNER_DATABASE_URL" }

// Databases is the canonical database list (spec §1): the six service databases in the order -service=all
// applies them, then the two external Ory Kratos databases.
var Databases = []Database{
	{identity.Schema, KindService, identity.FS},
	{catalog.Schema, KindService, catalog.FS},
	{commerce.Schema, KindService, commerce.FS},
	{waitingroom.Schema, KindService, waitingroom.FS},
	{ticketing.Schema, KindService, ticketing.FS},
	{notification.Schema, KindService, notification.FS},
	{"kratos_customer", KindExternal, nil},
	{"kratos_staff", KindExternal, nil},
}

// Services is the KindService subset of Databases, in order: what -service=all applies.
func Services() []Database {
	var out []Database
	for _, d := range Databases {
		if d.Kind == KindService {
			out = append(out, d)
		}
	}
	return out
}

var (
	// ErrExternalDatabase: UpService was given a KindExternal database.
	ErrExternalDatabase = errors.New("external database: migrated by its own tool")
	// ErrLegacyDatabase: the target is the legacy monolith (public.goose_db_version exists).
	ErrLegacyDatabase = errors.New("legacy monolith database: see ops/runbooks/db-split.md")
)

// UpService applies d's chain to its head on ownerURL (the database's owner DSN): CREATE SCHEMA IF NOT EXISTS
// <name> (goose's table <name>.goose_db_version lives there), then goose up with search_path <name>.
// Idempotent. Refuses a KindExternal database (ErrExternalDatabase) and the legacy monolith (ErrLegacyDatabase).
func UpService(ctx context.Context, d Database, ownerURL string) error {
	return upService(ctx, d, ownerURL, -1)
}

// UpServiceTo is UpService up to version (inclusive) only.
func UpServiceTo(ctx context.Context, d Database, ownerURL string, version int64) error {
	if version < 0 {
		return fmt.Errorf("%s: up-to %d: the version must be >= 0", d.Name, version)
	}
	return upService(ctx, d, ownerURL, version)
}

// upService: to < 0 means the head.
func upService(ctx context.Context, d Database, ownerURL string, to int64) error {
	if d.Kind == KindExternal {
		return fmt.Errorf("%s: %w", d.Name, ErrExternalDatabase)
	}
	if d.FS == nil {
		return fmt.Errorf("%s: no migrations", d.Name)
	}
	db, err := openDB(ownerURL, d.Name)
	if err != nil {
		return fmt.Errorf("%s: open: %w", d.Name, err)
	}
	defer db.Close()
	var legacyTable sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('public.goose_db_version')::text`).Scan(&legacyTable); err != nil {
		return fmt.Errorf("%s: %w", d.Name, err)
	}
	if legacyTable.Valid {
		return fmt.Errorf("%s: %w", d.Name, ErrLegacyDatabase)
	}
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{d.Name}.Sanitize()); err != nil {
		return fmt.Errorf("%s: create schema: %w", d.Name, err)
	}
	store, err := database.NewStore(database.DialectPostgres, d.Name+".goose_db_version")
	if err != nil {
		return fmt.Errorf("%s: goose store: %w", d.Name, err)
	}
	p, err := goose.NewProvider("", db, d.FS, goose.WithStore(store))
	if err != nil {
		return fmt.Errorf("%s: goose provider: %w", d.Name, err)
	}
	if to < 0 {
		_, err = p.Up(ctx)
	} else {
		_, err = p.UpTo(ctx, to)
	}
	if err != nil {
		return fmt.Errorf("%s: goose up: %w", d.Name, err)
	}
	return nil
}
