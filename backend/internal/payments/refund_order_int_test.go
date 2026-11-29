//go:build int

package payments

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/outbox"
)

// The refund worker's events (refund.completed, refund.failed, payment.incident_opened) are keyed by the
// order: their transaction takes the order's row lock first, so against another transaction of the same
// order (here one holding the lock and writing an order-keyed event, as Apply does) it waits, takes its
// seq after the other's commit, and seq order = commit order: the relay publishes the key in commit order.
func TestRefundEventsFollowOrderLock(t *testing.T) {
	e := startEnv(t)
	s := seedShow(t, e.pool, 100)

	// a LATE_PAYMENT refund (APPROVED) of order o: the order is cancelled, then its payment succeeds
	refundOf := func(t *testing.T) refundRow {
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		c := e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/cancel", "", map[string]string{"Authorization": o.b.auth, "Idempotency-Key": "c"})
		require.Equal(t, 200, c.Code)
		_, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		r := refundRow{OrderID: o.id, AttemptID: a.id}
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text, kind::text, amount FROM refund WHERE payment_attempt_id = $1`, a.id).
			Scan(&r.ID, &r.Kind, &r.Amount))
		return r
	}

	for name, run := range map[string]func(r refundRow) error{
		"refundSucceeded": func(r refundRow) error {
			return e.svc.refundSucceeded(bg, r, RefundResult{Status: RefundSucceeded, ProviderRefundTxnID: "RT-1"})
		},
		"refundManual": func(r refundRow) error { return e.svc.refundManual(bg, r, "refused", "99") },
	} {
		t.Run(name, func(t *testing.T) {
			r := refundOf(t)
			other, err := e.pool.Begin(bg)
			require.NoError(t, err)
			defer func() { _ = other.Rollback(bg) }()
			_, err = orders.LockOrder(bg, other, r.OrderID)
			require.NoError(t, err)
			otherID, err := outbox.AddID(bg, other, "order", r.OrderID, "order.refunded", map[string]any{"orderId": r.OrderID})
			require.NoError(t, err)

			done := make(chan error, 1)
			go func() { done <- run(r) }()
			select {
			case err := <-done:
				t.Fatalf("%s committed while another transaction holds the order (err %v): its event's seq "+
					"precedes a later commit of the same key", name, err)
			case <-time.After(300 * time.Millisecond):
			}
			require.NoError(t, other.Commit(bg))
			require.NoError(t, <-done)

			var seqs []int64
			rows, err := e.pool.Query(bg, `SELECT seq FROM outbox WHERE key = $1 AND (id = $2 OR created_at > (SELECT created_at FROM outbox WHERE id = $2))
              ORDER BY created_at`, r.OrderID, otherID)
			require.NoError(t, err)
			for rows.Next() {
				var q int64
				require.NoError(t, rows.Scan(&q))
				seqs = append(seqs, q)
			}
			require.NoError(t, rows.Err())
			require.GreaterOrEqual(t, len(seqs), 2, "the other event and the refund's")
			for i := 1; i < len(seqs); i++ {
				require.Greater(t, seqs[i], seqs[0], "the refund's events come after the commit of the other transaction")
			}
		})
	}
}
