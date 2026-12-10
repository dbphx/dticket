//go:build int

package migrations_test

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/migrations"
)

const svcPassword = "svc-test"

// instance is one postgres:16-alpine testcontainer, superuser dticket (database dticket).
type instance struct{ base string }

func startInstance(t *testing.T) instance {
	t.Helper()
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "postgres:16-alpine",
		tcpg.WithDatabase("dticket"), tcpg.WithUsername("dticket"), tcpg.WithPassword("dticket"),
		tcpg.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	base, err := c.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	return instance{base: base}
}

// url is the URL of database db as user:password (the base's user when user is "").
func (p instance) url(t *testing.T, user, password, db string) string {
	t.Helper()
	u, err := url.Parse(p.base)
	require.NoError(t, err)
	if user != "" {
		u.User = url.UserPassword(user, password)
	}
	u.Path = "/" + db
	return u.String()
}

// dsns is the owner URL (as user) of every registry database, without the ones in except.
func (p instance) dsns(t *testing.T, user, password string, except ...string) migrations.ServiceDSNs {
	t.Helper()
	skip := map[string]bool{}
	for _, e := range except {
		skip[e] = true
	}
	out := migrations.ServiceDSNs{}
	for _, d := range migrations.Databases {
		if !skip[d.Name] {
			out[d.Name] = p.url(t, user, password, d.Name)
		}
	}
	return out
}

func (p instance) admin(t *testing.T) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, p.base)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(ctx) })
	return conn
}

func boolQ(t *testing.T, conn *pgx.Conn, sql string, args ...any) bool {
	t.Helper()
	var b bool
	require.NoError(t, conn.QueryRow(context.Background(), sql, args...).Scan(&b), sql)
	return b
}

func dbExists(t *testing.T, conn *pgx.Conn, db string) bool {
	return boolQ(t, conn, `SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, db)
}

// requireACL: every registry database in dsns exists, only its own role may CONNECT (PUBLIC may not), and
// the role is NOLOGIN until the dev seed; an external database's public schema takes the role's tables.
func requireACL(t *testing.T, conn *pgx.Conn, dsns migrations.ServiceDSNs) {
	t.Helper()
	for _, d := range migrations.Databases {
		if _, ok := dsns[d.Name]; !ok {
			continue
		}
		require.True(t, dbExists(t, conn, d.Name), d.Name)
		require.False(t, boolQ(t, conn, `SELECT rolcanlogin FROM pg_roles WHERE rolname = $1`, d.Role()), d.Role())
		for _, o := range migrations.Databases {
			if _, ok := dsns[o.Name]; !ok {
				continue
			}
			require.Equal(t, o.Name == d.Name,
				boolQ(t, conn, `SELECT has_database_privilege($1, $2, 'CONNECT')`, o.Role(), d.Name), "%s → %s", o.Role(), d.Name)
		}
		require.False(t, boolQ(t, conn, `SELECT has_database_privilege('public', $1, 'CONNECT')`, d.Name), d.Name)
		require.False(t, boolQ(t, conn, `SELECT has_database_privilege('public', $1, 'TEMPORARY')`, d.Name), d.Name)
		if d.Kind == migrations.KindExternal {
			c, err := pgx.Connect(context.Background(), dsns[d.Name])
			require.NoError(t, err)
			require.True(t, boolQ(t, c, `SELECT has_schema_privilege($1, 'public', 'USAGE')
			  AND has_schema_privilege($1, 'public', 'CREATE')`, d.Role()), d.Name)
			require.NoError(t, c.Close(context.Background()))
		}
	}
}

// -create-databases (spec §3.5, §3.6): idempotent; the external databases only when their owner URL is set.
func TestCreateDatabasesIdempotent(t *testing.T) {
	ctx := context.Background()
	p := startInstance(t)
	conn := p.admin(t)

	six := p.dsns(t, "", "", "kratos_customer", "kratos_staff")
	require.NoError(t, migrations.CreateDatabases(ctx, six))
	require.False(t, dbExists(t, conn, "kratos_customer"), "no owner URL: not created")
	require.False(t, dbExists(t, conn, "kratos_staff"))
	requireACL(t, conn, six)

	all := p.dsns(t, "", "")
	for range 2 {
		require.NoError(t, migrations.CreateDatabases(ctx, all))
		requireACL(t, conn, all)
	}
	require.False(t, boolQ(t, conn, `SELECT has_database_privilege('svc_catalog', 'commerce', 'CONNECT')`))
	require.True(t, boolQ(t, conn, `SELECT has_database_privilege('svc_commerce', 'commerce', 'CONNECT')`))
	require.False(t, boolQ(t, conn, `SELECT has_database_privilege('svc_kratos_customer', 'kratos_staff', 'CONNECT')`))
	// spec §3.6: no ownership transfer, the schema stays the database owner's; the role gets USAGE, CREATE
	var owner string
	c, err := pgx.Connect(ctx, all["kratos_customer"])
	require.NoError(t, err)
	defer c.Close(ctx)
	require.NoError(t, c.QueryRow(ctx, `SELECT nspowner::regrole::text FROM pg_namespace WHERE nspname = 'public'`).Scan(&owner))
	require.Equal(t, "pg_database_owner", owner)

	// the baselines run on top, and again (idempotent as a whole)
	for range 2 {
		for _, d := range migrations.Services() {
			require.NoError(t, migrations.UpService(ctx, d, all[d.Name]), d.Name)
		}
	}
}

// Cloud SQL's shape: the migration owner has CREATEDB CREATEROLE but is no superuser. -create-databases, the
// baselines and the dev role seed work as that owner, and an external database's role can create its tables.
func TestCreateDatabasesAsNonSuperuser(t *testing.T) {
	ctx := context.Background()
	p := startInstance(t)
	conn := p.admin(t)
	_, err := conn.Exec(ctx, `CREATE ROLE migrator LOGIN PASSWORD 'migrator' CREATEDB CREATEROLE`)
	require.NoError(t, err)

	dsns := p.dsns(t, "migrator", "migrator")
	for range 2 {
		require.NoError(t, migrations.CreateDatabases(ctx, dsns))
	}
	requireACL(t, conn, dsns)
	for _, d := range migrations.Services() {
		require.NoError(t, migrations.UpService(ctx, d, dsns[d.Name]), d.Name)
	}
	var roles []string
	for _, d := range migrations.Databases {
		roles = append(roles, d.Role())
	}
	require.NoError(t, migrations.SeedRoles(ctx, dsns["identity"], svcPassword, roles...))

	ks, err := pgx.Connect(ctx, p.url(t, "svc_kratos_staff", svcPassword, "kratos_staff"))
	require.NoError(t, err)
	defer ks.Close(ctx)
	_, err = ks.Exec(ctx, `CREATE TABLE public.identities (id uuid PRIMARY KEY)`)
	require.NoError(t, err, "Ory's migrations, as svc_kratos_staff, create their tables in public")

	// and a role still cannot reach another database
	_, err = pgx.Connect(ctx, p.url(t, "svc_kratos_staff", svcPassword, "kratos_customer"))
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), err)
	require.Equal(t, "42501", pgErr.Code)
	cs, err := pgx.Connect(ctx, p.url(t, "svc_commerce", svcPassword, "commerce"))
	require.NoError(t, err)
	defer cs.Close(ctx)
	_, err = cs.Exec(ctx, `CREATE TABLE public.nope (id int)`)
	require.Error(t, err, "a service database's public is locked")
}

// The dev seed per database, then the event-state backfill across the two pools (cmd/migrate's
// -seed -backfill-event-state): every seeded event reaches commerce's sale projection.
func TestSeedPerServiceThenBackfill(t *testing.T) {
	ctx := context.Background()
	p := startInstance(t)
	dsns := p.dsns(t, "", "")
	require.NoError(t, migrations.CreateDatabases(ctx, dsns))
	for _, d := range migrations.Services() {
		require.NoError(t, migrations.UpService(ctx, d, dsns[d.Name]), d.Name)
		for range 2 { // idempotent
			require.NoError(t, migrations.SeedService(ctx, d.Name, dsns[d.Name]), d.Name)
		}
	}
	require.Error(t, migrations.SeedService(ctx, "payments", dsns["commerce"]))

	pool := func(name string) *pgxpool.Pool {
		cfg, err := pgxpool.ParseConfig(dsns[name])
		require.NoError(t, err)
		cfg.ConnConfig.RuntimeParams["search_path"] = name
		pl, err := pgxpool.NewWithConfig(ctx, cfg)
		require.NoError(t, err)
		t.Cleanup(pl.Close)
		return pl
	}
	cpool, mpool := pool("catalog"), pool("commerce")
	var events, catTypes, comTypes, methods int
	require.NoError(t, cpool.QueryRow(ctx, `SELECT (SELECT count(*) FROM event), (SELECT count(*) FROM ticket_type)`).Scan(&events, &catTypes))
	require.NoError(t, mpool.QueryRow(ctx, `SELECT (SELECT count(*) FROM ticket_type), (SELECT count(*) FROM payment_method_config WHERE method = 'MOCK')`).Scan(&comTypes, &methods))
	require.Equal(t, 3, events)
	require.Equal(t, 8, catTypes)
	require.Equal(t, catTypes, comTypes, "every catalog definition has its inventory row")
	require.Equal(t, 1, methods)

	n, err := catalog.BackfillEventState(ctx, cpool, 0, func(ctx context.Context, st *eventsv1.EventState) error {
		_, err := saleproj.ApplyEventState(ctx, mpool, st)
		return err
	}, slog.Default())
	require.NoError(t, err)
	require.Equal(t, events, n)
	var saleEvents int
	require.NoError(t, mpool.QueryRow(ctx, `SELECT count(*) FROM sale_event`).Scan(&saleEvents))
	require.Equal(t, events, saleEvents)
}

// -down-to=N -service=<svc>: a chain rolls back to N ≥ 1 (never below its baseline) and up again.
func TestDownServiceTo(t *testing.T) {
	ctx := context.Background()
	p := startInstance(t)
	dsns := p.dsns(t, "", "", "kratos_customer", "kratos_staff")
	require.NoError(t, migrations.CreateDatabases(ctx, dsns))
	d := migrations.Services()[2]
	require.Equal(t, "commerce", d.Name)
	require.NoError(t, migrations.UpService(ctx, d, dsns[d.Name]))
	var lines []string
	report := func(l string) { lines = append(lines, l) }
	require.ErrorContains(t, migrations.DownServiceTo(ctx, d, dsns[d.Name], 0, report), "baseline")
	require.ErrorContains(t, migrations.DownServiceTo(ctx, d, dsns[d.Name], 99, report), "above the current version")
	require.NoError(t, migrations.DownServiceTo(ctx, d, dsns[d.Name], 1, report))
	require.Contains(t, lines, "commerce: version 5 → 1")
	conn, err := pgx.Connect(ctx, dsns[d.Name])
	require.NoError(t, err)
	defer conn.Close(ctx)
	require.False(t, boolQ(t, conn, `SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'hold_line_pkey')`))
	require.NoError(t, migrations.UpService(ctx, d, dsns[d.Name]))
	require.True(t, boolQ(t, conn, `SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'hold_line_pkey')`))
}

// An existing database the migration owner does not own (nor is a member of its owner): REVOKE / GRANT would only
// raise WARNINGs and leave PUBLIC's CONNECT, so the run fails, naming the owner.
func TestCreateDatabasesRefusesForeignOwner(t *testing.T) {
	ctx := context.Background()
	p := startInstance(t)
	conn := p.admin(t)
	for _, q := range []string{
		`CREATE ROLE migrator LOGIN PASSWORD 'migrator' CREATEDB CREATEROLE`,
		`CREATE ROLE other NOLOGIN`,
		`CREATE DATABASE commerce OWNER other`,
	} {
		_, err := conn.Exec(ctx, q)
		require.NoError(t, err, q)
	}
	dsns := migrations.ServiceDSNs{"commerce": p.url(t, "migrator", "migrator", "commerce")}
	err := migrations.CreateDatabases(ctx, dsns)
	require.ErrorContains(t, err, `owned by "other"`)
	require.True(t, boolQ(t, conn, `SELECT has_database_privilege('public', 'commerce', 'CONNECT')`), "nothing changed")

	// a member of the owning role may (Cloud SQL: the admin user acting for a role it belongs to)
	_, err = conn.Exec(ctx, `GRANT other TO migrator`)
	require.NoError(t, err)
	require.NoError(t, migrations.CreateDatabases(ctx, dsns))
	require.False(t, boolQ(t, conn, `SELECT has_database_privilege('public', 'commerce', 'CONNECT')`))
	require.True(t, boolQ(t, conn, `SELECT has_database_privilege('svc_commerce', 'commerce', 'CONNECT')`))
}

// An existing svc_<db> role with SUPERUSER would bypass every grant: the run fails.
func TestCreateDatabasesRefusesSuperuserRole(t *testing.T) {
	ctx := context.Background()
	p := startInstance(t)
	conn := p.admin(t)
	_, err := conn.Exec(ctx, `CREATE ROLE svc_catalog SUPERUSER NOLOGIN`)
	require.NoError(t, err)
	err = migrations.CreateDatabases(ctx, migrations.ServiceDSNs{"catalog": p.url(t, "", "", "catalog")})
	require.ErrorContains(t, err, "svc_catalog")
	require.ErrorContains(t, err, "SUPERUSER")
}

// Every service's outbox has the nullable jsonb headers column (the saga's correlation headers).
func TestOutboxHeadersColumnEverywhere(t *testing.T) {
	dbs := testkit.StartServiceDBs(t)
	ctx := context.Background()
	for _, d := range migrations.Services() {
		conn, err := pgx.Connect(ctx, dbs.Owner(d.Name))
		require.NoError(t, err)
		var typ, nullable string
		err = conn.QueryRow(ctx, `SELECT data_type, is_nullable FROM information_schema.columns
          WHERE table_schema = $1 AND table_name = 'outbox' AND column_name = 'headers'`, d.Name).Scan(&typ, &nullable)
		require.NoError(t, err, d.Name)
		require.Equal(t, "jsonb", typ, d.Name)
		require.Equal(t, "YES", nullable, d.Name)
		_ = conn.Close(ctx)
	}
}
