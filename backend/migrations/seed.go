package migrations

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/dticket/backend/migrations/catalog"
	"github.com/dticket/backend/migrations/commerce"

	_ "embed"
)

var (
	//go:embed seed/catalog.sql
	catalogSeedSQL string
	//go:embed seed/commerce.sql
	commerceSeedSQL string
	//go:embed seed/roles-dev.sql
	rolesDevSQL string
)

// seeds is the dev seed of each service database that has one (seed/<svc>.sql), in the order Seed applies them.
var seeds = []struct{ schema, sql string }{
	{catalog.Schema, catalogSeedSQL},
	{commerce.Schema, commerceSeedSQL},
}

// SeedService applies the dev seed of service database svc (seed/<svc>.sql, search_path <svc>) on its owner URL;
// a service without a seed file is a no-op. Idempotent; never run by a migration. Needs the migrated schema.
func SeedService(ctx context.Context, svc, ownerURL string) error {
	d, ok := Lookup(svc)
	if !ok || d.Kind != KindService {
		return fmt.Errorf("seed %s: not a service database", svc)
	}
	for _, s := range seeds {
		if s.schema != svc {
			continue
		}
		db, err := openDB(ownerURL, svc)
		if err != nil {
			return fmt.Errorf("seed %s: open: %w", svc, err)
		}
		defer db.Close()
		if _, err := db.ExecContext(ctx, s.sql); err != nil {
			return fmt.Errorf("seed %s: %w", svc, err)
		}
	}
	return nil
}

// Seed applies every service's dev seed to one database holding all the service schemas (the legacy monolith,
// cmd/migrate's legacy mode, and the combined test database), each file on its own schema, in one transaction.
// Idempotent.
func Seed(ctx context.Context, url string) error {
	db, err := openDB(url, "public")
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer db.Close()
	return inTx(ctx, db, func(tx *sql.Tx) error {
		for _, s := range seeds {
			if _, err := tx.ExecContext(ctx, `SELECT set_config('search_path', $1, true)`, s.schema); err != nil {
				return fmt.Errorf("seed %s: %w", s.schema, err)
			}
			if _, err := tx.ExecContext(ctx, s.sql); err != nil {
				return fmt.Errorf("seed %s: %w", s.schema, err)
			}
		}
		return nil
	})
}

// SeedRoles (dev, tests) gives roles LOGIN with password (seed/roles-dev.sql), on url's instance (roles are
// cluster-wide). No roles means the six service roles (the legacy monolith's set). The password comes from the
// caller (env SVC_DB_PASSWORD in cmd/migrate), never from SQL. Idempotent. A role must exist.
func SeedRoles(ctx context.Context, url, password string, roles ...string) error {
	if password == "" {
		return fmt.Errorf("seed roles: empty password")
	}
	if len(roles) == 0 {
		for _, d := range Services() {
			roles = append(roles, d.Role())
		}
	}
	for _, r := range roles {
		if r == "" || strings.Contains(r, ",") {
			return fmt.Errorf("seed roles: bad role name %q", r)
		}
	}
	db, err := openDB(url, "public")
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer db.Close()
	return inTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('dticket.svc_password', $1, true), set_config('dticket.svc_roles', $2, true)`,
			password, strings.Join(roles, ",")); err != nil {
			return fmt.Errorf("seed roles: %w", err)
		}
		if _, err := tx.ExecContext(ctx, rolesDevSQL); err != nil {
			return fmt.Errorf("seed roles: %w", err)
		}
		return nil
	})
}

func inTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
