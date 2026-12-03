//go:build int

package migrations_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/migrations"
	"github.com/dticket/backend/migrations/waitingroom"
)

// transitionalGrant is one cross-schema privilege a service role may still hold during the split (plan
// services-split, "Transitional grants"). TestServiceRolesIsolated exempts exactly these; every later task
// that revokes one deletes its row here, and the test then proves it is gone.
type transitionalGrant struct {
	role, table, priv string
	revokedIn         int // task number
}

// transitional is empty since Task 14: every grant of the plan's table is revoked. Task 13 revoked the waiting
// room's commerce reads (#25–#27); Task 14 the rest: the gate switch's catalog.event / show / ticket_type reads
// and its UPDATE (id) on catalog.event (wr/pg GateEventRow reads waitingroom.event_state, fed by catalog's
// events), commerce's reads of the waiting room's session / revocation / admission rows (#24: the guard reads
// commerce.wr_queue / wr_revocation, fed by the waiting room's events), and catalog's SELECT, UPDATE on the
// session (an event cancel ends the gate in the waiting room's consumer, not in catalog's transaction). Task 8
// revoked block / unblock (#14). Rollbacks re-grant by hand (migrations/ops/*.sql, each with its own test).
var transitional = []transitionalGrant{}

func allowed(role, table, priv string) bool {
	for _, g := range transitional {
		if g.role == role && g.table == table && g.priv == priv {
			return true
		}
	}
	return false
}

func schemaNames() []string {
	var out []string
	for _, s := range migrations.Schemas {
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
// exist in the cluster (StartPG created them), so the "only if absent" path runs here.
func TestUpAllFreshAndRepeat(t *testing.T) {
	ctx := context.Background()
	u := freshDB(t, "upall_fresh")
	db, err := sql.Open("pgx", u)
	require.NoError(t, err)
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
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

	require.NoError(t, migrations.UpAll(ctx, u))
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
	require.NoError(t, migrations.UpAll(ctx, u, "all"))
	require.Equal(t, first, dbState(t, conn), "a second UpAll changes nothing")
	require.NoError(t, migrations.UpAll(ctx, u, "commerce"))
	require.Equal(t, first, dbState(t, conn), "-service=commerce changes nothing either")
	require.Error(t, migrations.UpAll(ctx, u, "billing"), "unknown schema refused")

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

// Every svc_* role reads and writes only its own schema: SELECT on any other schema's table or view (public
// included) fails with 42501, it holds no INSERT/UPDATE/DELETE there, no USAGE/SELECT on another schema's
// sequences and no USAGE on another service schema, except the transitional allow-list. Its own tables: full
// DML, but not the goose bookkeeping; its own sequences: USAGE, SELECT.
func TestServiceRolesIsolated(t *testing.T) {
	ctx := context.Background()
	base := testkit.StartPG(t)
	conn, err := pgx.Connect(ctx, base)
	require.NoError(t, err)
	defer conn.Close(ctx)
	asRole, err := pgx.Connect(ctx, base) // SET LOCAL ROLE svc_* in its transactions
	require.NoError(t, err)
	defer asRole.Close(ctx)

	roles := map[string]bool{}
	for _, s := range schemaNames() {
		roles["svc_"+s] = true
	}
	for _, g := range transitional {
		require.True(t, roles[g.role], "allow-list role %s", g.role)
		require.NotEqual(t, strings.TrimPrefix(g.role, "svc_"), strings.Split(g.table, ".")[0], "allow-list names a foreign table")
		require.Contains(t, []string{"SELECT", "INSERT", "UPDATE", "DELETE"}, g.priv)
		// each transitional grant is in place until the task that revokes it (that task deletes its row here)
		var has bool
		require.NoError(t, conn.QueryRow(ctx, `SELECT has_table_privilege($1, $2, $3)`, g.role, g.table, g.priv).Scan(&has))
		require.True(t, has, "transitional %s %s on %s", g.role, g.priv, g.table)
	}

	in := "('public','" + strings.Join(schemaNames(), "','") + "')"
	// tables, partitioned tables, views and materialized views; sequences apart
	const rels = `SELECT n.nspname || '.' || c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	  WHERE n.nspname IN %s AND c.relkind IN (%s) ORDER BY 1`
	rows, err := conn.Query(ctx, fmt.Sprintf(rels, in, `'r','p','v','m'`))
	require.NoError(t, err)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	rows, err = conn.Query(ctx, fmt.Sprintf(rels, in, `'S'`))
	require.NoError(t, err)
	sequences, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	var legacyRels int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
	  WHERE n.nspname = 'public' AND c.relkind IN ('r','p','v','m')`).Scan(&legacyRels))
	initSet := []string{"audit_log", "goose_db_version", "inbox", "job", "outbox", "periodic_lease"}
	// tables of an extracted service, beside its init set (moved from public or new)
	extracted := map[string][]string{"ticketing": {"order_snapshot", "order_state", "ticket", "ticket_signing_key", "checkin_gate", "checkin_device", "checkin_scan", "checkin_scan_rejected", "show_schedule"}, "notification": {"email_message"},
		// new in 00021 (customer projection), 00023 (sale state); moved from public in 00026
		"commerce": {"customer_proj", "sale_event", "sale_show", "wr_queue", "wr_revocation", "ticket_type", "ticket_type_bucket", "show_seat", "show_section",
			"hold", "hold_line", "customer_show_quota", "orders", "order_item", "order_status_history", "payment_attempt",
			"payment_callback_log", "payment_incident", "payment_method_config", "refund_batch", "refund", "refund_item",
			"idempotency_key", "risk_checkout_event", "risk_flag", "instance_heartbeat",
			"payment_gateway_health"}, // new in commerce/00011 (GO-API-127: gateway call counts of every pod)
		// new in 00025 (catalog.availability); moved from public in 00026 (ticket_type was catalog_ticket_type_def)
		"catalog": {"availability_proj", "category", "venue", "venue_section", "seat", "media_asset", "event",
			"event_slug_history", "show", "ticket_type"},
		"identity": {"customer", "otp_challenge", "session"}, // moved from public in 00022
		// new in waitingroom/00002 (Task 13 projections) and 00003 (event_state); moved from public in 00029
		"waitingroom": {"carried_order", "event_availability", "event_state", "waiting_room_session", "waiting_room_ticket",
			"waiting_room_admission", "waiting_room_revocation", "waiting_room_serving_log", "waiting_room_open_batch",
			"waiting_room_flag"}}
	nExtracted := 0
	for _, x := range extracted {
		nExtracted += len(x)
	}
	require.Len(t, tables, legacyRels+len(initSet)*len(schemaNames())+nExtracted, "public plus exactly the init set per schema, plus the extracted tables")
	// public is empty of live tables since Task 14: only the legacy init set (history) and goose's bookkeeping
	var public []string
	for _, tbl := range tables {
		if name, ok := strings.CutPrefix(tbl, "public."); ok {
			public = append(public, name)
		}
	}
	require.Equal(t, initSet, public, "public holds the legacy infrastructure tables only")
	for _, s := range schemaNames() {
		var got []string
		for _, tbl := range tables {
			if name, ok := strings.CutPrefix(tbl, s+"."); ok {
				got = append(got, name)
			}
		}
		want := append(append([]string{}, initSet...), extracted[s]...)
		sort.Strings(want)
		require.Equal(t, want, got, "relations of %s", s)
		require.Contains(t, sequences, s+".outbox_seq")
		require.Contains(t, sequences, s+".job_id_seq")
	}

	for _, own := range schemaNames() {
		role := "svc_" + own
		t.Run(role, func(t *testing.T) {
			for _, other := range schemaNames() {
				var usage bool
				require.NoError(t, conn.QueryRow(ctx, `SELECT has_schema_privilege($1, $2, 'USAGE')`, role, other).Scan(&usage))
				if other == own {
					var create bool
					require.NoError(t, conn.QueryRow(ctx, `SELECT has_schema_privilege($1, $2, 'CREATE')`, role, other).Scan(&create))
					require.True(t, usage && create, "USAGE, CREATE on own schema")
					continue
				}
				exempt := false
				for _, g := range transitional {
					exempt = exempt || (g.role == role && strings.HasPrefix(g.table, other+"."))
				}
				if !exempt {
					require.False(t, usage, "USAGE on schema %s", other)
				}
			}

			for _, seq := range sequences {
				var usage, sel bool
				require.NoError(t, conn.QueryRow(ctx, `SELECT has_sequence_privilege($1, $2, 'USAGE'), has_sequence_privilege($1, $2, 'SELECT')`,
					role, seq).Scan(&usage, &sel))
				if strings.HasPrefix(seq, own+".") {
					require.True(t, usage && sel, "USAGE, SELECT on own sequence %s", seq)
				} else {
					require.False(t, usage || sel, "USAGE/SELECT on %s", seq)
				}
			}

			tx, err := asRole.Begin(ctx)
			require.NoError(t, err)
			defer tx.Rollback(ctx) //nolint:errcheck
			_, err = tx.Exec(ctx, `SET LOCAL ROLE `+role)
			require.NoError(t, err)
			for _, tbl := range tables {
				schema := strings.Split(tbl, ".")[0]
				_, err := tx.Exec(ctx, `SAVEPOINT p`)
				require.NoError(t, err)
				_, selErr := tx.Exec(ctx, `SELECT 1 FROM `+tbl+` LIMIT 0`)
				_, err = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT p`)
				require.NoError(t, err)
				var ins, upd, del, trunc, refs, trig bool
				require.NoError(t, conn.QueryRow(ctx, `SELECT has_table_privilege($1, $2, 'INSERT'), has_table_privilege($1, $2, 'UPDATE'),
				  has_table_privilege($1, $2, 'DELETE'), has_table_privilege($1, $2, 'TRUNCATE'), has_table_privilege($1, $2, 'REFERENCES'),
				  has_table_privilege($1, $2, 'TRIGGER')`, role, tbl).Scan(&ins, &upd, &del, &trunc, &refs, &trig))
				if schema != own {
					require.False(t, trunc || refs || trig, "TRUNCATE / REFERENCES / TRIGGER on %s", tbl)
				}
				if schema == own {
					require.NoError(t, selErr, "SELECT %s", tbl)
					writable := !strings.HasSuffix(tbl, ".goose_db_version")
					require.Equal(t, []bool{writable, writable, writable}, []bool{ins, upd, del}, "DML on %s", tbl)
					continue
				}
				if !allowed(role, tbl, "SELECT") {
					require.Equal(t, "42501", pgCode(selErr), "SELECT %s as %s", tbl, role)
				}
				for priv, has := range map[string]bool{"INSERT": ins, "UPDATE": upd, "DELETE": del} {
					if !allowed(role, tbl, priv) {
						require.False(t, has, "%s on %s", priv, tbl)
					}
				}
			}

			// column grants: has_table_privilege does not see them (Task 13's UPDATE (id) on catalog.event hid
			// there), and a column grant is enough for a row lock (FOR SHARE) or a read of that column
			rows, err := conn.Query(ctx, `SELECT n.nspname || '.' || c.relname || '.' || a.attname || ' ' || p.priv
			  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			  JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
			  CROSS JOIN unnest(ARRAY['SELECT', 'INSERT', 'UPDATE', 'REFERENCES']) p(priv)
			  WHERE n.nspname IN `+in+` AND n.nspname <> $2 AND c.relkind IN ('r','p','v','m')
			    AND has_column_privilege($1, c.oid, a.attnum, p.priv) ORDER BY 1`, role, own)
			require.NoError(t, err)
			cols, err := pgx.CollectRows(rows, pgx.RowTo[string])
			require.NoError(t, err)
			var foreign []string
			for _, c := range cols {
				f := strings.Fields(c)
				parts := strings.Split(f[0], ".")
				if !allowed(role, parts[0]+"."+parts[1], f[1]) {
					foreign = append(foreign, c)
				}
			}
			require.Empty(t, foreign, "%s holds column privileges on another schema's tables", role)
		})
	}

	// a service's own DSN: its role, its schema first, unqualified SQL lands in its tables
	svc, err := pgx.Connect(ctx, testkit.ServiceURL(t, base, "commerce"))
	require.NoError(t, err)
	defer svc.Close(ctx)
	var user, schema string
	require.NoError(t, svc.QueryRow(ctx, `SELECT current_user, current_schema()`).Scan(&user, &schema))
	require.Equal(t, []string{"svc_commerce", "commerce"}, []string{user, schema})
	_, err = svc.Exec(ctx, `INSERT INTO outbox (id, aggregate, key, type, payload) VALUES (gen_random_uuid(), 'order', 'o-1', 'order.paid', '{}')`)
	require.NoError(t, err)
	var n int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM commerce.outbox`).Scan(&n))
	require.Equal(t, 1, n)
	_, err = svc.Exec(ctx, `SELECT 1 FROM orders LIMIT 0`)
	require.NoError(t, err, "commerce's moved tables resolve unqualified")
	_, err = svc.Exec(ctx, `SELECT 1 FROM catalog.event LIMIT 0`)
	require.Equal(t, "42501", pgCode(err), "catalog's tables are not commerce's")
	_, err = svc.Exec(ctx, `SELECT 1 FROM public.audit_log LIMIT 0`)
	require.Equal(t, "42501", pgCode(err), "nor the legacy ones")
	cat, err := pgx.Connect(ctx, testkit.ServiceURL(t, base, "catalog"))
	require.NoError(t, err)
	defer cat.Close(ctx)
	var def string
	require.NoError(t, cat.QueryRow(ctx, `SELECT to_regclass('ticket_type')::text`).Scan(&def))
	require.Equal(t, "ticket_type", def, "catalog's unqualified ticket_type is its definition table")
	_, err = cat.Exec(ctx, `SELECT 1 FROM commerce.ticket_type LIMIT 0`)
	require.Equal(t, "42501", pgCode(err), "commerce's inventory is not catalog's")
	_, err = svc.Exec(ctx, `INSERT INTO goose_db_version (version_id, is_applied) VALUES (99, true)`)
	require.Equal(t, "42501", pgCode(err), "no writes to the migration bookkeeping")
}

// No column default calls nextval on a sequence of another schema: each schema owns its outbox_seq (and
// job_id_seq), so moving or dropping one schema never breaks another's inserts.
func TestSchemaLocalSequences(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testkit.StartPG(t))
	require.NoError(t, err)
	defer conn.Close(ctx)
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
	for _, s := range append([]string{"public"}, schemaNames()...) {
		require.Contains(t, local, s+".outbox.seq -> "+s+".outbox_seq")
		require.Contains(t, local, s+".job.id -> "+s+".job_id_seq")
	}
}

// Rolling the legacy chain back below 00018 never drops data: with a row in any service-schema table it fails
// and changes nothing; on an empty install it removes the schemas (init objects and goose tables included),
// and UpAll afterwards rebuilds the same state. A later per-schema migration must be rolled back first
// (migrations.DownService, cmd/migrate -down-service).
func TestSchemasDown(t *testing.T) {
	ctx := context.Background()
	u := testkit.LegacyURL(t, testkit.StartPG(t)) // goose's goose_db_version: the legacy chain's, public
	conn, err := pgx.Connect(ctx, u)
	require.NoError(t, err)
	defer conn.Close(ctx)
	before := dbState(t, conn)
	db, err := sql.Open("pgx", u)
	require.NoError(t, err)
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	require.NoError(t, err)

	// a schema chain past 00001_init is rolled back first (00029, 00026, 00020 and 00018 Down refuse otherwise,
	// naming it); waitingroom first to its 00002 (00029 Down: its 00003 holds the triggers on the moved tables)
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=waitingroom")
	waitingroomDownTo(t, u, 2)
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=commerce")
	require.NoError(t, migrations.DownService(ctx, u, "commerce"))
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=catalog")
	require.NoError(t, migrations.DownService(ctx, u, "catalog"))
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=notification")
	require.NoError(t, migrations.DownService(ctx, u, "notification"))
	_, err = p.DownTo(ctx, 17)
	require.ErrorContains(t, err, "-down-service=identity")
	require.NoError(t, migrations.DownService(ctx, u, "identity"))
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
	require.NoError(t, migrations.DownService(ctx, u, "ticketing"))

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

	require.NoError(t, migrations.UpAll(ctx, u))
	require.Equal(t, before, dbState(t, conn), "UpAll after the rollback rebuilds the same state")

	// per-schema rollback, then UpAll again
	require.NoError(t, migrations.DownService(ctx, u, "commerce"))
	var outbox *string
	require.NoError(t, conn.QueryRow(ctx, `SELECT to_regclass('commerce.outbox')::text`).Scan(&outbox))
	require.Nil(t, outbox, "commerce chain rolled back")
	require.NoError(t, migrations.UpAll(ctx, u))
	require.Equal(t, before, dbState(t, conn))
	require.Error(t, migrations.DownService(ctx, u, "billing"))
}
