//go:build int

package legacy_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpg "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/migrations/legacy"
	"github.com/dticket/backend/migrations/legacy/waitingroom"
)

// startLegacyPG starts postgres:16-alpine, builds the legacy monolith with legacy.UpAll (schema public plus
// the six service schemas, one database) and returns the owner's URL with testkit.TestSearchPath: what
// testkit.StartPG built before the per-service baselines, kept for the legacy chains' own tests.
func startLegacyPG(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	c, err := tcpg.Run(ctx, "postgres:16-alpine",
		tcpg.WithDatabase("dticket"), tcpg.WithUsername("dticket"), tcpg.WithPassword("dticket"),
		tcpg.BasicWaitStrategies())
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(c) })
	base, err := c.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	require.NoError(t, legacy.UpAll(ctx, base))
	return withSearchPathParam(t, base, testkit.TestSearchPath)
}

// legacyURL is baseURL (the owner) with search_path=public: the legacy goose chain's bookkeeping
// (public.goose_db_version).
func legacyURL(t *testing.T, baseURL string) string {
	t.Helper()
	return withSearchPathParam(t, baseURL, "public")
}

func withSearchPathParam(t *testing.T, raw, searchPath string) string {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", searchPath)
	u.RawQuery = q.Encode()
	return u.String()
}

func schemaNames() []string {
	var out []string
	for _, s := range legacy.Schemas {
		out = append(out, s.Schema)
	}
	return out
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// withoutSearchPath drops the search_path parameter: a session then gets the role's default.
func withoutSearchPath(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	q := u.Query()
	q.Del("search_path")
	u.RawQuery = q.Encode()
	return u.String()
}

// dbState is everything the migrations define, as sorted text rows (schemas, columns with defaults,
// indexes, roles, grants, default privileges, role settings, goose versions).
func dbState(t *testing.T, conn *pgx.Conn) []string {
	t.Helper()
	ctx := context.Background()
	in := "('public','" + strings.Join(schemaNames(), "','") + "')"
	queries := []string{
		`SELECT 'schema ' || nspname || ' ' || coalesce(nspacl::text, '') FROM pg_namespace WHERE nspname IN ` + in,
		`SELECT 'col ' || table_schema || '.' || table_name || '.' || column_name || ' ' || data_type || ' ' ||
		   is_nullable || ' ' || coalesce(column_default, '') FROM information_schema.columns WHERE table_schema IN ` + in,
		`SELECT 'index ' || schemaname || ' ' || indexdef FROM pg_indexes WHERE schemaname IN ` + in,
		`SELECT 'role ' || rolname || ' login=' || rolcanlogin FROM pg_roles WHERE rolname LIKE 'svc\_%'`,
		`SELECT 'grant ' || grantee || ' ' || table_schema || '.' || table_name || ' ' || privilege_type
		   FROM information_schema.role_table_grants WHERE grantee LIKE 'svc\_%'`,
		`SELECT 'defacl ' || n.nspname || ' ' || d.defaclobjtype::text || ' ' || d.defaclacl::text
		   FROM pg_default_acl d JOIN pg_namespace n ON n.oid = d.defaclnamespace`,
		`SELECT 'setting ' || r.rolname || ' ' || array_to_string(s.setconfig, ',')
		   FROM pg_db_role_setting s JOIN pg_roles r ON r.oid = s.setrole`,
		`SELECT 'goose public ' || version_id FROM public.goose_db_version WHERE is_applied`,
	}
	for _, s := range schemaNames() {
		queries = append(queries, fmt.Sprintf(`SELECT 'goose %[1]s ' || version_id FROM %[1]s.goose_db_version WHERE is_applied`, s))
	}
	var out []string
	for _, q := range queries {
		rows, err := conn.Query(ctx, q+` ORDER BY 1`)
		require.NoError(t, err, q)
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err, q)
		out = append(out, got...)
	}
	return out
}

// UpAll on a database at the last pre-split version with data (the live upgrade), then again: the second
// run changes nothing; the legacy rows stay in public, the service schemas are created with their own empty
// tables, and the owner role's default search_path lists the service schemas first. The roles already
// exist in the cluster (startLegacyPG created them), so the "only if absent" path runs here.
func TestUpAllFreshAndRepeat(t *testing.T) {
	ctx := context.Background()
	u := freshDB(t, "upall_fresh")
	db, err := sql.Open("pgx", u)
	require.NoError(t, err)
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, legacy.FS)
	require.NoError(t, err)
	_, err = p.UpTo(ctx, 17)
	require.NoError(t, err)
	conn, err := pgx.Connect(ctx, u)
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `INSERT INTO outbox (id, aggregate, key, type, payload)
	  VALUES (gen_random_uuid(), 'order', 'o-1', 'order.paid', '{"orderId":"o-1"}')`)
	require.NoError(t, err)
	// a paid order's ticket e-mail with its two tickets and a pending email.send job (00020 and
	// notification/00002 move and backfill them)
	var ord, ev, msg string
	require.NoError(t, conn.QueryRow(ctx, `WITH c AS (INSERT INTO category (name) VALUES ('c') RETURNING id),
	  v AS (INSERT INTO venue (name, province_code) VALUES ('v','79') RETURNING id),
	  e AS (INSERT INTO event (slug, title, category_id, organizer_name) SELECT 'ev-up','Event up',c.id,'org' FROM c RETURNING id),
	  s AS (INSERT INTO show (event_id, venue_id, starts_at, ends_at) SELECT e.id, v.id, now()+interval '1 day', now()+interval '2 day' FROM e, v RETURNING id, event_id),
	  cu AS (INSERT INTO customer (email) VALUES ('up@b.vn') RETURNING id),
	  tt AS (INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity, sale_starts_at, sale_ends_at)
	    SELECT s.id, 1, 'GA', 'GA', 1, 'GA', 10, now(), now() + interval '1 day' FROM s RETURNING id),
	  o AS (INSERT INTO orders (code, customer_id, event_id, show_id, status, subtotal_amount, total_amount, pricing_snapshot)
	    SELECT 'DT261130UP0001', cu.id, s.event_id, s.id, 'PAID', 2, 2, '{}' FROM s, cu RETURNING id, event_id, show_id),
	  i AS (INSERT INTO order_item (order_id, ticket_type_id, unit_price) SELECT o.id, tt.id, 1 FROM o, tt, generate_series(1, 2) RETURNING id, order_id),
	  tk AS (INSERT INTO ticket (order_id, order_item_id, event_id, show_id, code)
	    SELECT o.id, i.id, o.event_id, o.show_id, CASE WHEN row_number() OVER (ORDER BY i.id) = 1 THEN 'ZZZZZ00001' ELSE 'AAAAA00002' END FROM o JOIN i ON i.order_id = o.id)
	  SELECT o.id::text, o.event_id::text FROM o`).Scan(&ord, &ev))
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO email_message (order_id, to_addr, subject, html, text, status)
	  VALUES ($1, 'up@b.vn', 's', 'h', 't', 'QUEUED') RETURNING id::text`, ord).Scan(&msg))
	_, err = conn.Exec(ctx, `INSERT INTO job (queue, dedupe_key, payload, run_at, locked_until) VALUES ('email.send', 'email.send:' || $1, '{}', now(), now() + interval '1 minute')`, msg)
	require.NoError(t, err)

	require.NoError(t, legacy.UpAll(ctx, u))
	var gotEv string
	var codes []string
	require.NoError(t, conn.QueryRow(ctx, `SELECT event_id::text, ticket_codes FROM notification.email_message WHERE id = $1`, msg).Scan(&gotEv, &codes))
	require.Equal(t, ev, gotEv, "event_id backfilled from orders")
	require.Equal(t, []string{"AAAAA00002", "ZZZZZ00001"}, codes, "ticket_codes backfilled from ticketing.ticket, sorted")
	var jobs, legacyJobs int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FILTER (WHERE locked_until > now()) FROM notification.job WHERE dedupe_key = 'email.send:' || $1`, msg).Scan(&jobs))
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM public.job WHERE queue = 'email.send'`).Scan(&legacyJobs))
	require.Equal(t, []int{1, 0}, []int{jobs, legacyJobs}, "the pending send moved with its lease")
	first := dbState(t, conn)
	require.NoError(t, legacy.UpAll(ctx, u, "all"))
	require.Equal(t, first, dbState(t, conn), "a second UpAll changes nothing")
	require.NoError(t, legacy.UpAll(ctx, u, "commerce"))
	require.Equal(t, first, dbState(t, conn), "-service=commerce changes nothing either")
	require.Error(t, legacy.UpAll(ctx, u, "billing"), "unknown schema refused")

	require.Contains(t, first, "goose public 18")
	for _, s := range schemaNames() {
		require.Contains(t, first, "goose "+s+" 1")
		var n int
		require.NoError(t, conn.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s.outbox`, s)).Scan(&n))
		if s == "identity" { // identity/00002: one state event per existing customer (the customer_proj backfill)
			continue
		}
		if s == "commerce" { // commerce/00002: the unpublished public row moved (below)
			require.Equal(t, 1, n)
			continue
		}
		require.Zero(t, n, "%s.outbox starts empty", s)
		require.Contains(t, first, "role svc_"+s+" login=false", "NOLOGIN group")
	}
	// 00022 moved customer to identity; identity/00002 wrote its state snapshot (version 1, not bumped) for the
	// relay, as identity.EmitState would (protojson: zero values omitted, int64 as a string)
	var cust, payload string
	require.NoError(t, conn.QueryRow(ctx, `SELECT id::text FROM identity.customer WHERE email = 'up@b.vn'`).Scan(&cust))
	require.NoError(t, conn.QueryRow(ctx, `SELECT payload::text FROM identity.outbox WHERE type = 'identity.customer.state' AND key = $1 AND aggregate = 'customer'`,
		cust).Scan(&payload))
	require.JSONEq(t, `{"customerId":"`+cust+`","status":"active","email":"up@b.vn","version":"1"}`, payload)
	var states int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM identity.outbox`).Scan(&states))
	require.Equal(t, 1, states, "one state event per customer, written once (a second UpAll adds none)")
	require.Contains(t, first, "goose identity 2")
	var legacy int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM public.outbox WHERE key = 'o-1'`).Scan(&legacy))
	require.Zero(t, legacy, "the unpublished order.paid moved to commerce.outbox (commerce/00002)")
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM commerce.outbox WHERE key = 'o-1' AND published_at IS NULL`).Scan(&legacy))
	require.Equal(t, 1, legacy)

	// a session without search_path gets the role default; the URL's (the apps') wins over it
	plain, err := pgx.Connect(ctx, withoutSearchPath(t, u))
	require.NoError(t, err)
	defer plain.Close(ctx)
	var sp string
	require.NoError(t, plain.QueryRow(ctx, `SHOW search_path`).Scan(&sp))
	require.Equal(t, "commerce, catalog, identity, waitingroom, ticketing, notification, public", sp,
		"every service schema before public (Task 14: public holds no live table; e2e and tools qualify repeated names)")
	require.NoError(t, conn.QueryRow(ctx, `SHOW search_path`).Scan(&sp))
	require.Equal(t, "public", sp)
}

// Rolling the legacy chain back below 00018 never drops data: with a row in any service-schema table it fails
// and changes nothing; on an empty install it removes the schemas (init objects and goose tables included),
// and UpAll afterwards rebuilds the same state. A later per-schema migration must be rolled back first
// (legacy.DownService, cmd/migrate -down-service).
func TestSchemasDown(t *testing.T) {
	ctx := context.Background()
	u := legacyURL(t, startLegacyPG(t)) // goose's goose_db_version: the legacy chain's, public
	conn, err := pgx.Connect(ctx, u)
	require.NoError(t, err)
	defer conn.Close(ctx)
	before := dbState(t, conn)
	db, err := sql.Open("pgx", u)
	require.NoError(t, err)
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, legacy.FS)
	require.NoError(t, err)

	// a schema chain past 00001_init is rolled back first (00029, 00026, 00020 and 00018 Down refuse otherwise,
	// naming it); waitingroom first to its 00002 (00029 Down: its 00003 holds the triggers on the moved tables)
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=waitingroom")
	waitingroomDownTo(t, u, 2)
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=commerce")
	require.NoError(t, legacy.DownService(ctx, u, "commerce"))
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=catalog")
	require.NoError(t, legacy.DownService(ctx, u, "catalog"))
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=notification")
	require.NoError(t, legacy.DownService(ctx, u, "notification"))
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=identity")
	require.NoError(t, legacy.DownService(ctx, u, "identity"))
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=waitingroom") // waitingroom/00002 (Task 13 projections)
	// back to its 00001_init only (its empty init tables are what the checks below use)
	wcfg, err := pgx.ParseConfig(u)
	require.NoError(t, err)
	wcfg.RuntimeParams["search_path"] = "waitingroom"
	wdb := stdlib.OpenDB(*wcfg)
	defer wdb.Close()
	wstore, err := database.NewStore(database.DialectPostgres, "waitingroom.goose_db_version")
	require.NoError(t, err)
	wp, err := goose.NewProvider("", wdb, waitingroom.FS, goose.WithStore(wstore))
	require.NoError(t, err)
	_, err = wp.DownTo(ctx, 1)
	require.NoError(t, err)
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=ticketing")
	require.NoError(t, legacy.DownService(ctx, u, "ticketing"))

	_, err = conn.Exec(ctx, `INSERT INTO waitingroom.outbox (id, aggregate, key, type, payload) VALUES (gen_random_uuid(), 'order', 'o-1', 'order.paid', '{}')`)
	require.NoError(t, err)
	withRow := dbState(t, conn)
	_, err = p.DownTo(ctx, 17)
	require.Error(t, err, "a row in waitingroom.outbox blocks the rollback")
	require.Contains(t, err.Error(), "waitingroom.outbox")
	require.Equal(t, withRow, dbState(t, conn), "a refused rollback changes nothing")

	_, err = conn.Exec(ctx, `DELETE FROM waitingroom.outbox`)
	require.NoError(t, err)
	_, err = p.DownTo(ctx, 17)
	require.NoError(t, err, "an empty install rolls back")
	var schemas int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM pg_namespace WHERE nspname IN ('`+strings.Join(schemaNames(), "','")+`')`).Scan(&schemas))
	require.Zero(t, schemas)

	require.NoError(t, legacy.UpAll(ctx, u))
	require.Equal(t, before, dbState(t, conn), "UpAll after the rollback rebuilds the same state")

	// per-schema rollback, then UpAll again
	require.NoError(t, legacy.DownService(ctx, u, "commerce"))
	var outbox *string
	require.NoError(t, conn.QueryRow(ctx, `SELECT to_regclass('commerce.outbox')::text`).Scan(&outbox))
	require.Nil(t, outbox, "commerce chain rolled back")
	require.NoError(t, legacy.UpAll(ctx, u))
	require.Equal(t, before, dbState(t, conn))
	require.Error(t, legacy.DownService(ctx, u, "billing"))
}
