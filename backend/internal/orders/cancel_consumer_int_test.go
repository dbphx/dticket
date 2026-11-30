//go:build int

package orders

// The sale-cancellation consumer (07 §5.1 C1, §8 C1 rows): admin cancels a show / an event through the
// catalogadmin HTTP handler; the consumer cancels PENDING_PAYMENT orders (hold released) and refunds PAID
// ones (SALE_CANCELLED + refund.execute), re-runnable. The refund's execution (order → REFUNDED) is
// covered in payments (TestReconcile / TestSaleCancelledRefundCompletesOrder).

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/catalogadmin"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/wr/adapters"
)

// adminCancel posts an admin cancel (path: /v1/admin/shows/{id}/cancel or /v1/admin/events/{id}/cancel).
func adminCancel(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"reason":"Nghệ sĩ ốm"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Dev-Staff", "00000000-0000-4000-8000-0000000000aa")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// markPaid makes a PENDING_PAYMENT order PAID by a SUCCEEDED attempt of its total (what payments.Apply
// does: convert the hold, set paid_attempt_id, transition) and returns the attempt id.
func (e *env) markPaid(t *testing.T, orderID, holdID string) string {
	t.Helper()
	aid := e.insertAttempt(t, orderID, "SUCCEEDED", time.Hour)
	require.NoError(t, pgx.BeginFunc(bg, e.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(bg, `UPDATE payment_attempt a SET amount = o.total_amount, succeeded_at = now()
          FROM orders o WHERE a.id = $1 AND o.id = a.order_id`, aid); err != nil {
			return err
		}
		if _, err := LockOrder(bg, tx, orderID); err != nil {
			return err
		}
		ok, err := inventory.ConvertHoldToSold(bg, tx, holdID, orderID)
		require.True(t, ok)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(bg, `UPDATE orders SET paid_attempt_id = $2, pricing_locked = true WHERE id = $1`, orderID, aid); err != nil {
			return err
		}
		ok, err = Transition(bg, tx, orderID, []Status{StatusPendingPayment}, StatusPaid, "PAYMENT_SUCCEEDED")
		require.True(t, ok)
		return err
	}))
	return aid
}

// consume runs the consumer once the outbox rows are past the settle delay.
func (e *env) consume(t *testing.T) int {
	t.Helper()
	time.Sleep(cancelSettle + 100*time.Millisecond)
	n, err := e.svc.ConsumeCancellations(bg)
	require.NoError(t, err)
	return n
}

func TestCancelConsumer(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	e.seedCfg(t, cfgOpts{state: "OFF"})
	r := chi.NewRouter()
	catalogadmin.New(catalogadmin.NewRepo(e.pool), adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).
		WithSaleState(saleproj.LocalSaleState(e.pool, slog.New(slog.DiscardHandler))).Mount(r)
	admin := http.Handler(r)

	t.Run("TestCancelConsumerRefundsPaidAndReleasesPending", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{Capacity: 10})
		_, pending, pendingHold := e.newOrder(t, s, 2)
		_, paid, paidHold := e.newOrder(t, s, 3)
		attempt := e.markPaid(t, paid, paidHold)
		var total int64
		require.NoError(t, e.pool.QueryRow(bg, `SELECT total_amount FROM orders WHERE id = $1`, paid).Scan(&total))
		require.Equal(t, 2, e.held(t, s.TTID))
		checkInvariants(t, e.pool)

		rec := adminCancel(t, admin, "/v1/admin/shows/"+s.ShowID+"/cancel")
		require.Equal(t, 200, rec.Code, rec.Body.String())
		require.GreaterOrEqual(t, e.consume(t), 1)

		// PENDING_PAYMENT → CANCELLED (SALE_CANCELLED), hold released with SHOW_CANCELLED, counters back
		require.Equal(t, "CANCELLED", e.orderStatus(t, pending))
		require.Equal(t, "RELEASED", e.holdStatus(t, pendingHold))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM hold WHERE id = $1 AND end_reason = 'SHOW_CANCELLED'`, pendingHold))
		require.Equal(t, 0, e.held(t, s.TTID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM order_status_history WHERE order_id = $1
            AND from_status = 'PENDING_PAYMENT' AND to_status = 'CANCELLED' AND reason = 'SALE_CANCELLED'`, pending))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.cancelled'
            AND payload->>'orderId' = $1 AND payload->>'reason' = 'SALE_CANCELLED'`, pending))

		// PAID → stays PAID until the refund succeeds; one SALE_CANCELLED refund of the total, approved, its job
		require.Equal(t, "PAID", e.orderStatus(t, paid))
		var refundID, status string
		var amount int64
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text, status::text, amount FROM refund
          WHERE order_id = $1 AND payment_attempt_id = $2 AND kind = 'SALE_CANCELLED' AND source = 'SYSTEM'`, paid, attempt).
			Scan(&refundID, &status, &amount))
		require.Equal(t, "APPROVED", status)
		require.Equal(t, total, amount)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM job WHERE queue = 'refund.execute' AND dedupe_key = $1
            AND payload->>'refundId' = $2 AND done_at IS NULL`, "refund:"+refundID, refundID))
		require.Equal(t, 3, e.count(t, `SELECT count(*) FROM order_item WHERE order_id = $1 AND status = 'REFUND_PENDING'`, paid))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'refund.approved' AND payload->>'refundId' = $1
            AND payload->>'voidReason' = 'SHOW_CANCELLED' AND jsonb_array_length(payload->'orderItemIds') = 3`, refundID))
		// sold tickets stay sold until the refund succeeds (I3 still holds)
		require.Equal(t, 3, e.count(t, `SELECT sold_count FROM ticket_type WHERE id = $1`, s.TTID))
		checkInvariants(t, e.pool)
	})

	t.Run("TestCancelConsumerPartiallyRefunded", func(t *testing.T) {
		// what is left to refund excludes staff / customer refunds still in flight (they will move
		// refunded_amount when they succeed); system refunds never count
		s := seedShow(t, e.pool, showOpts{Capacity: 10})
		_, id, hold := e.newOrder(t, s, 2)
		attempt := e.markPaid(t, id, hold)
		var total int64
		require.NoError(t, e.pool.QueryRow(bg, `SELECT total_amount FROM orders WHERE id = $1`, id).Scan(&total))
		require.NoError(t, pgx.BeginFunc(bg, e.pool, func(tx pgx.Tx) error {
			if _, err := LockOrder(bg, tx, id); err != nil {
				return err
			}
			if _, err := tx.Exec(bg, `UPDATE orders SET refunded_amount = 200000 WHERE id = $1`, id); err != nil {
				return err
			}
			_, err := Transition(bg, tx, id, []Status{StatusPaid}, StatusPartiallyRefunded, "ADMIN_REFUND")
			return err
		}))
		_, err := e.pool.Exec(bg, `INSERT INTO refund (order_id, payment_attempt_id, kind, status, amount, source) VALUES
            ($1, $2, 'CUSTOMER', 'APPROVED', 300000, 'ADMIN'),
            ($1, $2, 'CUSTOMER', 'FAILED', 70000, 'CUSTOMER_REQUEST'),
            ($1, $2, 'CUSTOMER', 'REJECTED', 111111, 'ADMIN'),
            ($1, $2, 'CUSTOMER', 'MANUAL_REQUIRED', 22222, 'ADMIN'),
            ($1, $2, 'LATE_PAYMENT', 'APPROVED', 50000, 'SYSTEM')`, id, attempt)
		require.NoError(t, err)

		require.NoError(t, e.svc.CancelOrdersOfShows(bg, []string{s.ShowID})) // show not cancelled: left alone
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM refund WHERE order_id = $1 AND kind = 'SALE_CANCELLED'`, id))
		_, err = e.pool.Exec(bg, `UPDATE show SET status = 'CANCELLED' WHERE id = $1`, s.ShowID)
		require.NoError(t, err)
		require.NoError(t, e.svc.CancelOrdersOfShows(bg, []string{s.ShowID}))
		// APPROVED and FAILED (retried by the worker) are subtracted; REJECTED, MANUAL_REQUIRED and system ones are not
		require.Equal(t, int(total-200000-300000-70000), e.count(t, `SELECT amount FROM refund WHERE order_id = $1 AND kind = 'SALE_CANCELLED'`, id))
		require.Equal(t, "PARTIALLY_REFUNDED", e.orderStatus(t, id))
	})

	t.Run("TestCancelConsumerFailureCounted", func(t *testing.T) {
		// an order that cannot be closed (its row locked elsewhere) is reported with a consecutive-failure
		// count and returned as an error (the consumer stays blocked); the count clears on success
		s := seedShow(t, e.pool, showOpts{Capacity: 10})
		_, id, _ := e.newOrder(t, s, 1)
		_, err := e.pool.Exec(bg, `UPDATE show SET status = 'CANCELLED' WHERE id = $1`, s.ShowID)
		require.NoError(t, err)
		tx, err := e.pool.Begin(bg)
		require.NoError(t, err)
		_, err = tx.Exec(bg, `SELECT 1 FROM orders WHERE id = $1 FOR UPDATE`, id)
		require.NoError(t, err)
		require.Error(t, e.svc.CancelOrdersOfShows(bg, []string{s.ShowID}))
		v, ok := e.svc.cancelFails.Load("order:" + id)
		require.True(t, ok)
		require.EqualValues(t, 1, v.(*atomic.Int64).Load())
		require.NoError(t, tx.Rollback(bg))
		require.NoError(t, e.svc.CancelOrdersOfShows(bg, []string{s.ShowID}))
		_, ok = e.svc.cancelFails.Load("order:" + id)
		require.False(t, ok)
		require.Equal(t, "CANCELLED", e.orderStatus(t, id))
	})

	t.Run("TestCancelConsumerIdempotent", func(t *testing.T) {
		// event cancel (all its shows), consumed, then the consumer re-reads its overlap window and the cursor
		// is reset: nothing more happens
		s := seedShow(t, e.pool, showOpts{Capacity: 10})
		_, pending, pendingHold := e.newOrder(t, s, 1)
		_, paid, paidHold := e.newOrder(t, s, 1)
		e.markPaid(t, paid, paidHold)

		rec := adminCancel(t, admin, "/v1/admin/events/"+s.EventID+"/cancel")
		require.Equal(t, 200, rec.Code, rec.Body.String())
		e.consume(t)
		require.Equal(t, "CANCELLED", e.orderStatus(t, pending))
		require.Equal(t, "RELEASED", e.holdStatus(t, pendingHold))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE order_id = $1 AND kind = 'SALE_CANCELLED'`, paid))

		snapshot := func() []int {
			return []int{
				e.count(t, `SELECT count(*) FROM refund WHERE order_id = $1`, paid),
				e.count(t, `SELECT count(*) FROM job WHERE queue = 'refund.execute'`),
				e.count(t, `SELECT count(*) FROM outbox WHERE type IN ('order.cancelled','refund.approved','inventory.hold.released')`),
				e.count(t, `SELECT count(*) FROM order_status_history WHERE order_id = ANY($1::uuid[])`, []string{pending, paid}),
				e.held(t, s.TTID),
			}
		}
		before := snapshot()
		// the overlap window re-reads the same events
		_, err := e.svc.ConsumeCancellations(bg)
		require.NoError(t, err)
		// a full replay from the start of the outbox
		_, err = e.pool.Exec(bg, `DELETE FROM waiting_room_outbox_cursor WHERE consumer = $1`, CancelConsumerName)
		require.NoError(t, err)
		e.consume(t)
		// and the direct entry point twice, concurrently
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				require.NoError(t, e.svc.CancelOrdersOfShows(bg, []string{s.ShowID}))
			}()
		}
		wg.Wait()
		require.Equal(t, before, snapshot())
		checkInvariants(t, e.pool)
	})

	t.Run("TestHoldVsAdminCancelRace", func(t *testing.T) {
		// 07 §8 C1: holds racing an admin show cancel. The cancel (event → show FOR UPDATE) waits for hold
		// transactions in flight (FOR SHARE); a hold committed first is cancelled by the consumer, a hold
		// after the cancel gets 409 SALES_CLOSED. Never a live hold on a cancelled show.
		// deterministic interleaving: a hold tx (the create-order tx: LockForSale → CreateHold → insertOrder)
		// is in flight when the admin cancels; the cancel waits for it, then the consumer cancels its order
		s := seedShow(t, e.pool, showOpts{Capacity: 10})
		b := e.buyer(t)
		si, err := e.svc.readShow(bg, s.ShowID)
		require.NoError(t, err)
		in := CreateInput{CustomerID: b.cid, Key: "inflight", Req: createReq{ShowID: s.ShowID}}
		in.Req.Items = append(in.Req.Items, struct {
			TicketTypeID string `json:"ticketTypeId"`
			Qty          int    `json:"qty"`
		}{s.TTID, 2})
		orderID := OrderID(b.cid, in.Key)
		tx, err := e.pool.Begin(bg)
		require.NoError(t, err)
		_, err = catalog.LockForSale(bg, tx, s.ShowID)
		require.NoError(t, err)
		h, err := inventory.CreateHold(bg, tx, inventory.HoldRequest{OrderID: orderID, ShowID: s.ShowID, CustomerID: b.cid,
			Items: []inventory.Item{{TicketTypeID: s.TTID, Qty: 2}}, TTL: si.TTL, Limit: si.Limit})
		require.NoError(t, err)
		_, err = e.svc.insertOrder(bg, tx, orderID, in, si, h)
		require.NoError(t, err)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- adminCancel(t, admin, "/v1/admin/shows/"+s.ShowID+"/cancel") }()
		select {
		case r := <-done:
			t.Fatalf("the cancel did not wait for the hold tx: %d %s", r.Code, r.Body.String())
		case <-time.After(400 * time.Millisecond):
		}
		require.NoError(t, tx.Commit(bg))
		select {
		case r := <-done:
			require.Equal(t, 200, r.Code, r.Body.String())
		case <-time.After(5 * time.Second):
			t.Fatal("the cancel did not finish after the hold tx committed")
		}
		r := e.create(e.buyer(t), "after-"+uuid.NewString(), gaBody(s, 1))
		require.Equal(t, 409, r.Code, r.Body.String())
		require.Equal(t, "SALES_CLOSED", errOf(t, r).Error.Code)
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, orderID))
		e.consume(t)
		require.Equal(t, "CANCELLED", e.orderStatus(t, orderID))
		require.Equal(t, "RELEASED", e.holdStatus(t, h.ID))
		require.Equal(t, 0, e.held(t, s.TTID))
		checkInvariants(t, e.pool)

		// real concurrency: many hold requests and the cancel at once
		for round := range 3 {
			s := seedShow(t, e.pool, showOpts{Capacity: 100})
			const buyers = 24
			bs := make([]buyerT, buyers)
			for i := range bs {
				bs[i] = e.buyer(t)
			}
			start := make(chan struct{})
			codes := make([]*httptest.ResponseRecorder, buyers)
			var cancelRec *httptest.ResponseRecorder
			var wg sync.WaitGroup
			for i := range bs {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					codes[i] = e.create(bs[i], "race-"+uuid.NewString(), gaBody(s, 1))
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				time.Sleep(time.Duration(round) * 5 * time.Millisecond) // vary the interleaving
				cancelRec = adminCancel(t, admin, "/v1/admin/shows/"+s.ShowID+"/cancel")
			}()
			close(start)
			wg.Wait()
			require.Equal(t, 200, cancelRec.Code, cancelRec.Body.String())

			var created []string
			closed := 0
			for i, r := range codes {
				switch r.Code {
				case 201:
					created = append(created, viewOf(t, r).OrderID)
				case 409:
					require.Equal(t, "SALES_CLOSED", errOf(t, r).Error.Code, r.Body.String())
					closed++
				default:
					t.Fatalf("buyer %d: unexpected %d %s", i, r.Code, r.Body.String())
				}
			}
			t.Logf("round %d: %d holds committed before the cancel, %d SALES_CLOSED", round, len(created), closed)

			e.consume(t)
			for _, id := range created {
				require.Equal(t, "CANCELLED", e.orderStatus(t, id))
			}
			require.Equal(t, 0, e.count(t, `SELECT count(*) FROM hold WHERE show_id = $1 AND status = 'ACTIVE'`, s.ShowID))
			require.Equal(t, len(created), e.count(t, `SELECT count(*) FROM hold WHERE show_id = $1 AND end_reason = 'SHOW_CANCELLED'`, s.ShowID))
			require.Equal(t, 0, e.held(t, s.TTID))
			require.Equal(t, 0, e.count(t, `SELECT coalesce(sum(held_qty), 0) FROM customer_show_quota WHERE show_id = $1`, s.ShowID))

			// after the cancel: always SALES_CLOSED
			r := e.create(e.buyer(t), "late-"+uuid.NewString(), gaBody(s, 1))
			require.Equal(t, 409, r.Code, r.Body.String())
			require.Equal(t, "SALES_CLOSED", errOf(t, r).Error.Code)
			checkInvariants(t, e.pool)
		}
	})
}
