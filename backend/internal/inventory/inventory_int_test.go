//go:build int

package inventory

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/pgerr"
)

func TestCreateHoldGA(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10, Price: 750_000})
	cust := newID()
	r := holdReq(s, cust, 3, 4)
	before := time.Now()
	h, err := hold(ctx, pool, r)
	require.NoError(t, err)

	require.NotEmpty(t, h.ID)
	require.WithinDuration(t, before.Add(10*time.Minute), h.ExpiresAt, 5*time.Second)
	require.Len(t, h.Items, 3, "one item per ticket")
	for _, it := range h.Items {
		require.Equal(t, s.TTID, it.TicketTypeID)
		require.Nil(t, it.ShowSeatID)
		require.Nil(t, it.SeatLabel)
		require.Equal(t, int64(750_000), it.UnitPrice)
	}
	require.Equal(t, counters{Held: 3, Sold: 0, Capacity: 10}, ttCounters(t, pool, s.TTID))
	held, sold := quota(t, pool, s.ShowID, cust)
	require.Equal(t, 3, held)
	require.Equal(t, 0, sold)

	var orderID, status string
	var total, lineQty, bucket int
	require.NoError(t, pool.QueryRow(ctx, `SELECT h.order_id::text, h.status::text, h.total_qty, l.qty, l.bucket_no
      FROM hold h JOIN hold_line l ON l.hold_id = h.id WHERE h.id = $1 AND l.ticket_type_id = $2`, h.ID, s.TTID).
		Scan(&orderID, &status, &total, &lineQty, &bucket))
	require.Equal(t, r.OrderID, orderID)
	require.Equal(t, "ACTIVE", status)
	require.Equal(t, 3, total)
	require.Equal(t, 3, lineQty)
	require.Equal(t, 0, bucket)

	var events int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE type = 'inventory.hold.created'
      AND payload->>'holdId' = $1`, h.ID).Scan(&events))
	require.Equal(t, 1, events)
	requireNoViolations(t, pool)
}

// T1.
func TestCreateHoldSoldOut(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10})
	_, err := hold(ctx, pool, holdReq(s, newID(), 10, 10))
	require.NoError(t, err)
	_, err = hold(ctx, pool, holdReq(s, newID(), 1, 10))
	requireCode(t, err, "SOLD_OUT")
	require.Equal(t, 10, ttCounters(t, pool, s.TTID).Held)
	requireNoViolations(t, pool)
}

// T2.
func TestCreateHoldInsufficient(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10})
	_, err := hold(ctx, pool, holdReq(s, newID(), 7, 10))
	require.NoError(t, err)
	cust := newID()
	_, err = hold(ctx, pool, holdReq(s, cust, 4, 10))
	ie := requireCode(t, err, "INSUFFICIENT_QUANTITY")
	require.Equal(t, 409, ie.Status)
	require.Equal(t, 3, ie.Details["remaining"])
	require.Equal(t, 7, ttCounters(t, pool, s.TTID).Held, "counter unchanged")
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM customer_show_quota WHERE customer_id = $1`, cust).Scan(&n))
	require.Zero(t, n, "the quota row rolled back with the tx")
	requireNoViolations(t, pool)
}

func TestCreateHoldPausedOrOutsideWindow(t *testing.T) {
	ctx, pool := setup(t)
	cases := []struct {
		name   string
		opts   showOpts
		reason string
	}{
		{"paused", showOpts{Status: "PAUSED"}, "PAUSED"},
		{"not started", showOpts{StartsIn: time.Hour, EndsIn: 2 * time.Hour}, "NOT_STARTED"},
		{"ended", showOpts{StartsIn: -2 * time.Hour, EndsIn: -time.Hour}, "ENDED"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := seedShow(t, pool, c.opts)
			_, err := hold(ctx, pool, holdReq(s, newID(), 1, 10))
			ie := requireCode(t, err, "SALES_CLOSED")
			require.Equal(t, 409, ie.Status)
			require.Equal(t, c.reason, ie.Details["reason"])
			if c.reason == "NOT_STARTED" {
				require.NotNil(t, ie.Details["saleStartsAt"])
			}
			require.Zero(t, ttCounters(t, pool, s.TTID).Held)
		})
	}
	t.Run("ticket type of another show", func(t *testing.T) {
		a := seedShow(t, pool, showOpts{})
		b := seedShow(t, pool, showOpts{})
		r := holdReq(a, newID(), 1, 10)
		r.Items[0].TicketTypeID = b.TTID
		_, err := hold(ctx, pool, r)
		ie := requireCode(t, err, "TICKET_TYPE_NOT_FOUND")
		require.Equal(t, 404, ie.Status)
	})
	t.Run("seats are Task 4", func(t *testing.T) {
		s := seedShow(t, pool, showOpts{Seated: true})
		r := holdReq(s, newID(), 1, 10)
		r.Items[0].TicketTypeID = s.SeatedID
		_, err := hold(ctx, pool, r)
		requireCode(t, err, "INVALID_SEAT_SELECTION")
		r = holdReq(s, newID(), 1, 10)
		r.SeatIDs = []string{newID()}
		_, err = hold(ctx, pool, r)
		requireCode(t, err, "INVALID_SEAT_SELECTION")
	})
	t.Run("max per order", func(t *testing.T) {
		s := seedShow(t, pool, showOpts{MaxPerOrder: 2})
		_, err := hold(ctx, pool, holdReq(s, newID(), 3, 10))
		ie := requireCode(t, err, "QUANTITY_LIMIT_EXCEEDED")
		require.Equal(t, "ORDER_MAX", ie.Details["scope"])
	})
}

// T9.
func TestCreateHoldQuota(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 50})
	cust := newID()

	h, err := hold(ctx, pool, holdReq(s, cust, 3, 4))
	require.NoError(t, err)
	ok, err := inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ReleaseHold(ctx, tx, h.ID, "CUSTOMER_CANCEL") })
	require.NoError(t, err)
	require.True(t, ok)

	r := holdReq(s, cust, 4, 4)
	h, err = hold(ctx, pool, r)
	require.NoError(t, err, "released tickets do not count")
	ok, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ConvertHoldToSold(ctx, tx, h.ID, r.OrderID) })
	require.NoError(t, err)
	require.True(t, ok)

	_, err = hold(ctx, pool, holdReq(s, cust, 1, 4))
	ie := requireCode(t, err, "QUANTITY_LIMIT_EXCEEDED")
	require.Equal(t, 422, ie.Status)
	require.Equal(t, "CUSTOMER_SHOW", ie.Details["scope"])
	require.Equal(t, 4, ie.Details["limit"])
	require.Equal(t, 4, ie.Details["used"])

	_, err = hold(ctx, pool, holdReq(s, newID(), 5, 4))
	ie = requireCode(t, err, "QUANTITY_LIMIT_EXCEEDED")
	require.Equal(t, "CUSTOMER_SHOW", ie.Details["scope"])
	held, sold := quota(t, pool, s.ShowID, cust)
	require.Equal(t, 0, held)
	require.Equal(t, 4, sold)
}

// T10.
func TestCreateHoldActiveExists(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 50})
	cust := newID()
	first := holdReq(s, cust, 1, 10)
	_, err := hold(ctx, pool, first)
	require.NoError(t, err)
	_, err = hold(ctx, pool, holdReq(s, cust, 1, 10))
	ie := requireCode(t, err, "ACTIVE_ORDER_EXISTS")
	require.Equal(t, 409, ie.Status)
	require.Equal(t, first.OrderID, ie.Details["orderId"])
	require.Equal(t, 1, ttCounters(t, pool, s.TTID).Held)
	requireNoViolations(t, pool)
}

// T4, T7.
func TestConvertRelease(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10})
	cust := newID()
	r := holdReq(s, cust, 2, 10)
	h, err := hold(ctx, pool, r)
	require.NoError(t, err)

	ok, err := inTx(ctx, pool, func(tx pgx.Tx) (bool, error) {
		seedPaidOrder(t, ctx, tx, s, r.OrderID, cust, 2)
		return ConvertHoldToSold(ctx, tx, h.ID, r.OrderID)
	})
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, counters{Held: 0, Sold: 2, Capacity: 10}, ttCounters(t, pool, s.TTID))
	held, sold := quota(t, pool, s.ShowID, cust)
	require.Equal(t, 0, held)
	require.Equal(t, 2, sold)
	var status, reason string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status::text, end_reason FROM hold WHERE id = $1`, h.ID).Scan(&status, &reason))
	require.Equal(t, "CONVERTED", status)
	require.Equal(t, "PAID", reason)

	ok, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ConvertHoldToSold(ctx, tx, h.ID, r.OrderID) })
	require.NoError(t, err)
	require.False(t, ok, "second convert is a no-op")
	ok, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ReleaseHold(ctx, tx, h.ID, "ADMIN") })
	require.NoError(t, err)
	require.False(t, ok, "release after convert is a no-op")
	require.Equal(t, counters{Held: 0, Sold: 2, Capacity: 10}, ttCounters(t, pool, s.TTID))
	requireNoViolations(t, pool)

	// T4: hold → release → release.
	cust2 := newID()
	h2, err := hold(ctx, pool, holdReq(s, cust2, 3, 10))
	require.NoError(t, err)
	for i, want := range []bool{true, false} {
		ok, err := inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ReleaseHold(ctx, tx, h2.ID, "CUSTOMER_CANCEL") })
		require.NoError(t, err)
		require.Equal(t, want, ok, "release #%d", i+1)
	}
	require.Equal(t, counters{Held: 0, Sold: 2, Capacity: 10}, ttCounters(t, pool, s.TTID))
	held, _ = quota(t, pool, s.ShowID, cust2)
	require.Zero(t, held)
	ok, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ReleaseHold(ctx, tx, newID(), "") })
	require.NoError(t, err)
	require.False(t, ok, "unknown hold")
	requireNoViolations(t, pool)
}

func TestReleaseExpiredReason(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10})
	end := func(id string) (status, reason string) {
		require.NoError(t, pool.QueryRow(ctx, `SELECT status::text, end_reason FROM hold WHERE id = $1`, id).Scan(&status, &reason))
		return
	}
	release := func(id, reason string) {
		ok, err := inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ReleaseHold(ctx, tx, id, reason) })
		require.NoError(t, err)
		require.True(t, ok)
	}
	expire := func(id string) {
		_, err := pool.Exec(ctx, `UPDATE hold SET expires_at = now() - interval '1 second' WHERE id = $1`, id)
		require.NoError(t, err)
	}

	h, err := hold(ctx, pool, holdReq(s, newID(), 1, 10))
	require.NoError(t, err)
	expire(h.ID)
	release(h.ID, "")
	st, rs := end(h.ID)
	require.Equal(t, "EXPIRED", st)
	require.Equal(t, "EXPIRED", rs)

	h, err = hold(ctx, pool, holdReq(s, newID(), 1, 10))
	require.NoError(t, err)
	release(h.ID, "")
	st, rs = end(h.ID)
	require.Equal(t, "RELEASED", st)
	require.Equal(t, "UNSPECIFIED", rs)

	h, err = hold(ctx, pool, holdReq(s, newID(), 1, 10))
	require.NoError(t, err)
	expire(h.ID)
	release(h.ID, "PAYMENT_FAILED")
	st, rs = end(h.ID)
	require.Equal(t, "RELEASED", st)
	require.Equal(t, "PAYMENT_FAILED", rs)

	require.Zero(t, ttCounters(t, pool, s.TTID).Held)
	var events int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE type = 'inventory.hold.released'`).Scan(&events))
	require.Equal(t, 3, events)
	requireNoViolations(t, pool)
}

// T8 (GA).
func TestReacquire(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10})
	cust := newID()
	r := holdReq(s, cust, 3, 10)
	h, err := hold(ctx, pool, r)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE hold SET expires_at = now() - interval '1 second' WHERE id = $1`, h.ID)
	require.NoError(t, err)
	ok, err := inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ReleaseHold(ctx, tx, h.ID, "") })
	require.NoError(t, err)
	require.True(t, ok)

	items := []ReacquireItem{{TicketTypeID: s.TTID}, {TicketTypeID: s.TTID}, {TicketTypeID: s.TTID}}
	ok, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) {
		if ok, err := ConvertHoldToSold(ctx, tx, h.ID, r.OrderID); err != nil || ok {
			return false, errors.New("convert of an expired hold must be false")
		}
		seedPaidOrder(t, ctx, tx, s, r.OrderID, cust, 3)
		return Reacquire(ctx, tx, s.ShowID, r.OrderID, cust, items)
	})
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, counters{Held: 0, Sold: 3, Capacity: 10}, ttCounters(t, pool, s.TTID))
	_, sold := quota(t, pool, s.ShowID, cust)
	require.Equal(t, 3, sold)
	var status string
	require.NoError(t, pool.QueryRow(ctx, `SELECT status::text FROM hold WHERE id = $1`, h.ID).Scan(&status))
	require.Equal(t, "EXPIRED", status, "reacquire does not touch the old hold")
	requireNoViolations(t, pool)

	// Not enough: a second GA type sorting after s.TTID is sold out, so the first update succeeds and must be
	// undone by the savepoint.
	tt2 := "ffffffff-ffff-ffff-ffff-ffffffffffff"
	_, err = pool.Exec(ctx, `INSERT INTO ticket_type (id, show_id, seq_no, code, name, price, mode, capacity, sold_count,
        sale_starts_at, sale_ends_at) VALUES ($1, $2, 2, 'GA2', 'GA2', 1000, 'GA', 1, 1, now() - interval '1 hour', now() + interval '1 day')`,
		tt2, s.ShowID)
	require.NoError(t, err)
	cust2 := newID()
	_, err = pool.Exec(ctx, `INSERT INTO customer_show_quota (show_id, customer_id) VALUES ($1, $2)`, s.ShowID, cust2)
	require.NoError(t, err)
	ok, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) {
		ok, err := Reacquire(ctx, tx, s.ShowID, newID(), cust2,
			[]ReacquireItem{{TicketTypeID: tt2}, {TicketTypeID: s.TTID}, {TicketTypeID: s.TTID}})
		if err != nil {
			return ok, err
		}
		// the tx is still usable after the savepoint rollback
		_, err = tx.Exec(ctx, `SELECT 1`)
		return ok, err
	})
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, counters{Held: 0, Sold: 3, Capacity: 10}, ttCounters(t, pool, s.TTID), "no partial change")
	held, sold := quota(t, pool, s.ShowID, cust2)
	require.Zero(t, held)
	require.Zero(t, sold)
	var events int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE type = 'inventory.sold.reacquired'`).Scan(&events))
	require.Equal(t, 1, events)
}

func TestReleaseSold(t *testing.T) {
	ctx, pool := setup(t)
	for _, restock := range []bool{true, false} {
		s := seedShow(t, pool, showOpts{Capacity: 10})
		cust := newID()
		r := holdReq(s, cust, 2, 10)
		h, err := hold(ctx, pool, r)
		require.NoError(t, err)
		_, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) {
			seedPaidOrder(t, ctx, tx, s, r.OrderID, cust, 2)
			return ConvertHoldToSold(ctx, tx, h.ID, r.OrderID)
		})
		require.NoError(t, err)
		_, err = inTx(ctx, pool, func(tx pgx.Tx) (struct{}, error) {
			return struct{}{}, ReleaseSold(ctx, tx, r.OrderID, restock)
		})
		require.NoError(t, err)
		want := counters{Held: 0, Sold: 0, Capacity: 10}
		if !restock {
			want.Capacity = 8
		}
		require.Equal(t, want, ttCounters(t, pool, s.TTID), "restock=%v", restock)
		_, sold := quota(t, pool, s.ShowID, cust)
		require.Zero(t, sold)
	}
}

func TestBucketsSumCapacity(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 100, Buckets: 8})
	rows, err := pool.Query(ctx, `SELECT bucket_no, capacity FROM ticket_type_bucket WHERE ticket_type_id = $1 ORDER BY bucket_no`, s.TTID)
	require.NoError(t, err)
	caps, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]int, error) {
		var v [2]int
		return v, r.Scan(&v[0], &v[1])
	})
	require.NoError(t, err)
	require.Equal(t, [][2]int{{0, 13}, {1, 13}, {2, 13}, {3, 13}, {4, 12}, {5, 12}, {6, 12}, {7, 12}}, caps)
	require.NoError(t, inTxErr(ctx, pool, func(tx pgx.Tx) error { return InitBuckets(ctx, tx, s.TTID) }), "idempotent")

	cust := newID()
	r := holdReq(s, cust, 2, 10)
	h, err := hold(ctx, pool, r)
	require.NoError(t, err)
	var bucket int
	require.NoError(t, pool.QueryRow(ctx, `SELECT bucket_no FROM hold_line WHERE hold_id = $1`, h.ID).Scan(&bucket))
	require.Equal(t, startBucket(cust, 8), bucket, "first choice is hash(customer) %% n")
	var bh int
	require.NoError(t, pool.QueryRow(ctx, `SELECT held_count FROM ticket_type_bucket WHERE ticket_type_id = $1 AND bucket_no = $2`,
		s.TTID, bucket).Scan(&bh))
	require.Equal(t, 2, bh)
	require.Equal(t, counters{Held: 0, Sold: 0, Capacity: 100}, ttCounters(t, pool, s.TTID), "ticket_type counters stay 0")
	require.Equal(t, counters{Held: 2, Sold: 0, Capacity: 100}, bucketTotals(t, pool, s.TTID))
	requireNoViolations(t, pool)

	ok, err := inTx(ctx, pool, func(tx pgx.Tx) (bool, error) {
		seedPaidOrder(t, ctx, tx, s, r.OrderID, cust, 2)
		return ConvertHoldToSold(ctx, tx, h.ID, r.OrderID)
	})
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, counters{Held: 0, Sold: 2, Capacity: 100}, bucketTotals(t, pool, s.TTID))
	requireNoViolations(t, pool)

	// Capacity 20 in 8 buckets, qty 1: probing sells every last ticket, then SOLD_OUT.
	small := seedShow(t, pool, showOpts{Capacity: 20, Buckets: 8, MaxPerOrder: 4})
	for i := 0; i < 20; i++ {
		_, err := hold(ctx, pool, holdReq(small, newID(), 1, 10))
		require.NoError(t, err, "hold #%d", i+1)
	}
	_, err = hold(ctx, pool, holdReq(small, newID(), 1, 10))
	requireCode(t, err, "SOLD_OUT")
	require.Equal(t, counters{Held: 20, Sold: 0, Capacity: 20}, bucketTotals(t, pool, small.TTID))
	requireNoViolations(t, pool)
}

// T11 path: a bug that drops the WHERE guard makes Postgres raise 23514; the hot path maps it to SOLD_OUT and
// counts it.
func TestCheckViolationMapsSoldOut(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10, Buckets: 2})
	for _, q := range []struct{ sql, constraint string }{
		{`UPDATE ticket_type SET held_count = capacity + 1 WHERE id = $1`, "ticket_type_no_oversell"},
		{`UPDATE ticket_type_bucket SET held_count = capacity + 1 WHERE ticket_type_id = $1`, "ticket_type_bucket_no_oversell"},
	} {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, q.sql, s.TTID)
		_ = tx.Rollback(ctx)
		require.True(t, pgerr.Is(err, "23514", q.constraint), "raw update: %v", err)

		before := CheckViolations.Load()
		mapped := mapErr(err)
		ie := requireCode(t, mapped, "SOLD_OUT")
		require.Equal(t, 409, ie.Status)
		require.Equal(t, before+1, CheckViolations.Load())
	}
	busy := mapErr(&pgconn.PgError{Code: "55P03"})
	require.True(t, errors.Is(busy, ErrBusy))
	require.Equal(t, "55P03", pgerr.Code(busy), "TxRetry still sees the SQLSTATE and retries")
}

func inTxErr(ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, fn func(pgx.Tx) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
