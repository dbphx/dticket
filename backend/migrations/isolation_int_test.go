//go:build int

package migrations_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/migrations"
)

// asRole is the database's owner URL as role (testkit.ServicePassword), without search_path: a session then
// gets the role's default.
func asRole(t *testing.T, ownerURL, role string) string {
	t.Helper()
	u, err := url.Parse(ownerURL)
	require.NoError(t, err)
	u.User = url.UserPassword(role, testkit.ServicePassword)
	q := u.Query()
	q.Del("search_path")
	u.RawQuery = q.Encode()
	return u.String()
}

func sqlState(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// One container, all eight registry databases (spec §7, replaces TestServiceRolesIsolated): every svc_x logs in
// to its own database only (any other: 42501, the database ACL); in a service database its default search_path
// is x and public is locked (CREATE: 42501); in an external database (Ory Kratos) it creates its tables in public.
func TestDatabasesIsolated(t *testing.T) {
	ctx := context.Background()
	dbs := testkit.StartServiceDBs(t)
	for _, r := range migrations.Databases {
		for _, d := range migrations.Databases {
			t.Run(r.Role()+"@"+d.Name, func(t *testing.T) {
				conn, err := pgx.Connect(ctx, asRole(t, dbs.Owner(d.Name), r.Role()))
				if r.Name != d.Name {
					require.Error(t, err, "a role reaches only its own database")
					require.Equal(t, "42501", sqlState(err), "%v", err)
					return
				}
				require.NoError(t, err)
				defer conn.Close(ctx)
				var db, user string
				require.NoError(t, conn.QueryRow(ctx, `SELECT current_database(), current_user`).Scan(&db, &user))
				require.Equal(t, []string{d.Name, r.Role()}, []string{db, user})
				_, err = conn.Exec(ctx, `CREATE TABLE public.x ()`)
				if d.Kind == migrations.KindExternal {
					require.NoError(t, err, "Ory's migrations, as %s, create their tables in public", r.Role())
					return
				}
				require.Equal(t, "42501", sqlState(err), "a service database's public is locked: %v", err)
				var sp string
				require.NoError(t, conn.QueryRow(ctx, `SHOW search_path`).Scan(&sp))
				require.Equal(t, d.Name, sp, "the role's default search_path")
			})
		}
	}

	// Service: the shape of a service's DATABASE_URL — its role, its schema, unqualified SQL in its tables
	for _, d := range migrations.Services() {
		conn, err := pgx.Connect(ctx, dbs.Service(t, d.Name))
		require.NoError(t, err, d.Name)
		var db, user, schema string
		require.NoError(t, conn.QueryRow(ctx, `SELECT current_database(), current_user, current_schema()`).Scan(&db, &user, &schema))
		require.Equal(t, []string{d.Name, d.Role(), d.Name}, []string{db, user, schema})
		var outbox *string
		require.NoError(t, conn.QueryRow(ctx, `SELECT to_regclass('outbox')::text`).Scan(&outbox))
		require.NotNil(t, outbox, "%s: its baseline is applied", d.Name)
		_, err = conn.Exec(ctx, `INSERT INTO goose_db_version (version_id, is_applied) VALUES (99, true)`)
		require.Equal(t, "42501", sqlState(err), "%s: no writes to the migration bookkeeping", d.Name)
		require.NoError(t, conn.Close(ctx))
	}
}

// No column default calls nextval on a sequence of another schema: each schema owns its outbox_seq (and
// job_id_seq), so the six baselines compose into one test database and each splits off on its own.
func TestSchemaLocalSequences(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testkit.StartPG(t))
	require.NoError(t, err)
	defer conn.Close(ctx)
	var db string
	require.NoError(t, conn.QueryRow(ctx, `SELECT current_database()`).Scan(&db))
	require.Equal(t, "dticket_test", db)
	const q = `SELECT tn.nspname || '.' || t.relname || '.' || a.attname || ' -> ' || sn.nspname || '.' || s.relname
	  FROM pg_attrdef d
	  JOIN pg_class t ON t.oid = d.adrelid
	  JOIN pg_namespace tn ON tn.oid = t.relnamespace
	  JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum
	  JOIN pg_depend dep ON dep.classid = 'pg_attrdef'::regclass AND dep.objid = d.oid AND dep.refclassid = 'pg_class'::regclass
	  JOIN pg_class s ON s.oid = dep.refobjid AND s.relkind = 'S'
	  JOIN pg_namespace sn ON sn.oid = s.relnamespace
	  WHERE %s ORDER BY 1`
	rows, err := conn.Query(ctx, fmt.Sprintf(q, `tn.nspname <> sn.nspname`))
	require.NoError(t, err)
	cross, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Empty(t, cross)

	rows, err = conn.Query(ctx, fmt.Sprintf(q, `t.relname IN ('outbox', 'job') AND tn.nspname = sn.nspname`))
	require.NoError(t, err)
	local, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	for _, d := range migrations.Services() {
		require.Contains(t, local, d.Name+".outbox.seq -> "+d.Name+".outbox_seq")
		require.Contains(t, local, d.Name+".job.id -> "+d.Name+".job_id_seq")
	}
	var public int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public'`).Scan(&public))
	require.Zero(t, public, "public holds nothing: no legacy chain in the test database")
}

// The baselines are schema-only (pg_dump --schema-only), so rows the legacy chains inserted as reference data are
// carried by a forward migration: the production gateways of payment_method_config (legacy 00005).
func TestBaselinesCarryReferenceRows(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testkit.StartPG(t))
	require.NoError(t, err)
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT method || ' ' || provider || ' ' || enabled || ' ' || fee_bps || ' ' || fee_fixed || ' ' ||
	    label || ' ' || sort_order FROM commerce.payment_method_config ORDER BY sort_order`)
	require.NoError(t, err)
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, []string{"VNPAY VNPAY true 0 0 VNPay 1", "MOMO MOMO true 0 0 Ví MoMo 2"}, got)
}
