//go:build int

package inventory

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/testkit"
)

func setup(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(testkit.StartPG(t))
	require.NoError(t, err)
	cfg.MaxConns = 50
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return ctx, pool
}

// showOpts configures seedShow. Zero values mean: one GA ticket type, capacity 10, 1 bucket, ACTIVE, on sale
// since an hour ago for a day, max_per_order 10, price 500 000.
type showOpts struct {
	Capacity    int
	Buckets     int
	Status      string        // ticket_type.status
	StartsIn    time.Duration // sale_starts_at = now() + StartsIn (negative: already started)
	EndsIn      time.Duration // sale_ends_at = now() + EndsIn
	MaxPerOrder int
	Price       int64
	Seated      bool // add a second, SEATED ticket type (tt.SeatedID)
}

type seeded struct {
	EventID, ShowID, TTID, SeatedID string
	Price                           int64
}

var slugSeq atomic.Int64

// seedShow creates category / venue / event ON_SALE / show SCHEDULED / one GA ticket type (with buckets when
// Buckets > 1, through InitBuckets).
func seedShow(t *testing.T, pool *pgxpool.Pool, o showOpts) seeded {
	t.Helper()
	ctx := context.Background()
	if o.Capacity == 0 {
		o.Capacity = 10
	}
	if o.Buckets == 0 {
		o.Buckets = 1
	}
	if o.Status == "" {
		o.Status = "ACTIVE"
	}
	if o.StartsIn == 0 {
		o.StartsIn = -time.Hour
	}
	if o.EndsIn == 0 {
		o.EndsIn = 24 * time.Hour
	}
	if o.MaxPerOrder == 0 {
		o.MaxPerOrder = 10
	}
	if o.Price == 0 {
		o.Price = 500_000
	}
	var s seeded
	s.Price = o.Price
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var cat, venue string
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO category (name) VALUES ('Nhạc') RETURNING id::text`).Scan(&cat))
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO venue (name, province_code) VALUES ('Nhà hát', '79') RETURNING id::text`).Scan(&venue))
	slug := fmt.Sprintf("su-kien-%d", slugSeq.Add(1))
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO event (slug, title, category_id, organizer_name, status)
      VALUES ($1, 'Sự kiện thử', $2, 'BTC', 'ON_SALE') RETURNING id::text`, slug, cat).Scan(&s.EventID))
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      VALUES ($1, $2, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING id::text`,
		s.EventID, venue).Scan(&s.ShowID))
	starts := time.Now().Add(o.StartsIn)
	ends := time.Now().Add(o.EndsIn)
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity,
        inventory_buckets, max_per_order, sale_starts_at, sale_ends_at, status)
      VALUES ($1, 1, 'GA', 'Vé thường', $2, 'GA', $3, $4, $5, $6, $7, $8) RETURNING id::text`,
		s.ShowID, o.Price, o.Capacity, o.Buckets, o.MaxPerOrder, starts, ends, o.Status).Scan(&s.TTID))
	if o.Buckets > 1 {
		require.NoError(t, InitBuckets(ctx, tx, s.TTID))
	}
	if o.Seated {
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode,
          sale_starts_at, sale_ends_at) VALUES ($1, 2, 'VIP', 'VIP', 900000, 'SEATED', $2, $3) RETURNING id::text`,
			s.ShowID, starts, ends).Scan(&s.SeatedID))
	}
	require.NoError(t, tx.Commit(ctx))
	return s
}

func newID() string { return uuid.Must(uuid.NewV7()).String() }

// holdReq builds a GA request for qty tickets of s.TTID with a fresh order and the given customer.
func holdReq(s seeded, customer string, qty, limit int) HoldRequest {
	return HoldRequest{OrderID: newID(), ShowID: s.ShowID, CustomerID: customer,
		Items: []Item{{TicketTypeID: s.TTID, Qty: qty}}, TTL: 10 * time.Minute, Limit: limit}
}

// lockSale takes catalog's event, then show row FOR SHARE: the sale lock these fixtures (catalog's rows only, no
// commerce sale projection) put in front of CreateHold, in the lock order of the hold path. The sale paths
// themselves lock commerce's sale_event / sale_show (catalog.SaleFromProjection).
func lockSale(ctx context.Context, tx pgx.Tx, showID string) (struct{}, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM catalog.event WHERE id = (SELECT event_id FROM catalog.show WHERE id = $1) FOR SHARE`, showID); err != nil {
		return struct{}{}, err
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM catalog.show WHERE id = $1 FOR SHARE`, showID)
	return struct{}{}, err
}

// hold runs CreateHold in its own hot tx after lockSale, the lock order orders will use.
func hold(ctx context.Context, pool *pgxpool.Pool, r HoldRequest) (Hold, error) {
	return pgerr.TxRetry(ctx, pool, true, func(tx pgx.Tx) (Hold, error) {
		if _, err := lockSale(ctx, tx, r.ShowID); err != nil {
			return Hold{}, err
		}
		return CreateHold(ctx, tx, r)
	})
}

// inTx runs fn in its own hot tx and commits.
func inTx[T any](ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) (T, error)) (T, error) {
	return pgerr.TxRetry(ctx, pool, true, fn)
}

type counters struct{ Held, Sold, Capacity int }

func ttCounters(t *testing.T, pool *pgxpool.Pool, tt string) counters {
	t.Helper()
	var c counters
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT held_count, sold_count, capacity FROM ticket_type WHERE id = $1`, tt).Scan(&c.Held, &c.Sold, &c.Capacity))
	return c
}

// bucketTotals sums the bucket counters of a bucketed ticket type.
func bucketTotals(t *testing.T, pool *pgxpool.Pool, tt string) counters {
	t.Helper()
	var c counters
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT coalesce(sum(held_count),0), coalesce(sum(sold_count),0),
        coalesce(sum(capacity),0) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt).Scan(&c.Held, &c.Sold, &c.Capacity))
	return c
}

func quota(t *testing.T, pool *pgxpool.Pool, show, customer string) (held, sold int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT held_qty, sold_qty FROM customer_show_quota
      WHERE show_id = $1 AND customer_id = $2`, show, customer).Scan(&held, &sold))
	return
}

func requireCode(t *testing.T, err error, code string) *Error {
	t.Helper()
	require.Error(t, err)
	ie, ok := AsError(err)
	require.True(t, ok, "want *inventory.Error %s, got %v", code, err)
	require.Equal(t, code, ie.Code, "details: %v", ie.Details)
	return ie
}

func requireNoViolations(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	v, err := CheckInvariants(context.Background(), pool)
	require.NoError(t, err)
	require.Empty(t, v)
}

// seedPaidOrder inserts a customer and a PAID orders row with one order_item per GA ticket (qty of tt), the
// rows I3 counts. Used where a test converts / reacquires and then checks invariants.
func seedPaidOrder(t *testing.T, ctx context.Context, tx pgx.Tx, s seeded, orderID, customerID string, qty int) {
	t.Helper()
	_, err := tx.Exec(ctx, `INSERT INTO identity.customer (id, email) VALUES ($1, $2) ON CONFLICT DO NOTHING`, customerID, customerID+"@x.vn")
	require.NoError(t, err)
	total := s.Price * int64(qty)
	_, err = tx.Exec(ctx, `INSERT INTO orders (id, code, customer_id, event_id, show_id, status, subtotal_amount,
        total_amount, pricing_snapshot, paid_at) VALUES ($1, $6, $2, $3, $4, 'PAID', $5, $5, '{}', now())`,
		orderID, customerID, s.EventID, s.ShowID, total, orderID)
	require.NoError(t, err)
	for i := 0; i < qty; i++ {
		_, err = tx.Exec(ctx, `INSERT INTO order_item (order_id, ticket_type_id, unit_price) VALUES ($1, $2, $3)`,
			orderID, s.TTID, s.Price)
		require.NoError(t, err)
	}
}
