//go:build int

package payments

// Apply (07 §3.3, §7, §8 payment rows): one test per incident row.

import (
	"encoding/json"
	"github.com/google/uuid"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestApply(t *testing.T) {
	e := startEnv(t)
	t.Cleanup(func() { e.healthy(t) })

	t.Run("TestApplySuccess", func(t *testing.T) {
		e.svc.TicketsInProcess = true
		defer func() { e.svc.TicketsInProcess = false }()
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 2)
		a := e.attempt(t, o)
		require.Equal(t, "PENDING", a.status)
		require.Equal(t, int64(1_000_000), a.amount)

		out, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Applied, out)
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		require.Equal(t, a.id, e.str(t, `SELECT paid_attempt_id::text FROM orders WHERE id = $1`, o.id))
		require.Equal(t, "SUCCEEDED", e.attemptRow(t, a.id).status)
		require.Equal(t, "IPN", e.str(t, `SELECT result_source FROM payment_attempt WHERE id = $1`, a.id))
		require.Equal(t, "mock", e.str(t, `SELECT payer_fingerprint FROM payment_attempt WHERE id = $1`, a.id))
		require.Equal(t, 2, e.count(t, `SELECT sold_count FROM ticket_type WHERE id = $1`, s.TTID))
		require.Equal(t, 0, e.count(t, `SELECT held_count FROM ticket_type WHERE id = $1`, s.TTID))
		require.Equal(t, "CONVERTED", e.str(t, `SELECT status::text FROM hold WHERE id = $1`, o.hold))
		var payload map[string]any
		var raw []byte
		require.NoError(t, e.pool.QueryRow(bg, `SELECT payload FROM outbox WHERE type = 'order.paid' AND payload->>'orderId' = $1`, o.id).Scan(&raw))
		require.NoError(t, json.Unmarshal(raw, &payload))
		require.Equal(t, o.b.cid, payload["customerId"])
		require.Contains(t, payload, "admissionJti")
		require.Equal(t, a.id, payload["paidAttemptId"])
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM order_status_history WHERE order_id = $1 AND to_status = 'PAID'
            AND reason = 'PAYMENT_SUCCEEDED'`, o.id))

		// again: the attempt is final → DUPLICATE, nothing written
		out, err = e.svc.Apply(bg, success(a, SourceQuery))
		require.NoError(t, err)
		require.Equal(t, Duplicate, out)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.paid' AND payload->>'orderId' = $1`, o.id))
		// TICKETING_MODE=inprocess (set for this order): ticketing got the order with PAID, in the ticketing
		// schema, once — snapshot, state PAID at the seq of order.paid, tickets.issue; replays add nothing
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM ticketing.job WHERE queue = 'tickets.issue' AND dedupe_key = $1
            AND payload->>'orderId' = $2`, "tickets.issue:"+o.id, o.id))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM commerce.job WHERE queue = 'tickets.issue'`),
			"tickets.issue lands in ticketing's own job table, never in the payer's (commerce)")
		out, err = e.svc.Apply(bg, success(a, SourceReturn))
		require.NoError(t, err)
		require.Equal(t, Duplicate, out)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM ticketing.job WHERE queue = 'tickets.issue' AND payload->>'orderId' = $1`, o.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM ticketing.order_state st JOIN outbox ob ON ob.seq = st.version_seq
            WHERE st.order_id = $1 AND st.status = 'PAID' AND ob.type = 'order.paid' AND ob.key = $2`, o.id, o.id))
		require.Equal(t, o.b.cid+"@test.local", e.str(t, `SELECT payload->>'buyerEmail' FROM ticketing.order_snapshot WHERE order_id = $1`, o.id),
			"the tickets go to the e-mail the order took from the account")
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		// unknown reference
		out, err = e.svc.Apply(bg, VerifiedResult{Provider: MethodMock, ProviderRef: "NOPE", Outcome: OutcomeSuccess, Amount: 1})
		require.NoError(t, err)
		require.Equal(t, NotFound, out)
		e.healthy(t)
	})

	t.Run("TestApplyStorm", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 3)
		a := e.attempt(t, o)
		form := e.mock.SignForm(a.ref, OutcomeSuccess, a.amount, "TX-STORM")
		var wg sync.WaitGroup
		var mu sync.Mutex
		outs := map[ApplyOutcome]int{}
		ipnCodes := map[string]int{}
		start := make(chan struct{})
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				r := e.ipn(form)
				var b struct{ Result string }
				_ = json.Unmarshal(r.Body.Bytes(), &b)
				mu.Lock()
				ipnCodes[b.Result]++
				mu.Unlock()
			}()
		}
		for _, src := range []string{SourceQuery, SourceQuery, SourceQuery, SourceReturn} {
			wg.Add(1)
			go func(src string) {
				defer wg.Done()
				<-start
				out, err := e.svc.Apply(bg, success(a, src))
				require.NoError(t, err)
				mu.Lock()
				outs[out]++
				mu.Unlock()
			}(src)
		}
		close(start)
		wg.Wait()
		require.Equal(t, 1, outs[Applied]+ipnCodes[string(Applied)], "outs=%v ipn=%v", outs, ipnCodes)
		require.Equal(t, 8, outs[Duplicate]+ipnCodes[string(Duplicate)], "outs=%v ipn=%v", outs, ipnCodes)
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.paid' AND payload->>'orderId' = $1`, o.id))
		require.Equal(t, 3, e.count(t, `SELECT sold_count FROM ticket_type WHERE id = $1`, s.TTID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM order_status_history WHERE order_id = $1 AND to_status = 'PAID'`, o.id))
		require.Equal(t, 5, e.count(t, `SELECT count(*) FROM payment_callback_log WHERE provider_ref = $1 AND channel = 'IPN'`, a.ref))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM refund WHERE order_id = $1`, o.id))
		e.healthy(t)
	})

	t.Run("TestApplyBadSignatureOrAmount", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		// bad signature: 400, logged, nothing changes
		form := e.mock.SignForm(a.ref, OutcomeSuccess, a.amount, "TX-BAD")
		form.Set("sig", form.Get("sig")[:60]+"0000")
		before := IPNSignatureInvalid.Load()
		r := e.ipn(form)
		require.Equal(t, http.StatusBadRequest, r.Code)
		require.Equal(t, before+1, IPNSignatureInvalid.Load())
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_callback_log WHERE provider_ref = $1
            AND signature_valid = false AND outcome = 'REJECTED_SIGNATURE'`, a.ref))
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, o.id))
		require.Equal(t, "PENDING", e.attemptRow(t, a.id).status)

		// wrong amount: attempt AMOUNT_MISMATCH, incident, refund awaiting approval, order unchanged
		r = e.ipn(e.mock.SignForm(a.ref, OutcomeSuccess, a.amount-1000, "TX-AMT"))
		require.Equal(t, http.StatusOK, r.Code)
		require.JSONEq(t, `{"result":"AMOUNT_MISMATCH"}`, r.Body.String())
		require.Equal(t, "AMOUNT_MISMATCH", e.attemptRow(t, a.id).status)
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, o.id))
		require.Equal(t, "ACTIVE", e.str(t, `SELECT status::text FROM hold WHERE id = $1`, o.hold))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_incident WHERE attempt_id = $1 AND type = 'AMOUNT_MISMATCH'`, a.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1 AND kind = 'AMOUNT_MISMATCH'
            AND status = 'REQUESTED' AND amount = $2`, a.id, a.amount-1000))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM job WHERE queue = 'refund.execute' AND payload->>'refundId' IN
            (SELECT id::text FROM refund WHERE payment_attempt_id = $1)`, a.id))
		// the same mismatching IPN again: no second incident / refund
		r = e.ipn(e.mock.SignForm(a.ref, OutcomeSuccess, a.amount-1000, "TX-AMT"))
		require.Equal(t, http.StatusOK, r.Code)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_incident WHERE attempt_id = $1`, a.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1`, a.id))
		// an AMOUNT_MISMATCH attempt never becomes SUCCEEDED, even with the right amount later
		out, err := e.svc.Apply(bg, success(a, SourceQuery))
		require.NoError(t, err)
		require.Equal(t, Duplicate, out)
		r = e.ipn(e.mock.SignForm(a.ref, OutcomeSuccess, a.amount, "TX-OK"))
		require.JSONEq(t, `{"result":"DUPLICATE"}`, r.Body.String())
		require.Equal(t, "AMOUNT_MISMATCH", e.attemptRow(t, a.id).status)
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, o.id))
		e.healthy(t)
	})

	t.Run("TestApplyLateReacquire", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 2)
		a := e.attempt(t, o)
		e.expire(t, o)
		require.Equal(t, 0, e.count(t, `SELECT held_count FROM ticket_type WHERE id = $1`, s.TTID))
		out, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Late, out)
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		require.Equal(t, 2, e.count(t, `SELECT sold_count FROM ticket_type WHERE id = $1`, s.TTID))
		require.Equal(t, "true", e.str(t, `SELECT payload->>'late' FROM outbox WHERE type = 'order.paid' AND payload->>'orderId' = $1`, o.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM order_status_history WHERE order_id = $1 AND from_status = 'EXPIRED'
            AND to_status = 'PAID' AND reason = 'LATE_PAYMENT_REHELD'`, o.id))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM refund WHERE order_id = $1`, o.id))
		e.healthy(t)
	})

	t.Run("TestApplyLateNoSeatsRefund", func(t *testing.T) {
		s := seedShow(t, e.pool, 2)
		o := e.newOrder(t, s, 2)
		a := e.attempt(t, o)
		e.expire(t, o)
		e.newOrder(t, s, 2) // someone else takes the seats back
		out, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Refunded, out)
		require.Equal(t, "EXPIRED", e.orderStatus(t, o.id))
		require.Equal(t, "SUCCEEDED", e.attemptRow(t, a.id).status)
		require.Equal(t, 0, e.count(t, `SELECT sold_count FROM ticket_type WHERE id = $1`, s.TTID))
		var refundID string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text FROM refund WHERE payment_attempt_id = $1 AND kind = 'LATE_PAYMENT'
            AND status = 'APPROVED' AND amount = $2 AND source = 'SYSTEM'`, a.id, a.amount).Scan(&refundID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM job WHERE queue = 'refund.execute' AND dedupe_key = $1`, "refund:"+refundID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_incident WHERE attempt_id = $1 AND type = 'LATE_PAYMENT_NO_INVENTORY'`, a.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'refund.approved' AND payload->>'refundId' = $1`, refundID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.late_payment_refunded' AND payload->>'orderId' = $1`, o.id))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.paid' AND payload->>'orderId' = $1`, o.id))
		// the IPN retried: the attempt is final → DUPLICATE, still one refund
		out, err = e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Duplicate, out)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1`, a.id))
		e.healthy(t)
	})

	// GO-API-124 F4 (W5): an expired order paid late is not revived while its admission already has another live
	// order (orders_one_live_per_admission): one admission, one purchase. Refunded like a late payment without
	// inventory.
	t.Run("TestApplyLateAdmissionUsedRefund", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		jti := uuid.NewString()
		_, err := e.pool.Exec(bg, `UPDATE orders SET admission_jti = $2 WHERE id = $1`, o.id, jti)
		require.NoError(t, err)
		e.expire(t, o)
		o2 := e.newOrder(t, s, 1) // the same admission's next order, created after the first expired
		_, err = e.pool.Exec(bg, `UPDATE orders SET admission_jti = $2 WHERE id = $1`, o2.id, jti)
		require.NoError(t, err)
		out, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Refunded, out)
		require.Equal(t, "EXPIRED", e.orderStatus(t, o.id))
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, o2.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_incident WHERE attempt_id = $1 AND type = 'LATE_PAYMENT_NO_INVENTORY'
            AND details->>'reason' = 'ADMISSION_USED'`, a.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1 AND kind = 'LATE_PAYMENT'`, a.id))
		e.healthy(t)
	})

	// Review round 1, item 3: the "admission used" check of late() reads without a lock; a new order of the same
	// admission committing while the late payment runs makes the revive hit orders_one_live_per_admission (23505).
	// The late payment must then be refunded, not fail (and be retried forever).
	t.Run("TestApplyLateRacesANewOrderOfTheAdmission", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		jti := uuid.NewString()
		_, err := e.pool.Exec(bg, `UPDATE orders SET admission_jti = $2 WHERE id = $1`, o.id, jti)
		require.NoError(t, err)
		e.expire(t, o)
		o2 := e.newOrder(t, s, 1)
		// the new order takes the admission in a transaction that commits while the late payment runs
		tx, err := e.pool.Begin(bg)
		require.NoError(t, err)
		_, err = tx.Exec(bg, `UPDATE orders SET admission_jti = $2 WHERE id = $1`, o2.id, jti)
		require.NoError(t, err)
		type result struct {
			out ApplyOutcome
			err error
		}
		done := make(chan result, 1)
		go func() {
			out, err := e.svc.Apply(bg, success(a, SourceIPN))
			done <- result{out, err}
		}()
		time.Sleep(700 * time.Millisecond) // the revive now waits on the uncommitted index entry
		require.NoError(t, tx.Commit(bg))
		r := <-done
		require.NoError(t, r.err)
		require.Equal(t, Refunded, r.out)
		require.Equal(t, "EXPIRED", e.orderStatus(t, o.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE admission_jti = $1 AND status NOT IN ('EXPIRED', 'CANCELLED')`, jti))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_incident WHERE attempt_id = $1 AND type = 'LATE_PAYMENT_NO_INVENTORY'
            AND details->>'reason' = 'ADMISSION_USED'`, a.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1 AND kind = 'LATE_PAYMENT'`, a.id))
		e.healthy(t)
	})

	t.Run("TestApplyLateShowStartedRefund", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.expire(t, o)
		_, err := e.pool.Exec(bg, `UPDATE show SET starts_at = now() - interval '1 minute' WHERE id = $1`, s.ShowID)
		require.NoError(t, err)
		_, err = e.pool.Exec(bg, `UPDATE commerce.sale_show SET starts_at = now() - interval '1 minute' WHERE id = $1`, s.ShowID)
		require.NoError(t, err)
		out, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Refunded, out)
		require.Equal(t, "EXPIRED", e.orderStatus(t, o.id))
		require.Equal(t, 0, e.count(t, `SELECT sold_count FROM ticket_type WHERE id = $1`, s.TTID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1 AND kind = 'LATE_PAYMENT'`, a.id))
		e.healthy(t)
	})

	t.Run("TestApplyTwoAttemptsDuplicateRefund", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		// a second tab paid with another attempt (inserted as the gateway would know it)
		var b attemptRow
		b.ref, b.amount = "SECONDTABREF00000001", a.amount
		require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO payment_attempt (order_id, seq, provider, method, provider_ref, amount,
            pricing_snapshot, status, expires_at) SELECT order_id, 2, provider, method, $2, amount, pricing_snapshot, 'PENDING', expires_at
            FROM payment_attempt WHERE id = $1 RETURNING id::text`, a.id, b.ref).Scan(&b.id))
		out, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Applied, out)
		out, err = e.svc.Apply(bg, success(b, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Refunded, out)
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		require.Equal(t, a.id, e.str(t, `SELECT paid_attempt_id::text FROM orders WHERE id = $1`, o.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1 AND kind = 'DUPLICATE_PAYMENT'
            AND status = 'APPROVED'`, b.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_incident WHERE attempt_id = $1 AND type = 'DUPLICATE_PAYMENT'`, b.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.paid' AND payload->>'orderId' = $1`, o.id))
		require.Equal(t, 1, e.count(t, `SELECT sold_count FROM ticket_type WHERE id = $1`, s.TTID))
		e.healthy(t)
	})

	t.Run("TestCancelThenSuccessRefunds", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		r := e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/cancel", "", map[string]string{"Authorization": o.b.auth, "Idempotency-Key": "c1"})
		require.Equal(t, 200, r.Code, r.Body.String())
		out, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Refunded, out)
		require.Equal(t, "CANCELLED", e.orderStatus(t, o.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1 AND kind = 'LATE_PAYMENT'
            AND status = 'APPROVED'`, a.id))
		require.Equal(t, 0, e.count(t, `SELECT sold_count FROM ticket_type WHERE id = $1`, s.TTID))
		// the buyer's view lists it (the web result page says "đã hoàn tiền")
		g := e.do(http.MethodGet, "/v1/me/orders/"+o.id, "", map[string]string{"Authorization": o.b.auth})
		require.Equal(t, 200, g.Code, g.Body.String())
		require.Contains(t, g.Body.String(), `"refunds":[{"kind":"LATE_PAYMENT","status":"APPROVED"}]`)
		e.healthy(t)

		// cancel racing the IPN: either PAID (cancel → 409) or CANCELLED with a LATE_PAYMENT refund; never both,
		// never money without a ticket or a refund
		for i := 0; i < 10; i++ {
			o := e.newOrder(t, s, 1)
			a := e.attempt(t, o)
			var wg sync.WaitGroup
			var cancelCode int
			var out ApplyOutcome
			wg.Add(2)
			go func() {
				defer wg.Done()
				cancelCode = e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/cancel", "",
					map[string]string{"Authorization": o.b.auth, "Idempotency-Key": "c"}).Code
			}()
			go func() {
				defer wg.Done()
				var err error
				out, err = e.svc.Apply(bg, success(a, SourceIPN))
				require.NoError(t, err)
			}()
			wg.Wait()
			refunds := e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1 AND kind = 'LATE_PAYMENT'`, a.id)
			switch e.orderStatus(t, o.id) {
			case "PAID":
				require.Equal(t, Applied, out)
				require.Equal(t, 409, cancelCode)
				require.Zero(t, refunds)
			case "CANCELLED":
				require.Equal(t, Refunded, out)
				require.Equal(t, 200, cancelCode)
				require.Equal(t, 1, refunds)
			default:
				t.Fatalf("unexpected status %s", e.orderStatus(t, o.id))
			}
		}
		e.healthy(t)
	})

	t.Run("TestApplySaleCancelled", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 2)
		a := e.attempt(t, o)
		_, err := e.pool.Exec(bg, `UPDATE show SET status = 'CANCELLED' WHERE id = $1`, s.ShowID)
		require.NoError(t, err)
		_, err = e.pool.Exec(bg, `UPDATE commerce.sale_show SET status = 'CANCELLED' WHERE id = $1`, s.ShowID)
		require.NoError(t, err)
		out, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Refunded, out)
		require.Equal(t, "CANCELLED", e.orderStatus(t, o.id))
		require.Equal(t, "RELEASED", e.str(t, `SELECT status::text FROM hold WHERE id = $1`, o.hold))
		require.Equal(t, 0, e.count(t, `SELECT held_count + sold_count FROM ticket_type WHERE id = $1`, s.TTID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1 AND kind = 'SALE_CANCELLED'
            AND status = 'APPROVED'`, a.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM order_status_history WHERE order_id = $1 AND to_status = 'CANCELLED'
            AND reason = 'SALE_CANCELLED'`, o.id))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.paid' AND payload->>'orderId' = $1`, o.id))
		e.healthy(t)
	})

	t.Run("TestFiveFailuresCancel", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		// a gateway create error is not a payment failure: it never counts toward the 5
		_, err := e.pool.Exec(bg, `INSERT INTO payment_attempt (order_id, seq, provider, method, provider_ref, amount, pricing_snapshot,
            status, result_code, failed_at) VALUES ($1, 1, 'MOCK', 'MOCK', 'CREATEERRORREF000001', 500000, '{}', 'FAILED', 'CREATE_ERROR', now())`, o.id)
		require.NoError(t, err)
		for i := 1; i <= 5; i++ {
			a := e.attempt(t, o)
			out, err := e.svc.Apply(bg, VerifiedResult{Provider: MethodMock, ProviderRef: a.ref, Outcome: OutcomeFailed,
				Amount: a.amount, ResultCode: "FAILED", Source: SourceIPN})
			require.NoError(t, err)
			require.Equal(t, Failed, out)
			require.Equal(t, "FAILED", e.attemptRow(t, a.id).status)
			if i < 5 {
				require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, o.id), "after %d failures", i)
			}
			// a repeated failure for the same attempt changes nothing
			out, err = e.svc.Apply(bg, VerifiedResult{Provider: MethodMock, ProviderRef: a.ref, Outcome: OutcomeFailed, Source: SourceQuery})
			require.NoError(t, err)
			require.Equal(t, Duplicate, out)
		}
		require.Equal(t, "CANCELLED", e.orderStatus(t, o.id))
		require.Equal(t, "RELEASED", e.str(t, `SELECT status::text FROM hold WHERE id = $1`, o.hold))
		require.Equal(t, 0, e.count(t, `SELECT held_count FROM ticket_type WHERE id = $1`, s.TTID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.cancelled' AND payload->>'orderId' = $1`, o.id))
		e.healthy(t)
	})

	t.Run("TestBlockedCustomerIPNStillPaid", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		_, err := e.pool.Exec(bg, `UPDATE identity.customer SET status = 'locked' WHERE id = $1`, o.b.cid)
		require.NoError(t, err)
		e.blocked.Store(o.b.cid, true)
		// BuyerAuth refuses the buyer…
		r := e.pay(o, "blocked-pay", "MOCK")
		require.Equal(t, http.StatusForbidden, r.Code, r.Body.String())
		// …but the money of the attempt already created is real: its IPN still pays the order
		r = e.ipn(e.mock.SignForm(a.ref, OutcomeSuccess, a.amount, "TX-BLOCKED"))
		require.Equal(t, http.StatusOK, r.Code, r.Body.String())
		require.JSONEq(t, `{"result":"APPLIED"}`, r.Body.String())
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		e.healthy(t)
	})
}
