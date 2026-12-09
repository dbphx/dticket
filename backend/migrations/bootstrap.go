package migrations

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"github.com/jackc/pgx/v5"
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
// database's schemas come from its baseline. Idempotent. The databases are created owned by the connecting
// user (the instance's migration owner).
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
		db, role := pgx.Identifier{d.Name}.Sanitize(), pgx.Identifier{d.Role()}.Sanitize()
		var exists bool
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, d.Name).Scan(&exists); err != nil {
			return fmt.Errorf("%s: %w", d.Name, err)
		}
		if !exists {
			if _, err := conn.Exec(ctx, "CREATE DATABASE "+db); err != nil {
				return fmt.Errorf("%s: create database: %w", d.Name, err)
			}
		}
		if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, d.Role()).Scan(&exists); err != nil {
			return fmt.Errorf("%s: %w", d.Role(), err)
		}
		if !exists {
			if _, err := conn.Exec(ctx, "CREATE ROLE "+role+" NOLOGIN"); err != nil {
				return fmt.Errorf("%s: create role: %w", d.Role(), err)
			}
		}
		for _, stmt := range []string{
			"REVOKE CONNECT, TEMPORARY ON DATABASE " + db + " FROM PUBLIC",
			"GRANT CONNECT ON DATABASE " + db + " TO " + role,
		} {
			if _, err := conn.Exec(ctx, stmt); err != nil {
				return fmt.Errorf("%s: %s: %w", d.Name, stmt, err)
			}
		}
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
