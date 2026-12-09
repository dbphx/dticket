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
	ErrLegacyDatabase = errors.New("legacy monolith database: run the dev cutover first, see tools/dev/db-split/README.md")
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
	p, db, err := serviceProvider(ctx, d, ownerURL)
	if err != nil {
		return err
	}
	defer db.Close()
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

// serviceProvider opens d's database on ownerURL (search_path <name>) after the guards every UpService /
// DownServiceTo shares (not external, not the legacy monolith), creates schema <name> if absent (goose's table
// lives there) and returns d's goose provider. The caller closes db.
func serviceProvider(ctx context.Context, d Database, ownerURL string) (*goose.Provider, *sql.DB, error) {
	if d.Kind == KindExternal {
		return nil, nil, fmt.Errorf("%s: %w", d.Name, ErrExternalDatabase)
	}
	if d.FS == nil {
		return nil, nil, fmt.Errorf("%s: no migrations", d.Name)
	}
	db, err := openDB(ownerURL, d.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: open: %w", d.Name, err)
	}
	p, err := func() (*goose.Provider, error) {
		var legacyTable sql.NullString
		if err := db.QueryRowContext(ctx, `SELECT to_regclass('public.goose_db_version')::text`).Scan(&legacyTable); err != nil {
			return nil, err
		}
		if legacyTable.Valid {
			return nil, ErrLegacyDatabase
		}
		if _, err := db.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{d.Name}.Sanitize()); err != nil {
			return nil, fmt.Errorf("create schema: %w", err)
		}
		store, err := database.NewStore(database.DialectPostgres, d.Name+".goose_db_version")
		if err != nil {
			return nil, fmt.Errorf("goose store: %w", err)
		}
		p, err := goose.NewProvider("", db, d.FS, goose.WithStore(store))
		if err != nil {
			return nil, fmt.Errorf("goose provider: %w", err)
		}
		return p, nil
	}()
	if err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("%s: %w", d.Name, err)
	}
	return p, db, nil
}

// DownServiceTo rolls d's chain on ownerURL back to version target, newest migration first, and reports each
// step (cmd/migrate -down-to=N -service=<svc>). target must be at least 1: the baseline (version 1) is not
// reversible, a database is dropped as a whole. It refuses a target above the current version (it never
// applies anything); a target equal to it is a no-op.
func DownServiceTo(ctx context.Context, d Database, ownerURL string, target int64, report func(string)) error {
	if target < 1 {
		return fmt.Errorf("%s: down-to %d: the baseline (version 1) is not reversible: drop the database", d.Name, target)
	}
	if report == nil {
		report = func(string) {}
	}
	p, db, err := serviceProvider(ctx, d, ownerURL)
	if err != nil {
		return err
	}
	defer db.Close()
	cur, err := p.GetDBVersion(ctx)
	if err != nil {
		return fmt.Errorf("%s: current version: %w", d.Name, err)
	}
	if target > cur {
		return fmt.Errorf("%s: down-to %d is above the current version %d (down-to never applies migrations)", d.Name, target, cur)
	}
	report(fmt.Sprintf("%s: version %d → %d", d.Name, cur, target))
	res, err := p.DownTo(ctx, target)
	for _, r := range res {
		if r != nil && r.Source != nil {
			report(fmt.Sprintf("%s: down %05d %s (%s)", d.Name, r.Source.Version, r.Source.Path, r.Duration))
		}
	}
	if err != nil {
		return fmt.Errorf("%s: goose down-to %d: %w", d.Name, target, err)
	}
	return nil
}
