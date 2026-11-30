//go:build int

package inventory

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalog"
)

// Task 3 review carry-over: QUANTITY_LIMIT_EXCEEDED from the total > limit pre-check carries used (01 §3.4
// step 1 details {scope, limit, used}).
func TestQuotaPrecheckReportsUsed(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 50})
	cust := newID()
	r := holdReq(s, cust, 3, 4)
	h, err := hold(ctx, pool, r)
	require.NoError(t, err)
	_, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ConvertHoldToSold(ctx, tx, h.ID, r.OrderID) })
	require.NoError(t, err)

	_, err = hold(ctx, pool, holdReq(s, cust, 5, 4))
	ie := requireCode(t, err, "QUANTITY_LIMIT_EXCEEDED")
	require.Equal(t, map[string]any{"scope": "CUSTOMER_SHOW", "limit": 4, "used": 3}, ie.Details)
	_, err = hold(ctx, pool, holdReq(s, newID(), 5, 4))
	ie = requireCode(t, err, "QUANTITY_LIMIT_EXCEEDED")
	require.Equal(t, map[string]any{"scope": "CUSTOMER_SHOW", "limit": 4, "used": 0}, ie.Details, "no quota row yet")
}

// Carry-over: fragmented buckets (enough in total, no single bucket fits) → INSUFFICIENT_QUANTITY with
// details.remaining = the most one order can still get.
func TestFragmentedBucketsRemaining(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 6, Buckets: 2, MaxPerOrder: 4})
	for i := 0; i < 2; i++ {
		_, err := hold(ctx, pool, holdReq(s, newID(), 2, 10))
		require.NoError(t, err)
	}
	require.Equal(t, counters{Held: 4, Sold: 0, Capacity: 6}, bucketTotals(t, pool, s.TTID))
	_, err := hold(ctx, pool, holdReq(s, newID(), 2, 10))
	ie := requireCode(t, err, "INSUFFICIENT_QUANTITY")
	require.Equal(t, 1, ie.Details["remaining"])
	requireNoViolations(t, pool)
}

// Carry-over: the hold insert's ON CONFLICT DO NOTHING fallback. B's pre-check runs while A's hold is not
// committed yet (it sees nothing), B then waits on A's quota row; once A commits, B's hold insert conflicts and
// the fallback answers ACTIVE_ORDER_EXISTS with A's order.
func TestActiveOrderExistsFallback(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10})
	cust := newID()
	a := holdReq(s, cust, 1, 10)
	txA, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = txA.Rollback(ctx) }()
	_, err = catalog.SaleFromCatalog.LockForSale(ctx, txA, s.ShowID)
	require.NoError(t, err)
	_, err = CreateHold(ctx, txA, a)
	require.NoError(t, err)

	var pidB int
	done := make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		_, err := pgxInTx(ctx, pool, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pidB); err != nil {
				return err
			}
			close(ready)
			if _, err := catalog.SaleFromCatalog.LockForSale(ctx, tx, s.ShowID); err != nil {
				return err
			}
			_, err := CreateHold(ctx, tx, holdReq(s, cust, 1, 10))
			return err
		})
		done <- err
	}()
	<-ready
	require.Eventually(t, func() bool {
		var waiting bool
		_ = pool.QueryRow(ctx, `SELECT coalesce(wait_event_type = 'Lock', false) FROM pg_stat_activity WHERE pid = $1`, pidB).Scan(&waiting)
		return waiting
	}, 5*time.Second, 10*time.Millisecond, "B waits on A's quota row, past its pre-check")
	require.NoError(t, txA.Commit(ctx))
	err = <-done
	ie := requireCode(t, err, "ACTIVE_ORDER_EXISTS")
	require.Equal(t, a.OrderID, ie.Details["orderId"])
	held, _ := quota(t, pool, s.ShowID, cust)
	require.Equal(t, 1, held, "B's quota increment rolled back")
	requireNoViolations(t, pool)
}

func pgxInTx(ctx context.Context, pool interface {
	Begin(context.Context) (pgx.Tx, error)
}, fn func(pgx.Tx) error) (struct{}, error) {
	return struct{}{}, inTxErr(ctx, pool, fn)
}

// Carry-over: I1 catches a bucketed type without bucket rows, I2 a hold line on a bucket that does not exist.
func TestInvariantsBucketRows(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10})
	_, err := pool.Exec(ctx, `UPDATE ticket_type SET inventory_buckets = 4 WHERE id = $1`, s.TTID)
	require.NoError(t, err)
	v, err := CheckInvariants(ctx, pool)
	require.NoError(t, err)
	require.Contains(t, v, Violation{Invariant: "I1 buckets ≠ ticket_type", Ref: s.TTID})

	b := seedShow(t, pool, showOpts{Capacity: 10, Buckets: 2})
	h, err := hold(ctx, pool, holdReq(b, newID(), 1, 10))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE hold_line SET bucket_no = 7 WHERE hold_id = $1`, h.ID)
	require.NoError(t, err)
	v, err = CheckInvariants(ctx, pool)
	require.NoError(t, err)
	require.Contains(t, v, Violation{Invariant: "I2 hold line on a missing bucket", Ref: b.TTID + "/7"})
}

// Carry-over: Reacquire and ReleaseSold on a bucketed type.
func TestBucketReacquireAndReleaseSold(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 4, Buckets: 2})
	cust := newID()
	r := holdReq(s, cust, 2, 10)
	h, err := hold(ctx, pool, r)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE hold SET expires_at = now() - interval '1 second' WHERE id = $1`, h.ID)
	require.NoError(t, err)
	ok, err := inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ReleaseHold(ctx, tx, h.ID, "") })
	require.NoError(t, err)
	require.True(t, ok)

	ok, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) {
		seedPaidOrder(t, ctx, tx, s, r.OrderID, cust, 2)
		return Reacquire(ctx, tx, s.ShowID, r.OrderID, cust, []ReacquireItem{{TicketTypeID: s.TTID}, {TicketTypeID: s.TTID}})
	})
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, counters{Held: 0, Sold: 2, Capacity: 4}, bucketTotals(t, pool, s.TTID))
	requireNoViolations(t, pool)

	// 3 more do not fit in one bucket of 2: false, nothing changed
	ok, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) {
		return Reacquire(ctx, tx, s.ShowID, newID(), newID(), []ReacquireItem{{TicketTypeID: s.TTID}, {TicketTypeID: s.TTID}, {TicketTypeID: s.TTID}})
	})
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, counters{Held: 0, Sold: 2, Capacity: 4}, bucketTotals(t, pool, s.TTID))

	// refund without restock: sold and capacity both drop, on the buckets and ticket_type.capacity
	_, err = inTx(ctx, pool, func(tx pgx.Tx) (struct{}, error) {
		if err := ReleaseSold(ctx, tx, r.OrderID, false); err != nil {
			return struct{}{}, err
		}
		_, err := tx.Exec(ctx, `UPDATE order_item SET status = 'REFUNDED' WHERE order_id = $1`, r.OrderID)
		return struct{}{}, err
	})
	require.NoError(t, err)
	require.Equal(t, counters{Held: 0, Sold: 0, Capacity: 2}, bucketTotals(t, pool, s.TTID))
	require.Equal(t, 2, ttCounters(t, pool, s.TTID).Capacity)
	_, sold := quota(t, pool, s.ShowID, cust)
	require.Zero(t, sold)
	requireNoViolations(t, pool)
}
