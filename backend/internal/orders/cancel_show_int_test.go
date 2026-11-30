//go:build int

package orders

// The orders.cancel_show job (07 §5.1 C1, §8 C1 rows; plan services-split Task 10): admin cancels a show / an
// event through the catalogadmin HTTP handler, whose SaleStateService command queues the job; the job cancels
// PENDING_PAYMENT orders (hold released) and refunds PAID ones (SALE_CANCELLED + refund.execute), re-runnable.
// Every case runs under both SALE_STATE_SOURCE values. The refund's execution (order → REFUNDED) is covered
// in payments (TestReconcile / TestSaleCancelledRefundCompletesOrder).

import (
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
)

var saleSources = []catalog.SaleSource{catalog.SaleFromProjection, catalog.SaleFromCatalog}

// adminRouter is catalog's admin routes (on catalog's search_path) with commerce's sale services in-process.
func (e *env) adminRouter(t *testing.T) http.Handler {
	r := chi.NewRouter()
	log := slog.New(slog.DiscardHandler)
	catalogadmin.New(catalogadmin.NewRepo(testkit.CatalogPool(t, e.pool)), adapters.MockStaffAuth{}, log).
		WithSaleState(saleproj.LocalSaleState(e.pool, log)).WithSaleControl(saleproj.LocalSaleControl(e.pool)).Mount(r)
	return r
}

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

// runCancelJobs runs every pending orders.cancel_show job once, as the runner would (done on success), and
// returns how many it ran. A job that fails fails the test.
func (e *env) runCancelJobs(t *testing.T) int {
	t.Helper()
	n, err := e.runCancelJobsErr()
	require.NoError(t, err)
	return n
}

func (e *env) runCancelJobsErr() (int, error) {
	rows, err := e.pool.Query(bg, `SELECT id::text, payload::text FROM job WHERE queue = $1 AND done_at IS NULL ORDER BY id`,
		saleproj.QueueCancelShow)
	if err != nil {
		return 0, err
	}
	type j struct{ id, payload string }
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (j, error) {
		var v j
		return v, r.Scan(&v.id, &v.payload)
	})
	if err != nil {
		return 0, err
	}
	for _, x := range list {
		if err := e.svc.HandleCancelShow(bg, json.RawMessage(x.payload)); err != nil {
			return 0, fmt.Errorf("job %s: %w", x.payload, err)
		}
		if _, err := e.pool.Exec(bg, `UPDATE job SET done_at = now() WHERE id = $1`, x.id); err != nil {
			return 0, err
		}
	}
	return len(list), nil
}

func cancelPayload(eventID, showID string) json.RawMessage {
	return json.RawMessage(`{"showId":"` + showID + `","eventId":"` + eventID + `"}`)
}

// arrival is when buyer i of a race round sends its hold: round 0 a burst of 100, then 100 more from 1.5 s;
// round 1 a stream, one every 15 ms. Both leave gaps in which the cancel's FOR UPDATE gets the row: holds
// that keep overlapping would make it wait for all of them (share lockers do not queue behind it).
func arrival(round, i int) time.Duration {
	if round == 0 {
		if i < 100 {
			return 0
		}
		return 1500*time.Millisecond + time.Duration(i-100)*time.Millisecond
	}
	return time.Duration(i) * 15 * time.Millisecond
}

// blockedJob reports whether err reschedules the job without giving it up (jobs.ErrRetryAt).
func blockedJob(err error) bool {
	var r jobs.ErrRetryAt
	return errors.As(err, &r) && r.At.After(time.Now())
}

func TestCancelShowJob(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	e.seedCfg(t, cfgOpts{state: "OFF"})
	admin := e.adminRouter(t)
	cmd := &saleproj.Commands{Pool: e.pool, Log: slog.New(slog.DiscardHandler)}
	t.Cleanup(func() { e.svc.Sale = "" })

	for _, src := range saleSources {
		e.svc.Sale = src
		t.Run(string(src), func(t *testing.T) {
			t.Run("TestCancelShowJobRefundsPaidAndReleasesPending", func(t *testing.T) {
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
				require.Equal(t, 1, e.count(t, `SELECT count(*) FROM job WHERE queue = $1 AND dedupe_key = $2`,
					saleproj.QueueCancelShow, "cancel:"+s.ShowID))
				require.Equal(t, 1, e.runCancelJobs(t))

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

			t.Run("TestCancelShowJobPartiallyRefunded", func(t *testing.T) {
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

				// a job for a show that is not cancelled closes nothing
				require.NoError(t, e.svc.HandleCancelShow(bg, cancelPayload(s.EventID, s.ShowID)))
				require.Equal(t, 0, e.count(t, `SELECT count(*) FROM refund WHERE order_id = $1 AND kind = 'SALE_CANCELLED'`, id))
				rec := adminCancel(t, admin, "/v1/admin/shows/"+s.ShowID+"/cancel")
				require.Equal(t, 200, rec.Code, rec.Body.String())
				e.runCancelJobs(t)
				// APPROVED and FAILED (retried by the worker) are subtracted; REJECTED, MANUAL_REQUIRED and system ones are not
				require.Equal(t, int(total-200000-300000-70000), e.count(t, `SELECT amount FROM refund WHERE order_id = $1 AND kind = 'SALE_CANCELLED'`, id))
				require.Equal(t, "PARTIALLY_REFUNDED", e.orderStatus(t, id))
			})

			t.Run("TestCancelShowJobFailureBlocksJob", func(t *testing.T) {
				// an order that cannot be closed (its row locked elsewhere) is reported with a consecutive-failure
				// count (alert=P1) and the job is rescheduled without being given up; the count clears on success
				s := seedShow(t, e.pool, showOpts{Capacity: 10})
				_, id, _ := e.newOrder(t, s, 1)
				_, err := cmd.CancelShow(bg, s.EventID, s.ShowID, false)
				require.NoError(t, err)
				cancelShowRows(t, e.pool, s.ShowID)
				tx, err := e.pool.Begin(bg)
				require.NoError(t, err)
				_, err = tx.Exec(bg, `SELECT 1 FROM orders WHERE id = $1 FOR UPDATE`, id)
				require.NoError(t, err)
				err = e.svc.HandleCancelShow(bg, cancelPayload(s.EventID, s.ShowID))
				require.True(t, blockedJob(err), "the job stays blocked, got %v", err)
				v, ok := e.svc.cancelFails.Load("order:" + id)
				require.True(t, ok)
				require.EqualValues(t, 1, v.(*atomic.Int64).Load())
				require.NoError(t, tx.Rollback(bg))
				require.Equal(t, 1, e.runCancelJobs(t))
				_, ok = e.svc.cancelFails.Load("order:" + id)
				require.False(t, ok)
				require.Equal(t, "CANCELLED", e.orderStatus(t, id))
			})

			t.Run("TestCancelShowJobIdempotent", func(t *testing.T) {
				// event cancel (all its shows), its jobs run, then everything again: the jobs re-run, a repeated
				// CancelEvent after the job rows are gone (dedupe lasts 7 days) queues and runs them again, and the
				// handler twice concurrently. Nothing more happens.
				s := seedShow(t, e.pool, showOpts{Capacity: 10})
				_, pending, pendingHold := e.newOrder(t, s, 1)
				_, paid, paidHold := e.newOrder(t, s, 1)
				e.markPaid(t, paid, paidHold)

				rec := adminCancel(t, admin, "/v1/admin/events/"+s.EventID+"/cancel")
				require.Equal(t, 200, rec.Code, rec.Body.String())
				require.Equal(t, 1, e.runCancelJobs(t))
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
				_, err := e.pool.Exec(bg, `UPDATE job SET done_at = NULL WHERE queue = $1 AND dedupe_key = $2`,
					saleproj.QueueCancelShow, "cancel:"+s.ShowID)
				require.NoError(t, err)
				require.Equal(t, 1, e.runCancelJobs(t))
				_, err = e.pool.Exec(bg, `DELETE FROM job WHERE queue = $1`, saleproj.QueueCancelShow)
				require.NoError(t, err)
				_, err = cmd.CancelEvent(bg, s.EventID, []string{s.ShowID})
				require.NoError(t, err)
				require.Equal(t, 1, e.runCancelJobs(t))
				var wg sync.WaitGroup
				for range 2 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						require.NoError(t, e.svc.HandleCancelShow(bg, cancelPayload(s.EventID, s.ShowID)))
					}()
				}
				wg.Wait()
				require.Equal(t, before, snapshot())
				checkInvariants(t, e.pool)
			})

			t.Run("TestCancelShowJobCoversEveryShowOfTheEvent", func(t *testing.T) {
				// an event cancel closes the orders of every show of the event as they are at run time, also of
				// a show the command did not queue a job for (created while the event was being cancelled)
				s := seedShow(t, e.pool, showOpts{Capacity: 10})
				var venue, show2, tt2 string
				require.NoError(t, e.pool.QueryRow(bg, `SELECT venue_id::text FROM show WHERE id = $1`, s.ShowID).Scan(&venue))
				require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
                  VALUES ($1, $2, now() + interval '40 days', now() + interval '40 days 3 hours') RETURNING id::text`,
					s.EventID, venue).Scan(&show2))
				require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity,
                    max_per_order, sale_starts_at, sale_ends_at)
                  VALUES ($1, 1, 'GA', 'Vé thường', 500000, 'GA', 10, 10, now() - interval '1 hour', now() + interval '1 day')
                  RETURNING id::text`, show2).Scan(&tt2))
				bumpAndProject(t, e.pool, s.EventID)
				_, first, _ := e.newOrder(t, s, 1)
				_, second, _ := e.newOrder(t, seededShow{EventID: s.EventID, ShowID: show2, TTID: tt2}, 1)

				// the command was told of the first show only, and commerce queues nothing for the second
				_, err := cmd.CancelEvent(bg, s.EventID, []string{s.ShowID})
				require.NoError(t, err)
				_, err = e.pool.Exec(bg, `DELETE FROM job WHERE queue = $1 AND dedupe_key = $2`, saleproj.QueueCancelShow, "cancel:"+show2)
				require.NoError(t, err)
				_, err = e.pool.Exec(bg, `UPDATE event SET status = 'CANCELLED' WHERE id = $1`, s.EventID)
				require.NoError(t, err)
				require.Equal(t, 1, e.runCancelJobs(t))
				require.Equal(t, "CANCELLED", e.orderStatus(t, first))
				require.Equal(t, "CANCELLED", e.orderStatus(t, second))
				checkInvariants(t, e.pool)
			})

			t.Run("TestCancelShowJobEventScopeShowWithoutSaleRow", func(t *testing.T) {
				// Task 10 review: an event cancel's order on a show commerce has no sale_show row for (the
				// projection locker finds nothing) is decided by the event's cancelled flag, not left blocked
				if src != catalog.SaleFromProjection {
					t.Skip("the catalog locker always finds catalog's show")
				}
				s := seedShow(t, e.pool, showOpts{Capacity: 10})
				var venue, show2, tt2 string
				require.NoError(t, e.pool.QueryRow(bg, `SELECT venue_id::text FROM show WHERE id = $1`, s.ShowID).Scan(&venue))
				require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
                  VALUES ($1, $2, now() + interval '40 days', now() + interval '40 days 3 hours') RETURNING id::text`,
					s.EventID, venue).Scan(&show2))
				require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity,
                    max_per_order, sale_starts_at, sale_ends_at)
                  VALUES ($1, 1, 'GA', 'Vé thường', 500000, 'GA', 10, 10, now() - interval '1 hour', now() + interval '1 day')
                  RETURNING id::text`, show2).Scan(&tt2))
				bumpAndProject(t, e.pool, s.EventID)
				_, first, _ := e.newOrder(t, s, 1)
				_, second, _ := e.newOrder(t, seededShow{EventID: s.EventID, ShowID: show2, TTID: tt2}, 1)
				_, err := e.pool.Exec(bg, `DELETE FROM commerce.sale_show WHERE id = $1`, show2) // commerce never saw it
				require.NoError(t, err)

				_, err = cmd.CancelEvent(bg, s.EventID, []string{s.ShowID})
				require.NoError(t, err)
				require.Equal(t, 1, e.runCancelJobs(t), "not blocked")
				require.Equal(t, "CANCELLED", e.orderStatus(t, first))
				require.Equal(t, "CANCELLED", e.orderStatus(t, second), "decided by the event's cancelled flag")
				checkInvariants(t, e.pool)
			})

			t.Run("TestCancelShowJobUnknownShow", func(t *testing.T) {
				// a job of a show commerce has no row for: the event's cancelled flag settles it; otherwise
				// the job is rescheduled (alert P1), never finished with the cancel unapplied
				if src != catalog.SaleFromProjection {
					t.Skip("projection rows only")
				}
				s := seedShow(t, e.pool, showOpts{Capacity: 10})
				_, live, _ := e.newOrder(t, s, 1)
				ghost := uuid.NewString()
				err := e.svc.HandleCancelShow(bg, cancelPayload(s.EventID, ghost))
				require.True(t, blockedJob(err), "event not cancelled: blocked, got %v", err)
				require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, live))
				require.True(t, blockedJob(e.svc.HandleCancelShow(bg, cancelPayload("not-a-uuid", ghost))), "no event to decide: blocked")

				_, err = cmd.CancelEvent(bg, s.EventID, []string{s.ShowID})
				require.NoError(t, err)
				require.NoError(t, e.svc.HandleCancelShow(bg, cancelPayload(s.EventID, ghost)))
				require.Equal(t, "CANCELLED", e.orderStatus(t, live), "the event's orders are closed")
				require.NoError(t, e.svc.HandleCancelShow(bg, json.RawMessage(`{`)), "an unreadable payload: logged P1, finished")
				_, err = e.pool.Exec(bg, `UPDATE job SET done_at = now() WHERE queue = $1 AND done_at IS NULL`, saleproj.QueueCancelShow)
				require.NoError(t, err)
				checkInvariants(t, e.pool)
			})

			t.Run("TestCancelShowJobWaitsForCatalog", func(t *testing.T) {
				// commerce's command has committed, catalog has not recorded the cancel yet (its transaction runs
				// after the command). Projection: holds lock commerce's rows, so a hold is refused at once and the
				// job closes the order made before. Catalog (the rollback): holds still pass on catalog's rows, so
				// the job closes nothing and waits (rescheduled, even with no order yet) until catalog's rows show
				// the cancel; then it closes the orders, also one taken in between.
				s := seedShow(t, e.pool, showOpts{Capacity: 10})
				if src.Projection() {
					_, before, _ := e.newOrder(t, s, 1)
					_, err := cmd.CancelShow(bg, s.EventID, s.ShowID, false)
					require.NoError(t, err)
					r := e.create(e.buyer(t), "after-"+uuid.NewString(), gaBody(s, 1))
					require.Equal(t, 409, r.Code, r.Body.String())
					require.NoError(t, e.svc.HandleCancelShow(bg, cancelPayload(s.EventID, s.ShowID)))
					require.Equal(t, "CANCELLED", e.orderStatus(t, before))
					return
				}
				_, err := cmd.CancelShow(bg, s.EventID, s.ShowID, false)
				require.NoError(t, err)
				err = e.svc.HandleCancelShow(bg, cancelPayload(s.EventID, s.ShowID)) // no order yet: still waits
				require.True(t, blockedJob(err), "the job waits for catalog, got %v", err)
				_, between, _ := e.newOrder(t, s, 1) // catalog's rows still say on sale
				_, err = e.pool.Exec(bg, `UPDATE show SET status = 'CANCELLED' WHERE id = $1`, s.ShowID)
				require.NoError(t, err)
				require.NoError(t, e.svc.HandleCancelShow(bg, cancelPayload(s.EventID, s.ShowID)))
				require.Equal(t, "CANCELLED", e.orderStatus(t, between))
				_, ok := e.svc.cancelFails.Load("wait:" + s.ShowID)
				require.False(t, ok)
			})

			t.Run("TestHoldVsAdminCancelRace", func(t *testing.T) {
				// 07 §8 C1: holds racing an admin show cancel. The cancel waits for hold transactions in flight
				// (FOR SHARE on the sale rows of src); a hold committed first is cancelled by the job, a hold after
				// the cancel gets 409 SALES_CLOSED. Never a live hold on a cancelled show.
				// deterministic interleaving: a hold tx (the create-order tx: LockForSale → CreateHold → insertOrder)
				// is in flight when the admin cancels; the cancel waits for it, then the job cancels its order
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
				_, err = e.svc.Sale.LockForSale(bg, tx, s.ShowID)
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
				e.runCancelJobs(t)
				require.Equal(t, "CANCELLED", e.orderStatus(t, orderID))
				require.Equal(t, "RELEASED", e.holdStatus(t, h.ID))
				require.Equal(t, 0, e.held(t, s.TTID))
				checkInvariants(t, e.pool)

				// real concurrency: 200 hold requests and the cancel at once. The job runs as soon as the cancel has
				// answered, while holds may still be in flight, and is not run again: an order it did not see would
				// be a hold committed after the cancel, and would stay PENDING_PAYMENT.
				for round := range 2 {
					s := seedShow(t, e.pool, showOpts{Capacity: 300})
					const buyers = 200
					bs := make([]buyerT, buyers)
					for i := range bs {
						bs[i] = e.buyer(t)
					}
					start := make(chan struct{})
					codes := make([]*httptest.ResponseRecorder, buyers)
					var wg sync.WaitGroup
					for i := range bs {
						wg.Add(1)
						go func() {
							defer wg.Done()
							<-start
							time.Sleep(arrival(round, i))
							codes[i] = e.create(bs[i], "race-"+uuid.NewString(), gaBody(s, 1))
						}()
					}
					jobDone := make(chan error, 1)
					var cancelRec *httptest.ResponseRecorder
					go func() {
						<-start
						time.Sleep(50 * time.Millisecond) // the cancel lands inside the stream
						// buyers holding the rows past the admin's lock_timeout get 503 ADMIN_BUSY_RETRY: the admin
						// repeats (a repeated command is a no-op), as the Retry-After asks
						for try := 0; try < 3; try++ {
							cancelRec = adminCancel(t, admin, "/v1/admin/shows/"+s.ShowID+"/cancel")
							if cancelRec.Code != 503 || !strings.Contains(cancelRec.Body.String(), "ADMIN_BUSY_RETRY") {
								break
							}
						}
						if cancelRec.Code != 200 {
							jobDone <- fmt.Errorf("cancel: %d %s", cancelRec.Code, cancelRec.Body.String())
							return
						}
						_, err := e.runCancelJobsErr()
						jobDone <- err
					}()
					close(start)
					wg.Wait()
					require.NoError(t, <-jobDone)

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
					t.Logf("%s round %d: %d holds committed before the cancel, %d SALES_CLOSED", src, round, len(created), closed)

					for _, id := range created {
						require.Equal(t, "CANCELLED", e.orderStatus(t, id), "a hold committed after the cancel")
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
		})
	}
}
