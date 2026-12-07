//go:build int

package migrations_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/mail"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/tickets"
	"github.com/dticket/backend/migrations"
	"github.com/dticket/backend/migrations/waitingroom"
)

// The catalog / commerce move (00026, catalog/00002, commerce/00002) tested from the state before it: the
// legacy chain at 00025 and each schema chain at the version it had then.
var beforeSplit = map[string]int64{"identity": 2, "catalog": 1, "commerce": 1, "waitingroom": 1, "ticketing": 3, "notification": 2}

// The tables that move, by their schema after the move (catalog.ticket_type was public.catalog_ticket_type_def).
var (
	catalogMoved  = []string{"category", "venue", "venue_section", "seat", "media_asset", "event", "event_slug_history", "show", "ticket_type"}
	commerceMoved = []string{"ticket_type", "ticket_type_bucket", "show_seat", "show_section", "hold", "hold_line", "customer_show_quota",
		"orders", "order_item", "order_status_history", "payment_attempt", "payment_callback_log", "payment_incident",
		"payment_method_config", "refund_batch", "refund", "refund_item", "idempotency_key", "risk_checkout_event", "risk_flag"}
)

func beforeName(schema, table string) string {
	if schema == "catalog" && table == "ticket_type" {
		return "public.catalog_ticket_type_def"
	}
	return "public." + table
}

// upBeforeSplit migrates a fresh database to the state before the split.
func upBeforeSplit(t *testing.T, url string) {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open("pgx", url)
	require.NoError(t, err)
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	require.NoError(t, err)
	_, err = p.UpTo(ctx, 25)
	require.NoError(t, err)
	for _, s := range migrations.Schemas {
		cfg, err := pgx.ParseConfig(url)
		require.NoError(t, err)
		cfg.RuntimeParams["search_path"] = s.Schema
		sdb := stdlib.OpenDB(*cfg)
		store, err := database.NewStore(database.DialectPostgres, s.Schema+".goose_db_version")
		require.NoError(t, err)
		sp, err := goose.NewProvider("", sdb, s.FS, goose.WithStore(store))
		require.NoError(t, err)
		_, err = sp.UpTo(ctx, beforeSplit[s.Schema])
		require.NoError(t, err, s.Schema)
		_ = sdb.Close()
	}
}

// connPath connects to url with search_path sp.
func connPath(t *testing.T, url, sp string) *pgx.Conn {
	t.Helper()
	cfg, err := pgx.ParseConfig(url)
	require.NoError(t, err)
	cfg.RuntimeParams["search_path"] = sp
	c, err := pgx.ConnectConfig(context.Background(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

// splitFixture is a little of everything that moves, in public, consistent for the invariants: a GA type with
// one active hold line and one paid ticket, a bucketed GA type, a SEATED type with a held seat, payments,
// refunds, risk, idempotency, and the shared rows the schema chains move (jobs, leases, audit, outbox).
const splitFixture = `
INSERT INTO identity.customer (id, email) VALUES ('00000000-0000-4000-8000-0000000000c1', 'split@b.vn');
INSERT INTO category (id, name) VALUES ('00000000-0000-4000-8000-000000000001', 'c');
INSERT INTO venue (id, name, province_code) VALUES ('00000000-0000-4000-8000-000000000002', 'v', '79');
INSERT INTO venue_section (id, venue_id, name) VALUES ('00000000-0000-4000-8000-000000000003', '00000000-0000-4000-8000-000000000002', 'A');
INSERT INTO seat (id, venue_id, section_id, row_label, seat_number, row_order, pos_in_row) VALUES
  ('00000000-0000-4000-8000-000000000041', '00000000-0000-4000-8000-000000000002', '00000000-0000-4000-8000-000000000003', 'A', '1', 0, 1),
  ('00000000-0000-4000-8000-000000000042', '00000000-0000-4000-8000-000000000002', '00000000-0000-4000-8000-000000000003', 'A', '2', 0, 2);
INSERT INTO media_asset (id, s3_key, mime, bytes, created_by) VALUES
  ('00000000-0000-4000-8000-000000000005', 'media/x.jpg', 'image/jpeg', 10, '00000000-0000-4000-8000-0000000000a1');
INSERT INTO event (id, slug, title, category_id, organizer_name, status, cover_media_id) VALUES
  ('00000000-0000-4000-8000-000000000006', 'split-ev', 'Split', '00000000-0000-4000-8000-000000000001', 'org', 'ON_SALE',
   '00000000-0000-4000-8000-000000000005');
INSERT INTO event_slug_history (old_slug, event_id) VALUES ('split-old', '00000000-0000-4000-8000-000000000006');
INSERT INTO show (id, event_id, venue_id, name, starts_at, ends_at) VALUES
  ('00000000-0000-4000-8000-000000000007', '00000000-0000-4000-8000-000000000006', '00000000-0000-4000-8000-000000000002',
   'Đêm 1', now() + interval '1 day', now() + interval '2 days');
INSERT INTO ticket_type (id, show_id, seq_no, code, name, price, mode, capacity, held_count, sold_count, sale_starts_at, sale_ends_at) VALUES
  ('00000000-0000-4000-8000-000000000011', '00000000-0000-4000-8000-000000000007', 1, 'GA', 'GA', 100, 'GA', 10, 1, 1, now() - interval '1 day', now() + interval '1 day');
INSERT INTO ticket_type (id, show_id, seq_no, code, name, price, mode, capacity, inventory_buckets, sale_starts_at, sale_ends_at) VALUES
  ('00000000-0000-4000-8000-000000000012', '00000000-0000-4000-8000-000000000007', 2, 'GB', 'GB', 100, 'GA', 10, 2, now() - interval '1 day', now() + interval '1 day');
INSERT INTO ticket_type (id, show_id, seq_no, code, name, price, mode, sale_starts_at, sale_ends_at) VALUES
  ('00000000-0000-4000-8000-000000000013', '00000000-0000-4000-8000-000000000007', 3, 'S', 'S', 100, 'SEATED', now() - interval '1 day', now() + interval '1 day');
INSERT INTO ticket_type_bucket (ticket_type_id, bucket_no, capacity) VALUES
  ('00000000-0000-4000-8000-000000000012', 0, 5), ('00000000-0000-4000-8000-000000000012', 1, 5);
INSERT INTO catalog_ticket_type_def (id, show_id, seq_no, code, name, price, mode, initial_capacity, inventory_buckets, sale_starts_at, sale_ends_at)
  SELECT id, show_id, seq_no, code, name, price, mode, capacity, inventory_buckets, sale_starts_at, sale_ends_at FROM ticket_type;
INSERT INTO show_section (show_id, section_id, name) VALUES ('00000000-0000-4000-8000-000000000007', '00000000-0000-4000-8000-000000000003', 'A');
INSERT INTO orders (id, code, customer_id, event_id, show_id, status, subtotal_amount, total_amount, pricing_snapshot) VALUES
  ('00000000-0000-4000-8000-000000000021', 'DT261130SP0001', '00000000-0000-4000-8000-0000000000c1', '00000000-0000-4000-8000-000000000006',
   '00000000-0000-4000-8000-000000000007', 'PENDING_PAYMENT', 200, 200, '{}'),
  ('00000000-0000-4000-8000-000000000022', 'DT261130SP0002', '00000000-0000-4000-8000-0000000000c1', '00000000-0000-4000-8000-000000000006',
   '00000000-0000-4000-8000-000000000007', 'PAID', 100, 100, '{}');
INSERT INTO hold (id, order_id, show_id, customer_id, status, expires_at, total_qty) VALUES
  ('00000000-0000-4000-8000-000000000031', '00000000-0000-4000-8000-000000000021', '00000000-0000-4000-8000-000000000007',
   '00000000-0000-4000-8000-0000000000c1', 'ACTIVE', now() + interval '10 minutes', 2);
INSERT INTO hold_line (hold_id, ticket_type_id, qty) VALUES
  ('00000000-0000-4000-8000-000000000031', '00000000-0000-4000-8000-000000000011', 1),
  ('00000000-0000-4000-8000-000000000031', '00000000-0000-4000-8000-000000000013', 1);
INSERT INTO show_seat (show_id, seat_id, idx, section_id, row_label, seat_number, row_order, pos_in_row, rank, ticket_type_id, status, hold_id) VALUES
  ('00000000-0000-4000-8000-000000000007', '00000000-0000-4000-8000-000000000041', 0, '00000000-0000-4000-8000-000000000003', 'A', '1', 0, 1, 1,
   '00000000-0000-4000-8000-000000000013', 'held', '00000000-0000-4000-8000-000000000031'),
  ('00000000-0000-4000-8000-000000000007', '00000000-0000-4000-8000-000000000042', 1, '00000000-0000-4000-8000-000000000003', 'A', '2', 0, 2, 2,
   '00000000-0000-4000-8000-000000000013', 'available', NULL);
INSERT INTO customer_show_quota (show_id, customer_id, held_qty) VALUES
  ('00000000-0000-4000-8000-000000000007', '00000000-0000-4000-8000-0000000000c1', 2);
INSERT INTO order_item (id, order_id, ticket_type_id, unit_price) VALUES
  ('00000000-0000-4000-8000-000000000051', '00000000-0000-4000-8000-000000000022', '00000000-0000-4000-8000-000000000011', 100);
INSERT INTO order_status_history (order_id, from_status, to_status) VALUES
  ('00000000-0000-4000-8000-000000000022', 'PENDING_PAYMENT', 'PAID');
INSERT INTO payment_attempt (id, order_id, seq, provider, method, provider_ref, amount, pricing_snapshot, status) VALUES
  ('00000000-0000-4000-8000-000000000061', '00000000-0000-4000-8000-000000000022', 1, 'MOCK', 'MOCK', 'SPLIT-1', 100, '{}', 'SUCCEEDED');
INSERT INTO payment_callback_log (provider, channel, payload, signature_valid, outcome) VALUES ('MOCK', 'IPN', '{}', true, 'APPLIED');
INSERT INTO payment_incident (order_id, type) VALUES ('00000000-0000-4000-8000-000000000022', 'RECON_DIFF');
INSERT INTO refund_batch (id, show_id, trigger) VALUES ('00000000-0000-4000-8000-000000000071', '00000000-0000-4000-8000-000000000007', 'MANUAL');
INSERT INTO refund (id, order_id, payment_attempt_id, batch_id, kind, amount, source) VALUES
  ('00000000-0000-4000-8000-000000000072', '00000000-0000-4000-8000-000000000022', '00000000-0000-4000-8000-000000000061',
   '00000000-0000-4000-8000-000000000071', 'CUSTOMER', 100, 'ADMIN');
INSERT INTO refund_item (refund_id, order_item_id, amount) VALUES ('00000000-0000-4000-8000-000000000072', '00000000-0000-4000-8000-000000000051', 100);
INSERT INTO risk_checkout_event (order_id, customer_id, show_id) VALUES
  ('00000000-0000-4000-8000-000000000021', '00000000-0000-4000-8000-0000000000c1', '00000000-0000-4000-8000-000000000007');
INSERT INTO risk_flag (id, customer_id, show_id, rule, score) VALUES
  ('00000000-0000-4000-8000-000000000081', '00000000-0000-4000-8000-0000000000c1', '00000000-0000-4000-8000-000000000007', 'TYPE_SWEEP', 10);
INSERT INTO idempotency_key (scope, key, route, request_hash, expires_at) VALUES ('c1', 'k1', 'POST /v1/me/orders', 'h', now() + interval '1 day');
INSERT INTO audit_log (id, actor, action, target, details) VALUES
  (gen_random_uuid(), '00000000-0000-4000-8000-0000000000a1', 'CATALOG_EVENT_CREATE', '00000000-0000-4000-8000-000000000006', '{}'),
  (gen_random_uuid(), '00000000-0000-4000-8000-0000000000a1', 'RISK_FLAG_DISMISS', '00000000-0000-4000-8000-000000000081', '{}'),
  (gen_random_uuid(), '00000000-0000-4000-8000-0000000000a1', 'WR_SESSION_CREATE', 'main', '{}');
INSERT INTO job (queue, dedupe_key, payload, run_at, attempts, locked_until) VALUES
  ('media.process', 'media:x', '{}', now(), 1, now() + interval '1 minute'),
  ('hold.expire', 'hold:x', '{}', now(), 0, NULL);
INSERT INTO job (queue, dedupe_key, payload, run_at, done_at) VALUES ('hold.expire', 'hold:done', '{}', now(), now());
INSERT INTO periodic_lease (name, holder, until) VALUES ('media.abandoned', 'h', now() + interval '1 hour'),
  ('inventory.sweeper', 'h', now() + interval '1 hour'), ('outbox.relay', 'h', now());
INSERT INTO outbox (id, aggregate, key, type, payload, published_at) VALUES
  (gen_random_uuid(), 'order', '00000000-0000-4000-8000-000000000022', 'order.paid', '{}', now());
INSERT INTO outbox (id, aggregate, key, type, payload) VALUES
  ('00000000-0000-7000-8000-000000000091', 'order', '00000000-0000-4000-8000-000000000021', 'order.created', '{}'),
  ('00000000-0000-7000-8000-000000000092', 'event', '00000000-0000-4000-8000-000000000006', 'catalog.event.state', '{}');
`

func countOf(t *testing.T, c *pgx.Conn, table string) int {
	t.Helper()
	var n int
	require.NoError(t, c.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n), table)
	return n
}

func invariantsOf(t *testing.T, c *pgx.Conn) []inventory.Violation {
	t.Helper()
	v, err := inventory.CheckInvariants(context.Background(), c)
	require.NoError(t, err)
	return v
}

// The move keeps every row: each moved table has the same count after as before (in its new schema), the ten
// invariant blocks give the same answer on commerce's tables as on the legacy ones (and the fixture's are
// healthy), and the shared rows land in the schema they belong to.
func TestMoveKeepsData(t *testing.T) {
	ctx := context.Background()
	u := freshDB(t, "split_keep")
	upBeforeSplit(t, u)
	legacy := connPath(t, u, "public")
	_, err := legacy.Exec(ctx, splitFixture)
	require.NoError(t, err)

	before := map[string]int{}
	for _, tb := range catalogMoved {
		before["catalog."+tb] = countOf(t, legacy, beforeName("catalog", tb))
	}
	for _, tb := range commerceMoved {
		before["commerce."+tb] = countOf(t, legacy, beforeName("commerce", tb))
		require.Positive(t, before["commerce."+tb], "the fixture has a row in %s", tb)
	}

	require.NoError(t, migrations.UpAll(ctx, u))
	owner := connPath(t, u, "public")
	for name, n := range before {
		require.Equal(t, n, countOf(t, owner, name), name)
	}
	for _, tb := range append(append([]string{}, catalogMoved...), commerceMoved...) {
		if tb == "ticket_type" {
			continue // public.ticket_type and public.catalog_ticket_type_def are both gone
		}
		var reg *string
		require.NoError(t, owner.QueryRow(ctx, `SELECT to_regclass($1)::text`, "public."+tb).Scan(&reg))
		require.Nil(t, reg, "public.%s moved", tb)
	}
	// the invariants name commerce.ticket_type (Task 14), so they run after the move only: the fixture is consistent
	require.Empty(t, invariantsOf(t, connPath(t, u, "commerce")), "invariants on commerce's tables")

	// the definitions are catalog's ticket_type, with catalog's own enum type; commerce keeps the inventory row
	var defType, invType string
	require.NoError(t, owner.QueryRow(ctx, `SELECT (SELECT atttypid::regtype::text FROM pg_attribute WHERE attrelid = 'catalog.ticket_type'::regclass AND attname = 'mode'),
	    (SELECT atttypid::regtype::text FROM pg_attribute WHERE attrelid = 'commerce.ticket_type'::regclass AND attname = 'mode')`).Scan(&defType, &invType))
	require.Equal(t, []string{"catalog.inventory_mode", "commerce.inventory_mode"}, []string{defType, invType})
	var showName string
	require.NoError(t, owner.QueryRow(ctx, `SELECT coalesce((SELECT name FROM commerce.sale_show WHERE id = '00000000-0000-4000-8000-000000000007'), 'no row')`).Scan(&showName))
	require.Equal(t, "no row", showName, "no sale_show row in the fixture: the backfill writes only existing rows")

	// shared rows: jobs, leases, audit and unpublished outbox rows went to their schema; the rest stays
	for q, want := range map[string]int{
		`SELECT count(*) FROM catalog.job WHERE queue = 'media.process' AND locked_until > now() AND attempts = 1`:        1,
		`SELECT count(*) FROM commerce.job WHERE queue = 'hold.expire' AND dedupe_key = 'hold:x'`:                         1,
		`SELECT count(*) FROM public.job WHERE done_at IS NULL`:                                                           0,
		`SELECT count(*) FROM public.job WHERE dedupe_key = 'hold:done'`:                                                  1,
		`SELECT count(*) FROM catalog.periodic_lease WHERE name = 'media.abandoned'`:                                      1,
		`SELECT count(*) FROM commerce.periodic_lease WHERE name = 'inventory.sweeper'`:                                   1,
		`SELECT count(*) FROM public.periodic_lease WHERE name = 'outbox.relay'`:                                          1,
		`SELECT count(*) FROM catalog.audit_log WHERE action = 'CATALOG_EVENT_CREATE'`:                                    1,
		`SELECT count(*) FROM commerce.audit_log WHERE action = 'RISK_FLAG_DISMISS'`:                                      1,
		`SELECT count(*) FROM waitingroom.audit_log WHERE action = 'WR_SESSION_CREATE'`:                                   1,
		`SELECT count(*) FROM public.audit_log`:                                                                           0,
		`SELECT count(*) FROM public.audit_log WHERE action LIKE 'CATALOG%' OR action LIKE 'RISK%'`:                       0,
		`SELECT count(*) FROM catalog.outbox WHERE id = '00000000-0000-7000-8000-000000000092' AND published_at IS NULL`:  1,
		`SELECT count(*) FROM commerce.outbox WHERE id = '00000000-0000-7000-8000-000000000091' AND published_at IS NULL`: 1,
		`SELECT count(*) FROM public.outbox WHERE published_at IS NULL`:                                                   0,
		`SELECT count(*) FROM public.outbox WHERE type = 'order.paid'`:                                                    1,
	} {
		var n int
		require.NoError(t, owner.QueryRow(ctx, q).Scan(&n), q)
		require.Equal(t, want, n, q)
	}

	// a second run changes nothing (each step is idempotent; cmd/migrate re-runs on a lock timeout)
	first := dbState(t, owner)
	require.NoError(t, migrations.UpAll(ctx, u))
	require.Equal(t, first, dbState(t, owner))
}

// No foreign key joins two schemas: each service's tables reference only its own (plan "Cross-schema SQL is
// forbidden"; ids of another service are copies).
func TestNoCrossSchemaFK(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testkit.StartPG(t))
	require.NoError(t, err)
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT c.conname || ': ' || c.conrelid::regclass::text || ' -> ' || c.confrelid::regclass::text
	  FROM pg_constraint c JOIN pg_class a ON a.oid = c.conrelid JOIN pg_class b ON b.oid = c.confrelid
	  WHERE c.contype = 'f' AND a.relnamespace <> b.relnamespace ORDER BY 1`)
	require.NoError(t, err)
	cross, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Empty(t, cross)
}

// commerce.outbox takes over from public.outbox: its seqs start a million above public's last one, and the
// unpublished public rows move there (new seqs, same order). Ticketing then applies a commerce order.refunded
// after the public order.paid of the same order (different dt-seq-src: ordered by meaning), not as stale.
func TestCommerceOutboxSeqAbovePublic(t *testing.T) {
	ctx := context.Background()
	u := freshDB(t, "split_seq")
	upBeforeSplit(t, u)
	legacy := connPath(t, u, "public")
	order := uuid.NewString()
	var n int64
	_, err := legacy.Exec(ctx, `SELECT setval('public.outbox_seq', 4242000)`)
	require.NoError(t, err)
	require.NoError(t, legacy.QueryRow(ctx, `INSERT INTO outbox (id, aggregate, key, type, payload, published_at)
	  VALUES (gen_random_uuid(), 'order', $1, 'order.paid', '{}', now()) RETURNING seq`, order).Scan(&n))
	var pendingA, pendingB string
	require.NoError(t, legacy.QueryRow(ctx, `INSERT INTO outbox (id, aggregate, key, type, payload)
	  VALUES (gen_random_uuid(), 'order', $1, 'order.created', '{}') RETURNING id::text`, uuid.NewString()).Scan(&pendingA))
	require.NoError(t, legacy.QueryRow(ctx, `INSERT INTO outbox (id, aggregate, key, type, payload)
	  VALUES (gen_random_uuid(), 'order', $1, 'order.expired', '{}') RETURNING id::text`, uuid.NewString()).Scan(&pendingB))
	n += 2 // the public sequence's last value

	require.NoError(t, migrations.UpAll(ctx, u))
	owner := connPath(t, u, "public")
	var seqA, seqB int64
	require.NoError(t, owner.QueryRow(ctx, `SELECT (SELECT seq FROM commerce.outbox WHERE id = $1), (SELECT seq FROM commerce.outbox WHERE id = $2)`,
		pendingA, pendingB).Scan(&seqA, &seqB))
	require.Greater(t, seqA, n+1_000_000-1, "moved rows get commerce seqs above every public one")
	require.Greater(t, seqB, seqA, "in their public order")

	// commerce's own writes (its DSN: role svc_commerce, search_path commerce, unqualified outbox)
	svc, err := pgxpool.New(ctx, testkit.ServiceURL(t, u, "commerce"))
	require.NoError(t, err)
	defer svc.Close()
	var next int64
	require.NoError(t, svc.QueryRow(ctx, `INSERT INTO outbox (id, aggregate, key, type, payload)
	  VALUES (gen_random_uuid(), 'order', $1, 'order.refunded', '{}') RETURNING seq`, order).Scan(&next))
	require.Greater(t, next, n+1_000_000-1)
	require.Greater(t, next, seqB)
	// a re-run (cmd/migrate retries) never lowers the sequence
	require.NoError(t, migrations.UpAll(ctx, u))
	var again int64
	require.NoError(t, svc.QueryRow(ctx, `SELECT nextval('outbox_seq')`).Scan(&again))
	require.Greater(t, again, next)

	tpool, err := platform.NewPGPool(ctx, testkit.ServiceURL(t, u, tickets.Schema), 3, 5*time.Second)
	require.NoError(t, err)
	defer tpool.Close()
	c := tickets.NewConsumer(tpool, nil)
	snap := &eventsv1.OrderSnapshot{OrderId: order, OrderCode: "DT26113000SEQ1", CustomerId: uuid.NewString(), EventId: uuid.NewString(),
		ShowId: uuid.NewString(), EventTitle: "e", VenueName: "v", ShowStartsAt: timestamppb.New(time.Now().Add(24 * time.Hour)), Total: 1,
		Items: []*eventsv1.OrderSnapshotItem{{OrderItemId: uuid.NewString(), TicketTypeId: uuid.NewString(), TicketTypeName: "GA", UnitPrice: 1}}}
	paid, err := protojson.Marshal(&eventsv1.OrderPaid{OrderId: order, CustomerId: snap.CustomerId, ShowId: snap.ShowId, EventId: snap.EventId,
		Total: 1, PaidAttemptId: uuid.NewString(), Snapshot: snap})
	require.NoError(t, err)
	refunded, err := json.Marshal(map[string]any{"orderId": order, "refundId": uuid.NewString(), "amount": "1", "refundedAmount": "1"})
	require.NoError(t, err)
	deliver := func(typ, src string, seq int64, v []byte) {
		h := map[string]string{kafkax.HeaderEventID: uuid.Must(uuid.NewV7()).String(), kafkax.HeaderEventType: typ,
			kafkax.HeaderSeq: strconv.FormatInt(seq, 10), kafkax.HeaderSeqSrc: src}
		require.NoError(t, c.Handle(ctx, kafkax.Record{Topic: tickets.TopicOrder, Key: order, Value: v, Headers: h}))
	}
	stale := tickets.StaleEvents()
	deliver("order.paid", "public", n-2, paid)
	deliver("order.refunded", "commerce", next, refunded)
	var st, src string
	var seq int64
	require.NoError(t, owner.QueryRow(ctx, `SELECT status, version_src, version_seq FROM ticketing.order_state WHERE order_id = $1`, order).Scan(&st, &src, &seq))
	require.Equal(t, []any{tickets.StatusRefunded, "commerce", next}, []any{st, src, seq})
	require.Equal(t, stale, tickets.StaleEvents(), "not counted stale")
}

// The SALE_STATE_SOURCE=catalog rollback after the move (plan "Risks and rollback", catalog step): with
// ops/grant-catalog-to-commerce.sql, commerce's role locks a show for sale on catalog's own tables (FOR SHARE
// needs UPDATE on a column) and reads the definitions' names; without it the same read is refused.
func TestGrantCatalogToCommerceRollback(t *testing.T) {
	ctx := context.Background()
	base := testkit.StartPG(t)
	owner := connPath(t, base, "public")
	_, err := owner.Exec(ctx, `
	  INSERT INTO catalog.category (id, name) VALUES ('00000000-0000-4000-8000-000000000001', 'c');
	  INSERT INTO catalog.venue (id, name, province_code) VALUES ('00000000-0000-4000-8000-000000000002', 'v', '79');
	  INSERT INTO catalog.event (id, slug, title, category_id, organizer_name, status) VALUES
	    ('00000000-0000-4000-8000-000000000006', 'rb-ev', 'Rollback event', '00000000-0000-4000-8000-000000000001', 'org', 'ON_SALE');
	  INSERT INTO catalog.show (id, event_id, venue_id, starts_at, ends_at) VALUES ('00000000-0000-4000-8000-000000000007',
	    '00000000-0000-4000-8000-000000000006', '00000000-0000-4000-8000-000000000002', now() + interval '1 day', now() + interval '2 days')`)
	require.NoError(t, err)
	svc, err := pgxpool.New(ctx, testkit.ServiceURL(t, base, "commerce"))
	require.NoError(t, err)
	defer svc.Close()
	lock := func() error {
		return pgx.BeginFunc(ctx, svc, func(tx pgx.Tx) error {
			_, err := catalog.SaleSource("catalog").LockForSale(ctx, tx, "00000000-0000-4000-8000-000000000007")
			return err
		})
	}
	require.Equal(t, "42501", pgCode(lock()), "isolated: no read of catalog's tables")

	b, err := os.ReadFile("ops/grant-catalog-to-commerce.sql")
	require.NoError(t, err)
	_, err = owner.Exec(ctx, string(b))
	require.NoError(t, err)
	require.NoError(t, lock(), "the rollback grant: FOR SHARE on catalog.event / catalog.show")
	var names int
	require.NoError(t, svc.QueryRow(ctx, `SELECT count(*) FROM catalog.ticket_type`).Scan(&names), "the definitions' names (readShow)")
}

// The rollback after Task 12 (docs/system/operations.md): -down-service=commerce, -down-service=catalog, then
// the legacy Down of 00027 / 00026. Nothing is lost: the moved tables are back in public with their rows, and
// every row of the two schemas' shared tables (the ones moved by their 00002 and those written after the split,
// published outbox history included, seq and published_at kept) is back in the legacy table.
func TestDownRestoresRows(t *testing.T) {
	ctx := context.Background()
	u := freshDB(t, "split_down")
	upBeforeSplit(t, u)
	legacy := connPath(t, u, "public")
	_, err := legacy.Exec(ctx, splitFixture)
	require.NoError(t, err)
	shared := []string{"public.outbox", "public.job", "public.audit_log", "public.periodic_lease", "public.inbox"}
	before := map[string]int{}
	for _, tb := range catalogMoved {
		before[beforeName("catalog", tb)] = countOf(t, legacy, beforeName("catalog", tb))
	}
	for _, tb := range commerceMoved {
		before[beforeName("commerce", tb)] = countOf(t, legacy, beforeName("commerce", tb))
	}
	for _, tb := range shared {
		before[tb] = countOf(t, legacy, tb)
	}

	require.NoError(t, migrations.UpAll(ctx, u))
	owner := connPath(t, u, "public")
	// written after the split: a published commerce event, a finished commerce job, a catalog audit row, a
	// commerce inbox row
	var newSeq int64
	require.NoError(t, owner.QueryRow(ctx, `INSERT INTO commerce.outbox (id, aggregate, key, type, payload, published_at, topic)
	  VALUES ('00000000-0000-7000-8000-0000000000a1', 'order', 'o-new', 'order.paid', '{}', now(), 'dticket.commerce.order.v1')
	  RETURNING seq`).Scan(&newSeq))
	_, err = owner.Exec(ctx, `INSERT INTO commerce.job (queue, dedupe_key, payload, run_at, done_at) VALUES ('hold.expire', 'hold:new', '{}', now(), now());
	  INSERT INTO catalog.audit_log (id, actor, action, target, details) VALUES (gen_random_uuid(), gen_random_uuid(), 'CATALOG_EVENT_UPDATE', 'x', '{}');
	  INSERT INTO commerce.inbox (consumer, event_id) VALUES ('commerce.customer-projection', gen_random_uuid())`)
	require.NoError(t, err)

	require.NoError(t, migrations.DownService(ctx, u, "commerce"))
	require.NoError(t, migrations.DownService(ctx, u, "catalog"))
	waitingroomDownTo(t, u, 2) // its 00003 hands the waiting room's audit rows back to public (00029 Down needs it)
	db, err := sql.Open("pgx", u)
	require.NoError(t, err)
	defer db.Close()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
	require.NoError(t, err)
	_, err = p.DownTo(ctx, 25)
	require.NoError(t, err)

	after := connPath(t, u, "public")
	added := map[string]int{"public.outbox": 1, "public.job": 1, "public.audit_log": 1, "public.inbox": 1}
	for name, n := range before {
		require.Equal(t, n+added[name], countOf(t, after, name), name)
	}
	var seq int64
	var published bool
	require.NoError(t, after.QueryRow(ctx, `SELECT seq, published_at IS NOT NULL FROM public.outbox WHERE id = '00000000-0000-7000-8000-0000000000a1'`).
		Scan(&seq, &published))
	require.Equal(t, []any{newSeq, true}, []any{seq, published}, "the published history comes back as it was")
	var next int64
	require.NoError(t, after.QueryRow(ctx, `SELECT nextval('public.outbox_seq')`).Scan(&next))
	require.Greater(t, next, newSeq, "a legacy writer continues above the restored seqs")
	require.Zero(t, countOf(t, after, `public.job WHERE done_at IS NULL AND queue NOT IN ('media.process', 'hold.expire')`))
	// (the invariants name commerce's tables since Task 14: the restored counters are checked by the counts above)
}

// Pending legacy jobs of the services that no longer run in the monolith are handed over by 00026 (fix round 1,
// I6): tickets.issue gets ticketing's snapshot (the order.paid snapshot, built from the order) and order_state,
// its job moves to ticketing.job; email.send moves to notification.job. A pending job of a queue nobody runs
// any more stops the migration with its name.
func TestLegacyJobsHandedOver(t *testing.T) {
	ctx := context.Background()
	u := freshDB(t, "split_jobs")
	upBeforeSplit(t, u)
	legacy := connPath(t, u, "public")
	_, err := legacy.Exec(ctx, splitFixture+`
	  INSERT INTO job (queue, dedupe_key, payload, run_at) VALUES
	    ('tickets.issue', 'tickets.issue:00000000-0000-4000-8000-000000000022', '{"orderId":"00000000-0000-4000-8000-000000000022"}', now()),
	    ('email.send', 'email.send:legacy', '{"messageId":"00000000-0000-4000-8000-0000000000e1"}', now());
	  UPDATE orders SET paid_at = now(), buyer_email = 'mua@b.vn' WHERE id = '00000000-0000-4000-8000-000000000022'`)
	require.NoError(t, err)
	require.NoError(t, migrations.UpAll(ctx, u))

	owner := connPath(t, u, "public")
	var raw []byte
	require.NoError(t, owner.QueryRow(ctx, `SELECT payload FROM ticketing.order_snapshot WHERE order_id = '00000000-0000-4000-8000-000000000022'`).Scan(&raw))
	var snap eventsv1.OrderSnapshot
	require.NoError(t, protojson.Unmarshal(raw, &snap), string(raw))
	require.Equal(t, "DT261130SP0002", snap.GetOrderCode())
	require.Equal(t, "Split", snap.GetEventTitle())
	require.Equal(t, "Đêm 1", snap.GetShowName())
	require.Equal(t, "TP. Hồ Chí Minh", snap.GetVenueAddress())
	require.Equal(t, "mua@b.vn", snap.GetBuyerEmail())
	require.Equal(t, int64(100), snap.GetTotal())
	require.Len(t, snap.GetItems(), 1)
	require.Equal(t, "GA", snap.GetItems()[0].GetTicketTypeName())
	for q, want := range map[string]int{
		`SELECT count(*) FROM ticketing.order_state WHERE order_id = '00000000-0000-4000-8000-000000000022' AND status = 'PAID'`:         1,
		`SELECT count(*) FROM ticketing.job WHERE dedupe_key = 'tickets.issue:00000000-0000-4000-8000-000000000022' AND done_at IS NULL`: 1,
		`SELECT count(*) FROM notification.job WHERE dedupe_key = 'email.send:legacy' AND done_at IS NULL`:                               1,
		`SELECT count(*) FROM public.job WHERE done_at IS NULL`:                                                                          0,
	} {
		var n int
		require.NoError(t, owner.QueryRow(ctx, q).Scan(&n), q)
		require.Equal(t, want, n, q)
	}

	// a queue nobody owns any more: refused, named
	u2 := freshDB(t, "split_stray")
	upBeforeSplit(t, u2)
	_, err = connPath(t, u2, "public").Exec(ctx, `INSERT INTO job (queue, dedupe_key, payload, run_at) VALUES ('mystery.queue', 'm:1', '{}', now())`)
	require.NoError(t, err)
	err = migrations.UpAll(ctx, u2)
	require.ErrorContains(t, err, "mystery.queue")
}

// 00027 fills sale_show.venue_address with the province name of the show's venue, the same names as
// mail.ProvinceName (what catalog's snapshot carries from now on).
func TestSaleShowVenueAddressBackfill(t *testing.T) {
	ctx := context.Background()
	owner := connPath(t, testkit.StartPG(t), "public")
	_, err := owner.Exec(ctx, `INSERT INTO catalog.category (id, name) VALUES ('00000000-0000-4000-8000-000000000001', 'c');
	  INSERT INTO catalog.event (id, slug, title, category_id, organizer_name) VALUES
	    ('00000000-0000-4000-8000-000000000006', 'addr-ev', 'Địa chỉ', '00000000-0000-4000-8000-000000000001', 'org');
	  INSERT INTO commerce.sale_event (id, version) VALUES ('00000000-0000-4000-8000-000000000006', 1)`)
	require.NoError(t, err)
	codes := append(mail.ProvinceCodes(), "00")
	for _, code := range codes {
		var venue, show string
		require.NoError(t, owner.QueryRow(ctx, `INSERT INTO catalog.venue (name, province_code) VALUES ('v', $1) RETURNING id::text`, code).Scan(&venue))
		require.NoError(t, owner.QueryRow(ctx, `INSERT INTO catalog.show (event_id, venue_id, starts_at, ends_at) VALUES
		  ('00000000-0000-4000-8000-000000000006', $1, now() + interval '1 day', now() + interval '2 days') RETURNING id::text`, venue).Scan(&show))
		_, err = owner.Exec(ctx, `INSERT INTO commerce.sale_show (id, event_id) VALUES ($1, '00000000-0000-4000-8000-000000000006')`, show)
		require.NoError(t, err)
	}
	b, err := migrations.FS.ReadFile("00027_sale_show_venue_address.sql")
	require.NoError(t, err)
	up, _, _ := strings.Cut(string(b), "-- +goose Down")
	_, err = owner.Exec(ctx, up)
	require.NoError(t, err)
	rows, err := owner.Query(ctx, `SELECT v.province_code, coalesce(ss.venue_address, '') FROM commerce.sale_show ss
	  JOIN catalog.show s ON s.id = ss.id JOIN catalog.venue v ON v.id = s.venue_id`)
	require.NoError(t, err)
	got := map[string]string{}
	var c, a string
	_, err = pgx.ForEachRow(rows, []any{&c, &a}, func() error { got[c] = a; return nil })
	require.NoError(t, err)
	require.Len(t, got, len(codes))
	for _, code := range codes {
		require.Equal(t, mail.ProvinceName(code), got[code], code)
	}
}

// 00028 (Task 13, from the Task 12 review): a ticketing.job tickets.issue without a snapshot (moved by 00019,
// once filled by the removed payments adopter) and a pending public.job tickets.issue whose show / event / venue
// 00026's join did not find are adopted from commerce's order (display fields empty where catalog has nothing);
// a job whose order commerce does not have is left pending, named alert=P1 in last_error.
func TestLegacyTicketJobsAdopted(t *testing.T) {
	ctx := context.Background()
	owner := connPath(t, testkit.StartPG(t), "public")
	const (
		paid    = "00000000-0000-4000-8000-000000000022" // full display data
		orphan  = "00000000-0000-4000-8000-000000000023" // its show is not in catalog
		missing = "00000000-0000-4000-8000-000000000024" // no order at all
	)
	_, err := owner.Exec(ctx, strings.NewReplacer("$1", "'"+paid+"'", "$2", "'"+orphan+"'", "$3", "'"+missing+"'").Replace(`
	  INSERT INTO identity.customer (id, email) VALUES ('00000000-0000-4000-8000-0000000000c1', 'a@b.vn');
	  INSERT INTO catalog.category (id, name) VALUES ('00000000-0000-4000-8000-000000000001', 'c');
	  INSERT INTO catalog.venue (id, name, province_code) VALUES ('00000000-0000-4000-8000-000000000002', 'Nhà hát', '79');
	  INSERT INTO catalog.event (id, slug, title, category_id, organizer_name, status) VALUES
	    ('00000000-0000-4000-8000-000000000006', 'adopt-ev', 'Nhận lại', '00000000-0000-4000-8000-000000000001', 'org', 'ON_SALE');
	  INSERT INTO catalog.show (id, event_id, venue_id, name, starts_at, ends_at) VALUES ('00000000-0000-4000-8000-000000000007',
	    '00000000-0000-4000-8000-000000000006', '00000000-0000-4000-8000-000000000002', 'Đêm 1', now() + interval '1 day', now() + interval '2 days');
	  INSERT INTO commerce.sale_event (id, version) VALUES ('00000000-0000-4000-8000-000000000006', 1);
	  INSERT INTO commerce.sale_show (id, event_id) VALUES ('00000000-0000-4000-8000-000000000007', '00000000-0000-4000-8000-000000000006'),
	    ('00000000-0000-4000-8000-000000000008', '00000000-0000-4000-8000-000000000006');
	  INSERT INTO commerce.ticket_type (id, show_id, seq_no, code, name, price, mode, capacity, sale_starts_at, sale_ends_at) VALUES
	    ('00000000-0000-4000-8000-000000000011', '00000000-0000-4000-8000-000000000007', 1, 'GA', 'Vé thường', 100, 'GA', 10, now(), now() + interval '1 day');
	  INSERT INTO commerce.orders (id, code, customer_id, event_id, show_id, status, subtotal_amount, total_amount, pricing_snapshot, paid_at, buyer_email) VALUES
	    ($1, 'DT261130AD0001', '00000000-0000-4000-8000-0000000000c1', '00000000-0000-4000-8000-000000000006',
	     '00000000-0000-4000-8000-000000000007', 'PAID', 100, 100, '{}', now(), 'mua@b.vn'),
	    ($2, 'DT261130AD0002', '00000000-0000-4000-8000-0000000000c1', '00000000-0000-4000-8000-000000000006',
	     '00000000-0000-4000-8000-000000000008', 'PAID', 100, 100, '{}', now(), NULL);
	  INSERT INTO commerce.order_item (id, order_id, ticket_type_id, unit_price) VALUES
	    ('00000000-0000-4000-8000-000000000051', $1, '00000000-0000-4000-8000-000000000011', 100),
	    ('00000000-0000-4000-8000-000000000052', $2, '00000000-0000-4000-8000-000000000011', 100);
	  INSERT INTO ticketing.job (queue, dedupe_key, payload, run_at, attempts, last_error) VALUES
	    ('tickets.issue', 'tickets.issue:' || $1, jsonb_build_object('orderId', $1::text), now() + interval '9 minutes', 7, 'no order snapshot yet'),
	    ('tickets.issue', 'tickets.issue:' || $3, jsonb_build_object('orderId', $3::text), now(), 1, NULL);
	  INSERT INTO public.job (queue, dedupe_key, payload, run_at) VALUES
	    ('tickets.issue', 'tickets.issue:' || $2, jsonb_build_object('orderId', $2::text), now()),
	    ('tickets.issue', 'tickets.issue:legacy-bad', '{"orderId":"not-a-uuid"}', now());
	  INSERT INTO ticketing.job (queue, dedupe_key, payload, run_at) VALUES
	    ('tickets.issue', 'tickets.issue:bad', '{"orderId":"not-a-uuid"}', now()),
	    ('tickets.issue', 'tickets.issue:none', '{}', now())`))
	require.NoError(t, err)

	b, err := migrations.FS.ReadFile("00028_ticketing_legacy_adopt.sql")
	require.NoError(t, err)
	up, _, _ := strings.Cut(string(b), "-- +goose Down")
	for range 2 { // re-runnable
		_, err = owner.Exec(ctx, up)
		require.NoError(t, err)
	}

	snap := func(id string) *eventsv1.OrderSnapshot {
		var raw []byte
		require.NoError(t, owner.QueryRow(ctx, `SELECT payload FROM ticketing.order_snapshot WHERE order_id = $1`, id).Scan(&raw))
		var s eventsv1.OrderSnapshot
		require.NoError(t, protojson.Unmarshal(raw, &s), string(raw))
		return &s
	}
	s := snap(paid)
	require.Equal(t, []string{"DT261130AD0001", "Nhận lại", "Đêm 1", "TP. Hồ Chí Minh", "mua@b.vn"},
		[]string{s.GetOrderCode(), s.GetEventTitle(), s.GetShowName(), s.GetVenueAddress(), s.GetBuyerEmail()})
	require.Len(t, s.GetItems(), 1)
	require.Equal(t, "Vé thường", s.GetItems()[0].GetTicketTypeName())
	o := snap(orphan)
	require.Equal(t, "DT261130AD0002", o.GetOrderCode())
	require.Equal(t, "Nhận lại", o.GetEventTitle())
	require.Empty(t, o.GetShowName()+o.GetVenueName(), "no catalog show: its display fields empty, still adopted")
	require.Len(t, o.GetItems(), 1)

	for q, want := range map[string]int{
		`SELECT count(*) FROM ticketing.order_state WHERE status = 'PAID' AND order_id IN ('` + paid + `', '` + orphan + `')`: 2,
		`SELECT count(*) FROM ticketing.job WHERE done_at IS NULL AND attempts = 0 AND run_at <= now()
		   AND payload->>'orderId' IN ('` + paid + `', '` + orphan + `')`: 2,
		`SELECT count(*) FROM public.job WHERE done_at IS NULL`: 0,
		`SELECT count(*) FROM ticketing.job WHERE done_at IS NULL AND payload->>'orderId' = '` + missing + `'
		   AND last_error LIKE 'alert=P1 %'`: 1,
		// a malformed job (no uuid orderId) does not fail the migration: moved, left pending, named
		`SELECT count(*) FROM ticketing.job WHERE done_at IS NULL AND dedupe_key IN ('tickets.issue:bad', 'tickets.issue:none',
		   'tickets.issue:legacy-bad') AND last_error LIKE 'alert=P1 %'`: 3,
	} {
		var n int
		require.NoError(t, owner.QueryRow(ctx, q).Scan(&n), q)
		require.Equal(t, want, n, q)
	}
}

// Task 13 revoked svc_waitingroom's reads of commerce (waitingroom/00002); the rollback to WR_ORDER_EVENTS=outbox /
// AVAILABILITY_SOURCE=tables runs ops/grant-commerce-outbox-to-wr.sql, which gives them back (read only). The gate
// switch's FOR SHARE on catalog.event works throughout (UPDATE (id), kept until Task 14).
func TestGrantCommerceOutboxToWRRollback(t *testing.T) {
	ctx := context.Background()
	base := testkit.StartPG(t)
	owner := connPath(t, base, "public")
	_, err := owner.Exec(ctx, `
	  INSERT INTO catalog.category (id, name) VALUES ('00000000-0000-4000-8000-000000000001', 'c');
	  INSERT INTO catalog.event (id, slug, title, category_id, organizer_name, status) VALUES
	    ('00000000-0000-4000-8000-000000000006', 'rb-wr', 'Rollback', '00000000-0000-4000-8000-000000000001', 'org', 'ON_SALE')`)
	require.NoError(t, err)
	svc, err := pgxpool.New(ctx, testkit.ServiceURL(t, base, "waitingroom"))
	require.NoError(t, err)
	defer svc.Close()
	reads := []string{`SELECT 1 FROM commerce.outbox LIMIT 0`, `SELECT 1 FROM commerce.hold h JOIN commerce.orders o ON o.id = h.order_id LIMIT 0`,
		`SELECT 1 FROM commerce.ticket_type tt JOIN commerce.ticket_type_bucket b ON b.ticket_type_id = tt.id LIMIT 0`,
		`SELECT 1 FROM commerce.show_seat LIMIT 0`, `SELECT 1 FROM catalog.event e JOIN catalog.show s ON s.event_id = e.id LIMIT 0`}
	// the gate switch's lock (Task 14): its own projection of catalog's event, never catalog's row
	gate := func() error {
		return pgx.BeginFunc(ctx, svc, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT status FROM event_state WHERE event_id = '00000000-0000-4000-8000-000000000006' FOR SHARE`)
			return err
		})
	}
	catalogLock := func() error {
		return pgx.BeginFunc(ctx, svc, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `SELECT 1 FROM catalog.event e WHERE e.id = '00000000-0000-4000-8000-000000000006' FOR SHARE OF e`)
			return err
		})
	}
	require.NoError(t, gate())
	require.Equal(t, "42501", pgCode(catalogLock()), "no lock (nor read) of catalog's event row since Task 14")
	for _, q := range reads {
		_, err := svc.Exec(ctx, q)
		require.Equal(t, "42501", pgCode(err), "isolated: %s", q)
	}
	_, err = svc.Exec(ctx, `SELECT 1 FROM waitingroom.carried_order, waitingroom.event_availability, waitingroom.event_state LIMIT 0`)
	require.NoError(t, err, "its own projections")
	_, err = svc.Exec(ctx, `SELECT 1 FROM waiting_room_outbox_cursor LIMIT 0`)
	require.Equal(t, "42P01", pgCode(err), "the outbox poll's cursor table is gone with kafka mode (00029)")

	b, err := os.ReadFile("ops/grant-commerce-outbox-to-wr.sql")
	require.NoError(t, err)
	for range 2 { // re-runnable
		_, err = owner.Exec(ctx, string(b))
		require.NoError(t, err)
	}
	for _, q := range reads {
		_, err := svc.Exec(ctx, q)
		require.NoError(t, err, "the rollback grant: %s", q)
	}
	_, err = svc.Exec(ctx, `UPDATE commerce.orders SET status = status WHERE false`)
	require.Equal(t, "42501", pgCode(err), "read only")
	require.Equal(t, "42501", pgCode(catalogLock()), "read only: no row lock on catalog's event either")
	require.NoError(t, gate())
	// the outbox poll's cursor, recreated (seeded 30 minutes back) and writable by the queue
	var since time.Duration
	require.NoError(t, svc.QueryRow(ctx, `SELECT extract(epoch FROM now() - last_created_at)::int * interval '1 second'
	  FROM waiting_room_outbox_cursor WHERE consumer = 'waiting-room'`).Scan(&since))
	require.InDelta(t, 30*time.Minute, since, float64(time.Minute))
	_, err = svc.Exec(ctx, `UPDATE waiting_room_outbox_cursor SET last_created_at = now() WHERE consumer = 'waiting-room'`)
	require.NoError(t, err)
}

// GUARD_QUEUE_SOURCE=wrpg (the rollback of Task 14): with ops/grant-wr-to-commerce.sql, commerce's role reads the
// waiting room's session, revocation and admission rows the guard's wrpg directory reads (schema-qualified), and
// nothing else of the waiting room; without it, it reads none of them (TestServiceRolesIsolated: an empty
// transitional list). The default projection directory needs no grant.
func TestGrantWRToCommerceRollback(t *testing.T) {
	ctx := context.Background()
	base := testkit.StartPG(t)
	owner := connPath(t, base, "public")
	const ev, sid, cid, jti = "00000000-0000-4000-8000-0000000000e1", "00000000-0000-4000-8000-0000000000e2",
		"00000000-0000-4000-8000-0000000000e3", "00000000-0000-4000-8000-0000000000e4"
	_, err := owner.Exec(ctx, `
	  INSERT INTO waitingroom.waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate, created_by, event_id)
	    VALUES ('`+sid+`', '`+ev+`', 3, 'ACTIVE', now() - interval '1 minute', now(), 70, gen_random_uuid(), '`+ev+`');
	  INSERT INTO waitingroom.waiting_room_revocation (session_id, customer_id, reason, by_staff) VALUES ('`+sid+`', '`+cid+`', 'bot', gen_random_uuid());
	  INSERT INTO waitingroom.waiting_room_admission (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at, revoked_at)
	    VALUES ('`+jti+`', '`+sid+`', gen_random_uuid(), 1, 'k', 't', now(), now() + interval '10 minutes', now())`)
	require.NoError(t, err)
	svc, err := pgxpool.New(ctx, testkit.ServiceURL(t, base, "commerce"))
	require.NoError(t, err)
	defer svc.Close()
	wrpg, err := guard.NewQueueDirectory(svc, guard.QueueSourceWRPG)
	require.NoError(t, err)
	proj, err := guard.NewQueueDirectory(svc, guard.QueueSourceProjection)
	require.NoError(t, err)
	read := func(d guard.QueueDirectory) error {
		if _, err := d.EventQueueSession(ctx, ev); err != nil {
			return err
		}
		if _, err := d.LiveSession(ctx, ev); err != nil {
			return err
		}
		_, _, err := d.Revoked(ctx, sid)
		return err
	}
	require.Equal(t, "42501", pgCode(read(wrpg)), "isolated: no read of the waiting room's tables")
	require.NoError(t, read(proj), "the projection is commerce's own")

	b, err := os.ReadFile("ops/grant-wr-to-commerce.sql")
	require.NoError(t, err)
	for range 2 { // re-runnable
		_, err = owner.Exec(ctx, string(b))
		require.NoError(t, err)
	}
	require.NoError(t, read(wrpg), "the rollback grant")
	live, err := wrpg.LiveSession(ctx, ev)
	require.NoError(t, err)
	require.Equal(t, &guard.LiveSession{ID: sid, Epoch: 3, HoldBudget: 6, HoldRate: 150}, live)
	cids, jtis, err := wrpg.Revoked(ctx, sid)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{cid: true}, cids)
	require.Equal(t, map[string]bool{jti: true}, jtis)
	_, err = svc.Exec(ctx, `UPDATE waitingroom.waiting_room_session SET state = state WHERE false`)
	require.Equal(t, "42501", pgCode(err), "read only")
	for _, tbl := range []string{"waitingroom.waiting_room_ticket", "waitingroom.audit_log", "waitingroom.outbox"} {
		_, err = svc.Exec(ctx, `SELECT 1 FROM `+tbl+` LIMIT 0`)
		require.Equal(t, "42501", pgCode(err), "only the three tables: %s", tbl)
	}
}

// waitingroom/00002 copies the buyers already in the checkout into the carried projection (their order.created
// predates eventId / holdExpiresAt): the PENDING_PAYMENT orders with a live ACTIVE hold, jti kept.
func TestCarriedProjectionBackfill(t *testing.T) {
	ctx := context.Background()
	u := testkit.StartPG(t)
	owner := connPath(t, u, "public")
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
	_, err = owner.Exec(ctx, `
	  INSERT INTO identity.customer (id, email) VALUES ('00000000-0000-4000-8000-0000000000c1', 'c@b.vn');
	  INSERT INTO commerce.orders (id, code, customer_id, event_id, show_id, status, subtotal_amount, total_amount, pricing_snapshot, admission_jti) VALUES
	    ('00000000-0000-4000-8000-000000000021', 'DT261130BF0001', '00000000-0000-4000-8000-0000000000c1', '00000000-0000-4000-8000-000000000006',
	     '00000000-0000-4000-8000-000000000007', 'PENDING_PAYMENT', 1, 1, '{}', '00000000-0000-4000-8000-0000000000a9'),
	    ('00000000-0000-4000-8000-000000000022', 'DT261130BF0002', '00000000-0000-4000-8000-0000000000c1', '00000000-0000-4000-8000-000000000006',
	     '00000000-0000-4000-8000-000000000007', 'PAID', 1, 1, '{}', NULL);
	  INSERT INTO commerce.hold (id, order_id, show_id, customer_id, status, expires_at, total_qty) VALUES
	    ('00000000-0000-4000-8000-000000000031', '00000000-0000-4000-8000-000000000021', '00000000-0000-4000-8000-000000000007',
	     '00000000-0000-4000-8000-0000000000c1', 'ACTIVE', now() + interval '5 minutes', 1)`)
	require.NoError(t, err)
	require.NoError(t, migrations.UpAll(ctx, u))
	var ev, jti, st string
	require.NoError(t, owner.QueryRow(ctx, `SELECT event_id::text, admission_jti::text, status FROM waitingroom.carried_order
	  WHERE order_id = '00000000-0000-4000-8000-000000000021'`).Scan(&ev, &jti, &st))
	require.Equal(t, []string{"00000000-0000-4000-8000-000000000006", "00000000-0000-4000-8000-0000000000a9", "PENDING_PAYMENT"},
		[]string{ev, jti, st})
	require.Equal(t, 1, countOf(t, owner, "waitingroom.carried_order"), "the paid order is not carried")
}

// waitingroomDownTo rolls the waitingroom chain back to version v (goose table waitingroom.goose_db_version).
func waitingroomDownTo(t *testing.T, u string, v int64) {
	t.Helper()
	wcfg, err := pgx.ParseConfig(u)
	require.NoError(t, err)
	wcfg.RuntimeParams["search_path"] = "waitingroom"
	wdb := stdlib.OpenDB(*wcfg)
	defer wdb.Close()
	wstore, err := database.NewStore(database.DialectPostgres, "waitingroom.goose_db_version")
	require.NoError(t, err)
	wp, err := goose.NewProvider("", wdb, waitingroom.FS, goose.WithStore(wstore))
	require.NoError(t, err)
	_, err = wp.DownTo(context.Background(), v)
	require.NoError(t, err)
}

// cmd/migrate -down-to (Task 16 fix round 1): one chain rolled back to a target version, newest first, every
// step reported; later migrations' objects gone, earlier ones intact; a target above the current version and
// "all" are refused without touching anything. Same order as the operations runbook (Task 14 rollback):
// waitingroom → 2, commerce → 2, then legacy → 28.
func TestDownToTarget(t *testing.T) {
	ctx := context.Background()
	u := freshDB(t, "down_to")
	require.NoError(t, migrations.UpAll(ctx, u))
	owner := connPath(t, u, "public")
	version := func(table string) int64 {
		var v int64
		require.NoError(t, owner.QueryRow(ctx, `SELECT max(version_id) FROM `+table+` WHERE is_applied`).Scan(&v))
		return v
	}
	exists := func(rel string) bool {
		var ok bool
		require.NoError(t, owner.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, rel).Scan(&ok))
		return ok
	}
	var steps []string
	report := func(s string) { steps = append(steps, s) }

	require.ErrorContains(t, migrations.DownTo(ctx, u, "waitingroom", 9, report), "above the current version")
	require.ErrorContains(t, migrations.DownTo(ctx, u, "all", 1, report), "not all")
	require.Error(t, migrations.DownTo(ctx, u, "", -1, report))
	require.Equal(t, int64(6), version("waitingroom.goose_db_version"), "refusals change nothing")

	require.NoError(t, migrations.DownTo(ctx, u, "waitingroom", 2, report))
	require.Equal(t, int64(2), version("waitingroom.goose_db_version"))
	require.False(t, exists("waitingroom.event_state"), "00003's table is gone")
	require.True(t, exists("waitingroom.carried_order"), "00002's table stays")
	require.True(t, exists("waitingroom.outbox"), "00001's table stays")
	require.Contains(t, strings.Join(steps, "\n"), "waitingroom: down 00006")
	require.Contains(t, strings.Join(steps, "\n"), "waitingroom: down 00005")
	require.Contains(t, strings.Join(steps, "\n"), "waitingroom: down 00004")
	require.Contains(t, strings.Join(steps, "\n"), "waitingroom: down 00003")
	require.NoError(t, migrations.DownTo(ctx, u, "waitingroom", 2, report), "at the target: no-op")

	require.NoError(t, migrations.DownTo(ctx, u, "commerce", 2, report))
	require.Equal(t, int64(2), version("commerce.goose_db_version"))
	require.False(t, exists("commerce.wr_queue"), "00004 then 00003 down")
	require.True(t, exists("commerce.outbox"))

	steps = nil
	require.ErrorContains(t, migrations.DownTo(ctx, u, "", 32, report), "above the current version")
	require.NoError(t, migrations.DownTo(ctx, u, "", 28, report))
	require.Equal(t, int64(28), version("public.goose_db_version"))
	require.True(t, exists("public.waiting_room_session"), "00029 Down moved the waiting room back to public")
	require.False(t, exists("waitingroom.waiting_room_session"))
	require.True(t, exists("commerce.sale_event"), "earlier legacy migrations stay")
	require.Equal(t, []string{"legacy: version 31 → 28"}, steps[:1])
	require.Contains(t, steps[1], "legacy: down 00031")
	require.Contains(t, steps[2], "legacy: down 00030")
	require.Contains(t, steps[3], "legacy: down 00029")
}
