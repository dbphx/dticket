package migrations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ServiceDSNs maps a registry database's name to its owner URL (<NAME>_OWNER_DATABASE_URL: migrate, seed,
// backfill, audit). A database without one is absent.
type ServiceDSNs map[string]string

// ServiceDSNsFromEnv reads Database.OwnerEnv() of every registry entry from env; unset (or empty) ones are
// absent. Each URL must parse and name its own database (a mixed-up DSN would migrate the wrong one).
func ServiceDSNsFromEnv(env map[string]string) (ServiceDSNs, error) {
	out := ServiceDSNs{}
	for _, d := range Databases {
		u := env[d.OwnerEnv()]
		if u == "" {
			continue
		}
		cfg, err := pgx.ParseConfig(u)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", d.OwnerEnv(), err)
		}
		if cfg.Database != d.Name {
			return nil, fmt.Errorf("%s names database %q, want %q", d.OwnerEnv(), cfg.Database, d.Name)
		}
		out[d.Name] = u
	}
	return out, nil
}

// Instance is one Postgres instance (host:port) and the registry databases of a ServiceDSNs on it, in
// registry order.
type Instance struct {
	Addr      string
	Databases []string
}

// Instances groups the databases by instance, in registry order (an instance comes where its first database
// does). A name outside the registry is an error.
func (s ServiceDSNs) Instances() ([]Instance, error) {
	for name := range s {
		if _, ok := Lookup(name); !ok {
			return nil, fmt.Errorf("%s: not in the database registry", name)
		}
	}
	var out []Instance
	at := map[string]int{}
	for _, d := range Databases {
		u, ok := s[d.Name]
		if !ok {
			continue
		}
		cfg, err := pgx.ParseConfig(u)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", d.Name, err)
		}
		addr := net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))
		i, ok := at[addr]
		if !ok {
			i = len(out)
			at[addr] = i
			out = append(out, Instance{Addr: addr})
		}
		out[i].Databases = append(out[i].Databases, d.Name)
	}
	return out, nil
}

// Lookup finds a registry entry by name.
func Lookup(name string) (Database, bool) {
	for _, d := range Databases {
		if d.Name == name {
			return d, true
		}
	}
	return Database{}, false
}

// CreateDatabases (cmd/migrate -create-databases, spec §3.5, §3.6) prepares every registry database present in
// dsns, connected as its owner URL's user to the maintenance database postgres of each distinct instance (the
// first database's URL on that instance gives the credentials): CREATE DATABASE (outside a transaction) and
// CREATE ROLE svc_<db> NOLOGIN when absent, REVOKE CONNECT, TEMPORARY ON DATABASE … FROM PUBLIC, GRANT CONNECT
// … TO svc_<db>. For a KindExternal database it then grants svc_<db> USAGE, CREATE on that database's schema
// public (connected to it): Ory's migrations, running as that role, own the tables they create there; no
// ALTER SCHEMA … OWNER TO, which a non-superuser cannot do on PG16 without SET on the role. A KindService
// database's schemas come from its baseline. The databases are created owned by the connecting user (the
// instance's migration owner).
//
// Idempotent, and safe against a concurrent run (duplicate_database / duplicate_object count as created). It
// creates and verifies, it does not converge: grants added by hand (another role's CONNECT, …) are not
// removed. It fails, rather than trusting statements that only WARN, when an existing database is owned by a
// role current_user neither is nor inherits from (pg_has_role USAGE: Cloud SQL's admin user is no superuser, so
// a database created by another cloudsqlsuperuser member is refused, while one owned by a role it was granted
// works), when an existing svc_<db> role is SUPERUSER, and when the resulting ACL still lets PUBLIC CONNECT or
// TEMPORARY or does not let svc_<db> CONNECT.
func CreateDatabases(ctx context.Context, dsns ServiceDSNs) error {
	insts, err := dsns.Instances()
	if err != nil {
		return err
	}
	for _, in := range insts {
		if err := createOnInstance(ctx, dsns, in); err != nil {
			return fmt.Errorf("instance %s: %w", in.Addr, err)
		}
	}
	for _, d := range Databases {
		u, ok := dsns[d.Name]
		if !ok || d.Kind != KindExternal {
			continue
		}
		if err := grantPublic(ctx, d, u); err != nil {
			return fmt.Errorf("%s: %w", d.Name, err)
		}
	}
	return nil
}

func createOnInstance(ctx context.Context, dsns ServiceDSNs, in Instance) error {
	cfg, err := pgx.ParseConfig(dsns[in.Databases[0]])
	if err != nil {
		return err
	}
	cfg.Database = "postgres"
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer conn.Close(ctx)
	for _, name := range in.Databases {
		d, _ := Lookup(name)
		if err := createDatabase(ctx, conn, d); err != nil {
			return fmt.Errorf("%s: %w", d.Name, err)
		}
	}
	return nil
}

// createDatabase prepares one database and its role on conn (database postgres), then verifies the result.
func createDatabase(ctx context.Context, conn *pgx.Conn, d Database) error {
	db, role := pgx.Identifier{d.Name}.Sanitize(), pgx.Identifier{d.Role()}.Sanitize()

	var owner sql.NullString
	var usable bool
	if err := conn.QueryRow(ctx, `SELECT pg_get_userbyid(datdba), pg_has_role(current_user, datdba, 'USAGE')
FROM pg_database WHERE datname = $1`, d.Name).Scan(&owner, &usable); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	switch {
	case !owner.Valid:
		if _, err := conn.Exec(ctx, "CREATE DATABASE "+db); err != nil && !alreadyExists(err) {
			return fmt.Errorf("create database: %w", err)
		}
	case !usable:
		// REVOKE / GRANT by a non-owner only raise WARNINGs (no error) and change nothing
		return fmt.Errorf("the database exists, owned by %q: the migration owner (current_user) is neither that role "+
			"nor a member of it, so it cannot set the database's ACL", owner.String)
	}

	var exists, super bool
	if err := conn.QueryRow(ctx, `SELECT count(*) > 0, coalesce(bool_or(rolsuper), false) FROM pg_roles WHERE rolname = $1`,
		d.Role()).Scan(&exists, &super); err != nil {
		return fmt.Errorf("%s: %w", d.Role(), err)
	}
	if super {
		return fmt.Errorf("role %s exists with SUPERUSER: it would bypass every grant; ALTER ROLE %s NOSUPERUSER first", d.Role(), d.Role())
	}
	if !exists {
		// NOLOGIN: dev's SeedRoles (SVC_DB_PASSWORD) or prod's runbook gives LOGIN PASSWORD later
		if _, err := conn.Exec(ctx, "CREATE ROLE "+role+" NOLOGIN"); err != nil && !alreadyExists(err) {
			return fmt.Errorf("%s: create role: %w", d.Role(), err)
		}
	}
	for _, stmt := range []string{
		"REVOKE CONNECT, TEMPORARY ON DATABASE " + db + " FROM PUBLIC",
		"GRANT CONNECT ON DATABASE " + db + " TO " + role,
	} {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	// a grant the server skipped is only a WARNING: check what it left
	var publicConnect, publicTemp, roleConnect bool
	if err := conn.QueryRow(ctx, `SELECT has_database_privilege('public', $1, 'CONNECT'),
  has_database_privilege('public', $1, 'TEMPORARY'), has_database_privilege($2, $1, 'CONNECT')`,
		d.Name, d.Role()).Scan(&publicConnect, &publicTemp, &roleConnect); err != nil {
		return fmt.Errorf("verify ACL: %w", err)
	}
	if publicConnect || publicTemp || !roleConnect {
		return fmt.Errorf("ACL not applied (PUBLIC CONNECT %t, PUBLIC TEMPORARY %t, %s CONNECT %t): check the database's owner and grants",
			publicConnect, publicTemp, d.Role(), roleConnect)
	}
	return nil
}

// grantPublic: an external database's role may use and create in its schema public.
func grantPublic(ctx context.Context, d Database, ownerURL string) error {
	conn, err := pgx.Connect(ctx, ownerURL)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, "GRANT USAGE, CREATE ON SCHEMA public TO "+pgx.Identifier{d.Role()}.Sanitize()); err != nil {
		return fmt.Errorf("grant on schema public: %w", err)
	}
	return nil
}

// alreadyExists: duplicate_database (42P04) or duplicate_object (42710, a role): a concurrent run created it
// between the existence check and CREATE.
func alreadyExists(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "42P04" || pgErr.Code == "42710")
}
