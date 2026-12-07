//go:build int

package migrations_test

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/migrations"
)

// Expected columns transcribed from 00001_waiting_room.sql and 00002_admin.sql (+ waitingroom/00005: hard_pause_*).
var expected = map[string][]string{
	"waiting_room_session":       {"id", "queue_id", "epoch", "state", "prequeue_at", "opens_at", "closes_at", "rate", "burst", "max_active", "hold_rate", "hold_budget", "admission_ttl_s", "redeem_window_s", "auto_brake", "hard_pause", "require_phone_verified", "turnstile_mode", "message_vi", "message_en", "issued_ceiling", "created_by", "created_at", "updated_at", "hard_pause_cleared_at", "event_id", "hard_pause_auto", "hard_pause_reason", "hard_pause_at"},
	"waiting_room_ticket":        {"session_id", "customer_id", "seq", "status", "first_try_at_clock", "joined_at", "updated_at", "client_ip", "device_hash"},
	"waiting_room_admission":     {"jti", "session_id", "customer_id", "seq", "kid", "token", "redeemed_at", "expires_at", "holds_used", "released_at", "revoked_at"},
	"waiting_room_revocation":    {"session_id", "customer_id", "reason", "by_staff", "created_at"},
	"waiting_room_serving_log":   {"session_id", "active_clock_ms", "serving", "issued", "at"},
	"waiting_room_open_batch":    {"session_id", "batch_no", "base_seq", "size", "seed", "status"},
	"waiting_room_flag":          {"id", "session_id", "customer_id", "rule", "score", "details", "status", "created_at"},
	"outbox":                     {"id", "aggregate", "type", "payload", "created_at", "seq", "key", "traceparent", "published_at", "topic", "parked_at", "parked_reason"}, // + 00017
	"waiting_room_outbox_cursor": {"consumer", "last_id", "last_created_at"},
	"audit_log":                  {"id", "actor", "action", "target", "details", "created_at"},
}

func TestMigrationsMatchPrisma(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t) // already migrated once
	require.NoError(t, migrations.Up(ctx, url), "second Up must be a no-op")

	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)

	for table, want := range expected {
		// the waiting room's tables live in schema waitingroom since 00029, which dropped the outbox cursor
		schema := "public"
		if strings.HasPrefix(table, "waiting_room_") {
			schema = "waitingroom"
		}
		if table == "waiting_room_outbox_cursor" {
			want = nil
		}
		rows, err := conn.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema=$2 AND table_name=$1`, table, schema)
		require.NoError(t, err)
		var got []string
		for rows.Next() {
			var c string
			require.NoError(t, rows.Scan(&c))
			got = append(got, c)
		}
		rows.Close()
		sort.Strings(got)
		var w []string
		if want != nil {
			w = append([]string(nil), want...)
			sort.Strings(w)
		}
		require.Equal(t, w, got, "columns of %s", table)
	}
}

// Guards the hand-transcribed list above against drift from the SQL files.
func TestExpectedColumnsCountMatchesSQL(t *testing.T) {
	b, err := migrations.FS.ReadFile("00001_waiting_room.sql")
	require.NoError(t, err)
	require.Equal(t, len(expected), strings.Count(string(b), "CREATE TABLE "))
}

// freshDB creates an empty database next to the testkit one and returns its URL.
func freshDB(t *testing.T, name string) string {
	t.Helper()
	ctx := context.Background()
	base := testkit.LegacyURL(t, testkit.StartPG(t)) // the legacy chain's goose table is public's
	conn, err := pgx.Connect(ctx, base)
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, "CREATE DATABASE "+name)
	require.NoError(t, err)
	cfg, err := pgx.ParseConfig(base)
	require.NoError(t, err)
	return strings.Replace(base, "/"+cfg.Database+"?", "/"+name+"?", 1)
}

// prismaMigrate reproduces `pnpm db:migrate` (Prisma): the migration SQL plus _prisma_migrations rows.
func prismaMigrate(t *testing.T, url string, files ...string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `CREATE TABLE _prisma_migrations (id varchar(36) PRIMARY KEY, checksum varchar(64) NOT NULL,
    finished_at timestamptz, migration_name varchar(255) NOT NULL, logs text, rolled_back_at timestamptz,
    started_at timestamptz NOT NULL DEFAULT now(), applied_steps_count integer NOT NULL DEFAULT 0)`)
	require.NoError(t, err)
	for i, f := range files {
		b, err := migrations.FS.ReadFile(f)
		require.NoError(t, err)
		up, _, _ := strings.Cut(string(b), "-- +goose Down")
		_, err = conn.Exec(ctx, up)
		require.NoError(t, err, f)
		name := "000" + strings.TrimPrefix(strings.TrimSuffix(f, ".sql"), "0000")
		_, err = conn.Exec(ctx, `INSERT INTO _prisma_migrations (id, checksum, finished_at, migration_name, applied_steps_count)
      VALUES ($1, 'x', now(), $2, 1)`, strings.Repeat("0", 35)+string(rune('1'+i)), name)
		require.NoError(t, err)
	}
}

func gooseVersions(t *testing.T, url string) []int64 {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT version_id FROM goose_db_version WHERE is_applied ORDER BY id`)
	require.NoError(t, err)
	v, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	return v
}

// A dev database migrated by Prisma (`pnpm db:migrate` before the Go port) is adopted: its applied
// migrations are recorded in goose_db_version instead of being re-run (they would fail on CREATE TABLE).
func TestUpAdoptsPrismaMigratedDB(t *testing.T) {
	url := freshDB(t, "prisma_full")
	prismaMigrate(t, url, "00001_waiting_room.sql", "00002_admin.sql")
	require.NoError(t, migrations.Up(context.Background(), url))
	require.Equal(t, []int64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31}, gooseVersions(t, url))
	require.NoError(t, migrations.Up(context.Background(), url), "second Up is a no-op")
}

func TestUpAdoptsPartialPrismaDB(t *testing.T) {
	url := freshDB(t, "prisma_partial")
	prismaMigrate(t, url, "00001_waiting_room.sql")
	require.NoError(t, migrations.Up(context.Background(), url))
	require.Equal(t, []int64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31}, gooseVersions(t, url))
	conn, err := pgx.Connect(context.Background(), url)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	var n int
	require.NoError(t, conn.QueryRow(context.Background(), `SELECT count(*) FROM information_schema.tables WHERE table_name='audit_log'`).Scan(&n))
	require.Equal(t, 1, n, "0002 applied by goose")
}

func TestMigrationsCreateIdentityCatalog(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	for _, tbl := range []string{"identity.customer", "identity.session", "identity.otp_challenge", "catalog.category", "catalog.venue",
		"catalog.event", "catalog.show", "catalog.ticket_type", "commerce.ticket_type"} { // identity's moved in 00022, catalog's and commerce's in 00026
		schema, name, _ := strings.Cut(tbl, ".")
		var n int
		require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema=$1 AND table_name=$2`, schema, name).Scan(&n))
		require.Equal(t, 1, n, tbl)
	}
	require.NoError(t, migrations.Seed(ctx, url))
	var show string
	require.NoError(t, conn.QueryRow(ctx, `SELECT id FROM show LIMIT 1`).Scan(&show))
	_, err = conn.Exec(ctx, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity, held_count, sold_count, sale_starts_at, sale_ends_at)
    VALUES ($1, 99, 'OVER', 'over', 1, 'GA', 10, 6, 5, now(), now() + interval '1 day')`, show)
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "ticket_type_no_oversell", pgErr.ConstraintName)
	_, err = conn.Exec(ctx, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity, held_count, sold_count, sale_starts_at, sale_ends_at)
    VALUES ($1, 99, 'FULL', 'full', 1, 'GA', 10, 6, 4, now(), now() + interval '1 day')`, show)
	require.NoError(t, err)
}

func TestSeedIdempotent(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	require.NoError(t, migrations.Seed(ctx, url))
	require.NoError(t, migrations.Seed(ctx, url))
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	var events, onSale, future, shows, types int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE status='ON_SALE'),
    count(*) FILTER (WHERE status='PUBLISHED' AND sale_opens_at > now()) FROM event`).Scan(&events, &onSale, &future))
	require.Equal(t, 3, events)
	require.Equal(t, 2, onSale)
	require.Equal(t, 1, future)
	require.NoError(t, conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM show), (SELECT count(*) FROM ticket_type)`).Scan(&shows, &types))
	require.GreaterOrEqual(t, shows, 3)
	require.Equal(t, 2*shows, types)
}

func constraintOf(t *testing.T, err error) string {
	t.Helper()
	var pe *pgconn.PgError
	require.ErrorAs(t, err, &pe)
	if pe.ConstraintName != "" {
		return pe.ConstraintName
	}
	return pe.Code + ":" + pe.Message
}

func TestCheckoutSchema(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	mustExec := func(sql string, args ...any) {
		t.Helper()
		_, err := conn.Exec(ctx, sql, args...)
		require.NoError(t, err, sql)
	}
	var cat, ven, ev, show, tt, cust string
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO category (name) VALUES ('c') RETURNING id`).Scan(&cat))
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO venue (name, province_code) VALUES ('v','79') RETURNING id`).Scan(&ven))
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO event (slug, title, category_id, organizer_name) VALUES ('ev-one','Event one',$1,'org') RETURNING id`, cat).Scan(&ev))
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO show (event_id, venue_id, starts_at, ends_at) VALUES ($1,$2, now()+interval '1 day', now()+interval '2 day') RETURNING id`, ev, ven).Scan(&show))
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity, sale_starts_at, sale_ends_at)
	  VALUES ($1,1,'GA','GA',100000,'GA',10, now(), now()+interval '1 day') RETURNING id`, show).Scan(&tt))
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO identity.customer (email) VALUES ('a@b.vn') RETURNING id`).Scan(&cust))

	// (a) bucket oversell
	mustExec(`INSERT INTO ticket_type_bucket (ticket_type_id, bucket_no, capacity) VALUES ($1,0,5)`, tt)
	_, err = conn.Exec(ctx, `UPDATE ticket_type_bucket SET held_count=3, sold_count=3 WHERE ticket_type_id=$1`, tt)
	require.Equal(t, "ticket_type_bucket_no_oversell", constraintOf(t, err))

	// (b) one ACTIVE hold per (show, customer)
	hold := func(status string) error {
		ended := "NULL"
		if status != "ACTIVE" {
			ended = "now()"
		}
		_, err := conn.Exec(ctx, `INSERT INTO hold (id, order_id, show_id, customer_id, status, expires_at, total_qty, ended_at)
		  VALUES (gen_random_uuid(), gen_random_uuid(), $1, $2, $3, now()+interval '10 min', 1, `+ended+`)`, show, cust, status)
		return err
	}
	require.NoError(t, hold("ACTIVE"))
	require.NoError(t, hold("RELEASED"))
	require.Equal(t, "hold_one_active_per_customer_show", constraintOf(t, hold("ACTIVE")))
	mustExec(`UPDATE hold SET status='EXPIRED', ended_at=now(), updated_at=now() WHERE show_id=$1 AND status='ACTIVE'`, show)

	// (c) show_seat sold without order
	var sec, seat string
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO venue_section (venue_id, name) VALUES ($1,'A') RETURNING id`, ven).Scan(&sec))
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO seat (venue_id, section_id, row_label, seat_number, row_order, pos_in_row) VALUES ($1,$2,'A','1',0,1) RETURNING id`, ven, sec).Scan(&seat))
	_, err = conn.Exec(ctx, `INSERT INTO show_seat (show_id, seat_id, idx, section_id, row_label, seat_number, row_order, pos_in_row, rank, ticket_type_id, status)
	  VALUES ($1,$2,0,$3,'A','1',0,1,1,$4,'sold')`, show, seat, sec, tt)
	var pe *pgconn.PgError
	require.ErrorAs(t, err, &pe)
	require.Equal(t, "23514", pe.Code)
	mustExec(`INSERT INTO show_seat (show_id, seat_id, idx, section_id, row_label, seat_number, row_order, pos_in_row, rank, ticket_type_id, status)
	  VALUES ($1,$2,0,$3,'A','1',0,1,1,$4,'available')`, show, seat, sec, tt)

	// (d) payment_attempt (provider, provider_ref) unique
	var ord string
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO orders (code, customer_id, event_id, show_id, subtotal_amount, service_fee_amount, payment_fee_amount, total_amount, pricing_snapshot)
	  VALUES ('DT261125AAAAAA',$1,$2,$3,100000,0,0,100000,'{}') RETURNING id`, cust, ev, show).Scan(&ord))
	attempt := func(seq int) error {
		_, err := conn.Exec(ctx, `INSERT INTO payment_attempt (order_id, seq, provider, method, provider_ref, amount, pricing_snapshot, status)
		  VALUES ($1,$2,'VNPAY','VNPAY_QR','REF1',100000,'{}','CREATED')`, ord, seq)
		return err
	}
	require.NoError(t, attempt(1))
	require.Equal(t, "pa_provider_ref_uq", constraintOf(t, attempt(2)))
}

// 00013: event.sale_stopped_at, ticket and email_message (stop sale and ticket e-mail).
func TestStopSaleEmailSchema(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	cols := func(table string) []string {
		// ticket lives in ticketing since 00019, email_message in notification since 00020, event in catalog since 00026
		rows, err := conn.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema IN ('catalog', 'ticketing', 'notification')
		  AND table_name=$1`, table)
		require.NoError(t, err)
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		require.NoError(t, err)
		sort.Strings(got)
		return got
	}
	require.Contains(t, cols("event"), "sale_stopped_at")
	require.Subset(t, cols("ticket"), []string{"code", "created_at", "event_id", "id", "order_id", "order_item_id", "show_id"},
		"+ the ticket model of ticketing/00004")
	require.Equal(t, []string{"attempts", "created_at", "event_id", "html", "id", "last_error", "order_id", "sent_at", "status", "subject",
		"text", "ticket_codes", "to_addr"}, cols("email_message"), "+ event_id, ticket_codes (00020)")
	_, err = conn.Exec(ctx, `INSERT INTO notification.email_message (order_id, to_addr, subject, html, text, status)
	  VALUES (gen_random_uuid(), 'a@b.vn', 's', 'h', 't', 'BOUNCED')`)
	var pe *pgconn.PgError
	require.ErrorAs(t, err, &pe)
	require.Equal(t, "23514", pe.Code, "status CHECK")
}

// 00014: one ticket e-mail per order (email_message.order_id unique; the table is notification's since 00020).
func TestEmailOnePerOrder(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `SET search_path = commerce, catalog, public, notification`)
	require.NoError(t, err)
	var cust, ord string
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO identity.customer (email) VALUES ('one-per-order@b.vn') RETURNING id`).Scan(&cust))
	require.NoError(t, conn.QueryRow(ctx, `WITH c AS (INSERT INTO category (name) VALUES ('c') RETURNING id),
	  v AS (INSERT INTO venue (name, province_code) VALUES ('v','79') RETURNING id),
	  e AS (INSERT INTO event (slug, title, category_id, organizer_name) SELECT 'ev-mail','Event mail',c.id,'org' FROM c RETURNING id),
	  s AS (INSERT INTO show (event_id, venue_id, starts_at, ends_at) SELECT e.id, v.id, now()+interval '1 day', now()+interval '2 day' FROM e, v RETURNING id, event_id)
	  INSERT INTO orders (code, customer_id, event_id, show_id, subtotal_amount, total_amount, pricing_snapshot)
	  SELECT 'DT261128MAIL01', $1, s.event_id, s.id, 1, 1, '{}' FROM s RETURNING id`, cust).Scan(&ord))
	ins := func() error {
		_, err := conn.Exec(ctx, `INSERT INTO email_message (order_id, to_addr, subject, html, text) VALUES ($1,'a@b.vn','s','h','t')`, ord)
		return err
	}
	require.NoError(t, ins())
	require.Equal(t, "email_message_order_uq", constraintOf(t, ins()))
}

// 00014 on a database that already holds several e-mails per order (pre-fix code): the Up section keeps the
// earliest per order, then the unique index is created.
func TestEmailOnePerOrderDedupes(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `SET search_path = commerce, catalog, public, notification`) // email_message is notification's since 00020
	require.NoError(t, err)
	var cust string
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO identity.customer (email) VALUES ('dup@b.vn') RETURNING id`).Scan(&cust))
	require.NoError(t, conn.QueryRow(ctx, `WITH c AS (INSERT INTO category (name) VALUES ('c') RETURNING id),
	  v AS (INSERT INTO venue (name, province_code) VALUES ('v','79') RETURNING id),
	  e AS (INSERT INTO event (slug, title, category_id, organizer_name) SELECT 'ev-dup','Event dup',c.id,'org' FROM c RETURNING id),
	  s AS (INSERT INTO show (event_id, venue_id, starts_at, ends_at) SELECT e.id, v.id, now()+interval '1 day', now()+interval '2 day' FROM e, v RETURNING id, event_id)
	  INSERT INTO orders (code, customer_id, event_id, show_id, subtotal_amount, total_amount, pricing_snapshot)
	  SELECT 'DT261128DUP001', $1, s.event_id, s.id, 1, 1, '{}' FROM s RETURNING id`, cust).Scan(&cust))
	ord := cust
	_, err = conn.Exec(ctx, `DROP INDEX email_message_order_uq; CREATE INDEX email_message_order_idx ON email_message (order_id)`)
	require.NoError(t, err)
	var first string
	for i, age := range []string{"3 hours", "2 hours", "1 hour"} {
		var id string
		require.NoError(t, conn.QueryRow(ctx, `INSERT INTO email_message (order_id, to_addr, subject, html, text, created_at)
		  VALUES ($1,'a@b.vn',$2,'h','t', now() - $3::interval) RETURNING id`, ord, fmt.Sprint("s", i), age).Scan(&id))
		if i == 0 {
			first = id
		}
	}
	b, err := migrations.FS.ReadFile("00014_email_one_per_order.sql")
	require.NoError(t, err)
	up, _, _ := strings.Cut(string(b), "-- +goose Down")
	_, err = conn.Exec(ctx, strings.Replace(up, "-- +goose Up", "", 1))
	require.NoError(t, err)
	var ids []string
	rows, err := conn.Query(ctx, `SELECT id::text FROM email_message WHERE order_id = $1`, ord)
	require.NoError(t, err)
	ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, []string{first}, ids, "the earliest e-mail is kept")
	_, err = conn.Exec(ctx, `INSERT INTO email_message (order_id, to_addr, subject, html, text) VALUES ($1,'a@b.vn','s','h','t')`, ord)
	require.Equal(t, "email_message_order_uq", constraintOf(t, err))
}

// 00015: password login columns on customer, auth_method 'password' on session.
func TestPasswordLoginSchema(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `SET search_path = identity`) // customer, session and citext are identity's since 00022
	require.NoError(t, err)
	rows, err := conn.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_schema='identity' AND table_name='customer'`)
	require.NoError(t, err)
	cols, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Subset(t, cols, []string{"username", "password_hash", "password_set_at", "profile_completed_at"})

	const phc = `$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0c2FsdA$a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2V5a2U`
	var id string
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO customer (phone, username, password_hash) VALUES ('+84900000015', 'pw.user', $1)
	  RETURNING id`, phc).Scan(&id))
	_, err = conn.Exec(ctx, `INSERT INTO customer (phone, username) VALUES ('+84900000016', 'pw.user')`)
	require.Equal(t, "customer_username_key", constraintOf(t, err), "unique")
	_, err = conn.Exec(ctx, `INSERT INTO customer (phone, username) VALUES ('+84900000016', 'PW.User')`)
	require.Equal(t, "customer_username_format", constraintOf(t, err), "stored lower-cased only")
	var found string
	require.NoError(t, conn.QueryRow(ctx, `SELECT id FROM customer WHERE username = 'PW.USER'`).Scan(&found), "citext lookup")
	require.Equal(t, id, found)
	_, err = conn.Exec(ctx, `INSERT INTO customer (phone, username) VALUES ('+84900000017', '1bad')`)
	require.Equal(t, "customer_username_format", constraintOf(t, err))
	_, err = conn.Exec(ctx, `INSERT INTO customer (phone, password_hash) VALUES ('+84900000018', 'plaintext')`)
	require.Equal(t, "customer_password_hash_format", constraintOf(t, err))

	sess := func(method string) error {
		_, err := conn.Exec(ctx, `INSERT INTO session (subject_type, subject_id, family_id, refresh_token_hash, auth_method, expires_at, absolute_expires_at)
		  VALUES ('customer', $1, gen_random_uuid(), gen_random_uuid()::text::bytea, $2, now() + interval '1 day', now() + interval '2 day')`, id, method)
		return err
	}
	require.NoError(t, sess("password"))
	require.NoError(t, sess("otp_sms"))
	require.Equal(t, "session_auth_method_check", constraintOf(t, sess("magic_link")))

	// the CHECKs are added NOT VALID (no table scan under an exclusive lock): enforced, not validated
	rows, err = conn.Query(ctx, `SELECT conname FROM pg_constraint WHERE NOT convalidated AND conname IN
	  ('customer_username_format','customer_password_hash_format','session_auth_method_check')`)
	require.NoError(t, err)
	notValid, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"customer_username_format", "customer_password_hash_format", "session_auth_method_check"}, notValid)

	// Down then Up again: password sessions are dropped, the columns go and come back
	b, err := migrations.FS.ReadFile("00015_password_login.sql")
	require.NoError(t, err)
	up, down, _ := strings.Cut(string(b), "-- +goose Down")
	_, err = conn.Exec(ctx, down)
	require.NoError(t, err)
	var n int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM session WHERE subject_id = $1`, id).Scan(&n))
	require.Equal(t, 1, n, "the otp_sms session stays")
	require.Equal(t, "session_auth_method_check", constraintOf(t, sess("password")))
	_, err = conn.Exec(ctx, strings.Replace(up, "-- +goose Up", "", 1))
	require.NoError(t, err)
	require.NoError(t, sess("password"))
}

// 00016: customer.contact_email, not unique (never a sign-in), at most 254 characters.
func TestContactEmailSchema(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `SET search_path = identity`) // customer and citext are identity's since 00022
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `INSERT INTO customer (phone, contact_email) VALUES ('+84900000021', 'same@example.com'),
	  ('+84900000022', 'SAME@example.com')`)
	require.NoError(t, err, "two customers may hold one contact e-mail")
	var n int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM customer WHERE contact_email = 'same@EXAMPLE.com'`).Scan(&n))
	require.Equal(t, 2, n, "citext")
	_, err = conn.Exec(ctx, `INSERT INTO customer (phone, contact_email) VALUES ('+84900000023', $1)`, strings.Repeat("a", 250)+"@b.vn")
	require.Equal(t, "customer_contact_email_length", constraintOf(t, err))

	b, err := migrations.FS.ReadFile("00016_contact_email.sql")
	require.NoError(t, err)
	up, down, _ := strings.Cut(string(b), "-- +goose Down")
	_, err = conn.Exec(ctx, down)
	require.NoError(t, err)

	// backfill: unverified login e-mails (written by the first cut of PATCH /v1/me) move to contact_email
	_, err = conn.Exec(ctx, `INSERT INTO customer (phone, email, email_verified_at, google_sub) VALUES
	  ('+84900000031', 'typed@example.com', NULL, NULL),
	  ('+84900000032', 'verified@example.com', now(), NULL),
	  (NULL, 'google@example.com', NULL, 'g-sub-1'),
	  (NULL, 'only@example.com', NULL, NULL),
	  ('+84900000035', NULL, NULL, NULL)`)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, strings.Replace(up, "-- +goose Up", "", 1))
	require.NoError(t, err)
	type row struct{ email, contact *string }
	get := func(where string) row {
		t.Helper()
		var r row
		require.NoError(t, conn.QueryRow(ctx, `SELECT email::text, contact_email::text FROM customer WHERE `+where).Scan(&r.email, &r.contact))
		return r
	}
	str := func(s string) *string { return &s }
	require.Equal(t, row{nil, str("typed@example.com")}, get(`phone = '+84900000031'`), "moved")
	require.Equal(t, row{str("verified@example.com"), nil}, get(`phone = '+84900000032'`), "verified: kept")
	require.Equal(t, row{nil, str("google@example.com")}, get(`google_sub = 'g-sub-1'`), "another identifier: moved")
	require.Equal(t, row{str("only@example.com"), nil}, get(`email = 'only@example.com'`), "the only identifier: kept")
	require.Equal(t, row{nil, nil}, get(`phone = '+84900000035'`))
}

// 00017 on a database with history: existing rows get seq, key (payload orderId, else eventId, else the
// aggregate) and published_at (never replayed); later rows are pending, a writer without key gets it from
// the trigger; no NOTIFY trigger; parked columns; NOT NULL without a validation left behind; inbox.
func TestOutboxRelaySchema(t *testing.T) {
	ctx := context.Background()
	url := testkit.LegacyURL(t, testkit.StartPG(t)) // goose's goose_db_version: the legacy chain's, public
	db, err := sql.Open("pgx", url)
	require.NoError(t, err)
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	require.NoError(t, err)
	// a schema chain past 00001_init goes first (00026 / 00020 / 00018 Down refuse otherwise)
	require.NoError(t, migrations.DownService(ctx, url, "commerce"))
	require.NoError(t, migrations.DownService(ctx, url, "catalog"))
	require.NoError(t, migrations.DownService(ctx, url, "notification"))
	require.NoError(t, migrations.DownService(ctx, url, "waitingroom"))
	require.NoError(t, migrations.DownService(ctx, url, "ticketing"))
	require.NoError(t, migrations.DownService(ctx, url, "identity"))
	_, err = p.DownTo(ctx, 16)
	require.NoError(t, err)

	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, `INSERT INTO outbox (id, aggregate, type, payload) VALUES
	  (gen_random_uuid(), 'order', 'order.paid', '{"orderId":"o-1","customerId":"c-1"}'),
	  (gen_random_uuid(), 'event', 'catalog.event.cancelled', '{"eventId":"e-1"}'),
	  (gen_random_uuid(), 'hold', 'inventory.hold.created', '{"holdId":"h-1"}')`)
	require.NoError(t, err)
	_, err = p.Up(ctx)
	require.NoError(t, err)

	rows, err := conn.Query(ctx, `SELECT key FROM outbox WHERE seq IS NOT NULL AND published_at IS NOT NULL AND topic IS NULL ORDER BY key`)
	require.NoError(t, err)
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, []string{"e-1", "hold", "o-1"}, keys, "history backfilled and marked published")

	var nullable []string
	rows, err = conn.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_name = 'outbox'
	  AND column_name IN ('seq','key') AND is_nullable = 'YES'`)
	require.NoError(t, err)
	nullable, err = pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Empty(t, nullable, "seq and key are NOT NULL")
	var leftover int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conname IN ('outbox_seq_nn','outbox_key_nn')`).Scan(&leftover))
	require.Zero(t, leftover)
	var valid int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
	  WHERE c.relname IN ('outbox_unpublished','outbox_published','outbox_parked') AND i.indisvalid`).Scan(&valid))
	require.Equal(t, 3, valid, "partial indexes built")

	var maxOld, seq int64
	require.NoError(t, conn.QueryRow(ctx, `SELECT max(seq) FROM outbox`).Scan(&maxOld))
	var key string
	var pending bool
	require.NoError(t, conn.QueryRow(ctx, `INSERT INTO outbox (id, aggregate, type, payload)
	  VALUES (gen_random_uuid(), 'order', 'order.paid', '{"orderId":"o-2"}') RETURNING seq, key, published_at IS NULL`).
		Scan(&seq, &key, &pending))
	require.Greater(t, seq, maxOld)
	require.Equal(t, "o-2", key, "a writer without key gets the backfill rule")
	require.True(t, pending)

	// no NOTIFY on the write path (it would serialize every outbox writer's commit)
	var notify int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM pg_trigger t JOIN pg_proc p ON p.oid = t.tgfoid
	  WHERE t.tgrelid = 'outbox'::regclass AND NOT t.tgisinternal AND p.prosrc ILIKE '%notify%'`).Scan(&notify))
	require.Zero(t, notify)
	var parkCols int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'outbox'
	  AND column_name IN ('parked_at','parked_reason')`).Scan(&parkCols))
	require.Equal(t, 2, parkCols)

	_, err = conn.Exec(ctx, `INSERT INTO inbox (consumer, event_id) VALUES ('t', gen_random_uuid())`)
	require.NoError(t, err)
}

// 00024: the orders.cancel consumer is gone. Its cursor row is deleted (the waiting room's own row stays), the
// orders.cancel_show jobs Task 9's shadow handler finished are queued again, and orders_event_status exists.
// The step is re-runnable.
func TestSaleStateSourceMigration(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	var valid bool
	require.NoError(t, conn.QueryRow(ctx, `SELECT i.indisvalid FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
	  WHERE c.relname = 'orders_event_status'`).Scan(&valid))
	require.True(t, valid)

	// the table as it was when 00024 ran (00029 dropped it)
	_, err = conn.Exec(ctx, `CREATE TABLE public.waiting_room_outbox_cursor (consumer text PRIMARY KEY, last_id uuid, last_created_at timestamptz)`)
	require.NoError(t, err)
	_, err = conn.Exec(ctx, `INSERT INTO public.waiting_room_outbox_cursor (consumer, last_id, last_created_at) VALUES
	    ('orders.cancel', gen_random_uuid(), now()), ('waiting-room', gen_random_uuid(), now());
	  INSERT INTO public.job (queue, dedupe_key, payload, run_at, attempts, done_at, last_error) VALUES
	    ('orders.cancel_show', 'cancel:a', '{}', now() - interval '1 day', 1, now() - interval '1 day', NULL),
	    ('orders.cancel_show', 'cancel:b', '{}', now(), 0, NULL, NULL),
	    ('hold.expire', 'hold:x', '{}', now() - interval '1 day', 1, now() - interval '1 day', NULL)`)
	require.NoError(t, err)
	b, err := migrations.FS.ReadFile("00024_sale_state_source.sql")
	require.NoError(t, err)
	up, _, _ := strings.Cut(string(b), "-- +goose Down")
	blocks := strings.Split(up, "-- +goose StatementBegin")
	step, _, _ := strings.Cut(blocks[len(blocks)-1], "-- +goose StatementEnd")
	for range 2 { // re-runnable
		_, err = conn.Exec(ctx, step)
		require.NoError(t, err)
	}
	rows, err := conn.Query(ctx, `SELECT consumer FROM public.waiting_room_outbox_cursor ORDER BY consumer`)
	require.NoError(t, err)
	consumers, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, []string{"waiting-room"}, consumers)
	var pending, holdDone int
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM public.job WHERE queue = 'orders.cancel_show' AND done_at IS NULL
	  AND attempts = 0 AND run_at <= now()`).Scan(&pending))
	require.Equal(t, 2, pending, "the shadow no-ops run again")
	require.NoError(t, conn.QueryRow(ctx, `SELECT count(*) FROM public.job WHERE queue = 'hold.expire' AND done_at IS NOT NULL`).Scan(&holdDone))
	require.Equal(t, 1, holdDone, "other queues untouched")
}

// 00025 (plan services-split Task 11): the definitions are backfilled from ticket_type (re-runnable: ON
// CONFLICT DO NOTHING), sale_show gets its venue, show_seat no longer references seat (a venue's seats can be
// replaced under a materialized show), the publisher's indexes are valid, and catalog's projection exists
// with its role's grant.
func TestInventorySplitMigration(t *testing.T) {
	ctx := context.Background()
	url := testkit.StartPG(t)
	require.NoError(t, migrations.Seed(ctx, url))
	conn, err := pgx.Connect(ctx, url)
	require.NoError(t, err)
	defer conn.Close(ctx)
	var tts, defs, diff int
	// (the tables are commerce.ticket_type and catalog.ticket_type since 00026; 00025's backfill step names the
	// public ones, so it is no longer re-run here)
	require.NoError(t, conn.QueryRow(ctx, `SELECT (SELECT count(*) FROM commerce.ticket_type), (SELECT count(*) FROM catalog.ticket_type),
	    (SELECT count(*) FROM commerce.ticket_type t JOIN catalog.ticket_type d ON d.id = t.id
	      WHERE (d.show_id, d.code, d.name, d.price, d.mode::text, d.status, d.initial_capacity, d.sale_starts_at)
	        IS DISTINCT FROM (t.show_id, t.code, t.name, t.price, t.mode::text, t.status, t.capacity, t.sale_starts_at))`).Scan(&tts, &defs, &diff))
	require.Positive(t, tts)
	require.Equal(t, tts, defs, "every ticket type has its definition")
	require.Zero(t, diff)
	var fk bool
	require.NoError(t, conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'show_seat_seat_id_fkey')`).Scan(&fk))
	require.False(t, fk)
	for _, idx := range []string{"ticket_type_bucket_updated_idx", "show_seat_updated_idx"} {
		var valid bool
		require.NoError(t, conn.QueryRow(ctx, `SELECT i.indisvalid FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		  WHERE c.relname = $1`, idx).Scan(&valid), idx)
		require.True(t, valid, idx)
	}
	var grant bool
	require.NoError(t, conn.QueryRow(ctx, `SELECT has_table_privilege('svc_catalog', 'catalog.availability_proj', 'INSERT')`).Scan(&grant))
	require.True(t, grant)
	require.NoError(t, conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
	  WHERE table_schema = 'commerce' AND table_name = 'sale_show' AND column_name = 'venue_id')`).Scan(&grant))
	require.True(t, grant)
}
