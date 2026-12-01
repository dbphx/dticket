//go:build int

package payments

// Daily reconciliation (02 §4.5, 07 §7) and the execution of a sale-cancelled refund of a PAID order
// (07 §5.1: the orders cancel consumer creates it, the refund worker completes the order).

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"

	"github.com/dticket/backend/internal/inventory"
)

// vnClock is today at hh:mm in Asia/Ho_Chi_Minh.
func vnClock(hh, mm int) time.Time {
	n := time.Now().In(VN)
	return time.Date(n.Year(), n.Month(), n.Day(), hh, mm, 0, 0, VN)
}

func hasViolation(vs []inventory.Violation, check, ref string) bool {
	for _, v := range vs {
		if v.Invariant == check && v.Ref == ref {
			return true
		}
	}
	return false
}

func TestReconcile(t *testing.T) {
	e := startEnv(t)

	t.Run("TestReconcileAppliesStuckAttempt", func(t *testing.T) {
		s := seedShow(t, e.pool, 10)
		o := e.newOrder(t, s, 1)
		stuck := e.attempt(t, o) // PENDING / CREATED: the IPN never came, the query chain gave up
		// created yesterday (Vietnam): inside the D-1 / D-2 sweep
		yesterday := vnClock(12, 0).AddDate(0, 0, -1)
		_, err := e.pool.Exec(bg, `UPDATE payment_attempt SET created_at = $2 WHERE id = $1`, stuck.id, yesterday)
		require.NoError(t, err)
		e.mock.SetResult(success(stuck, SourceQuery)) // the gateway knows it was paid

		// a second order's attempt created today is not swept (today is not reconciled yet)
		o2 := e.newOrder(t, s, 1)
		today := e.attempt(t, o2)
		e.mock.SetResult(success(today, SourceQuery))

		// only within [03:00, 09:00): before and after, nothing runs
		for _, at := range []time.Time{vnClock(2, 59), vnClock(9, 0), vnClock(23, 30)} {
			ran, _, err := e.svc.ReconcileTick(bg, at)
			require.NoError(t, err)
			require.False(t, ran, at)
		}
		require.NotEqual(t, "SUCCEEDED", e.attemptRow(t, stuck.id).status)

		ran, rep, err := e.svc.ReconcileTick(bg, vnClock(8, 59))
		require.NoError(t, err)
		require.True(t, ran)
		require.Equal(t, vnClock(0, 0).AddDate(0, 0, -1).Format(time.DateOnly), rep.BusinessDate)
		require.Equal(t, 1, rep.Swept)
		require.Equal(t, 1, rep.Changed)
		require.Zero(t, rep.Errors)
		require.Empty(t, rep.Violations)

		require.Equal(t, "SUCCEEDED", e.attemptRow(t, stuck.id).status)
		require.Equal(t, "RECONCILIATION", e.str(t, `SELECT result_source FROM payment_attempt WHERE id = $1`, stuck.id))
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.paid' AND payload->>'orderId' = $1`, o.id))
		require.NotEqual(t, "SUCCEEDED", e.attemptRow(t, today.id).status)
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, o2.id))

		// once per day: the marker job row stops later ticks of the same day
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM job WHERE dedupe_key = $1 AND done_at IS NOT NULL`,
			"reconcile:"+vnClock(0, 0).Format(time.DateOnly)))
		ran, _, err = e.svc.ReconcileTick(bg, vnClock(4, 5))
		require.NoError(t, err)
		require.False(t, ran)
		e.healthy(t)
	})

	t.Run("TestSaleCancelledRefundCompletesOrder", func(t *testing.T) {
		s := seedShow(t, e.pool, 10)
		o := e.newOrder(t, s, 2)
		a := e.attempt(t, o)
		out, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Applied, out)
		require.Equal(t, 2, e.count(t, `SELECT sold_count FROM ticket_type WHERE id = $1`, s.TTID))

		// admin cancels the show; the orders.cancel_show job refunds the paid order
		e.cancelShow(t, s)
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		refundID := e.str(t, `SELECT id::text FROM refund WHERE order_id = $1 AND kind = 'SALE_CANCELLED'`, o.id)
		var payload []byte
		require.NoError(t, e.pool.QueryRow(bg, `SELECT payload FROM job WHERE dedupe_key = $1`, "refund:"+refundID).Scan(&payload))

		require.NoError(t, e.svc.HandleRefund(bg, json.RawMessage(payload)))
		require.Equal(t, "SUCCEEDED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, refundID))
		require.Equal(t, "REFUNDED", e.orderStatus(t, o.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE id = $1 AND refunded_amount = total_amount`, o.id))
		require.Equal(t, 2, e.count(t, `SELECT count(*) FROM order_item WHERE order_id = $1 AND status = 'REFUNDED'
            AND refunded_amount = unit_price`, o.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM order_status_history WHERE order_id = $1
            AND from_status = 'PAID' AND to_status = 'REFUNDED' AND reason = 'SALE_CANCELLED'`, o.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.refunded' AND payload->>'orderId' = $1`, o.id))
		// ticketing voids the tickets of the items this refund made REFUNDED, as SHOW_CANCELLED
		var refunded eventsv1.OrderRefunded
		var rawRefunded []byte
		require.NoError(t, e.pool.QueryRow(bg, `SELECT payload FROM outbox WHERE type = 'order.refunded' AND payload->>'orderId' = $1`, o.id).
			Scan(&rawRefunded))
		require.NoError(t, protojson.Unmarshal(rawRefunded, &refunded), string(rawRefunded))
		require.Equal(t, "SALE_CANCELLED", refunded.RefundKind)
		var itemIDs []string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT array_agg(id::text ORDER BY id) FROM order_item WHERE order_id = $1`, o.id).Scan(&itemIDs))
		require.ElementsMatch(t, itemIDs, refunded.OrderItemIds)
		// sold tickets leave the show without being restocked (it is cancelled)
		require.Equal(t, 0, e.count(t, `SELECT sold_count FROM ticket_type WHERE id = $1`, s.TTID))
		require.Equal(t, 8, e.count(t, `SELECT capacity FROM ticket_type WHERE id = $1`, s.TTID))
		e.healthy(t)

		// a second delivery, and a second completion of the same refund: nothing changes
		require.NoError(t, e.svc.HandleRefund(bg, json.RawMessage(payload)))
		r := refundRow{ID: refundID, OrderID: o.id, AttemptID: a.id, Kind: kindSaleCancelled, Amount: a.amount}
		require.NoError(t, e.svc.refundSucceeded(bg, r, RefundResult{Status: RefundSucceeded}))
		require.Equal(t, 8, e.count(t, `SELECT capacity FROM ticket_type WHERE id = $1`, s.TTID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'refund.completed' AND payload->>'refundId' = $1`, refundID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM order_status_history WHERE order_id = $1 AND to_status = 'REFUNDED'`, o.id))
		// the job again: no second refund
		e.runCancelJob(t, s)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE order_id = $1`, o.id))
		e.healthy(t)
	})

	// I-1: QUERY_SWEEP asks about EXPIRED attempts without a gateway result too (lost IPN after the hold expiry)
	t.Run("TestReconcileSweepsExpiredAttempt", func(t *testing.T) {
		s := seedShow(t, e.pool, 10)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.expireWithAttempt(t, o, a)
		_, err := e.pool.Exec(bg, `UPDATE payment_attempt SET created_at = $2 WHERE id = $1`, a.id, vnClock(12, 0).AddDate(0, 0, -1))
		require.NoError(t, err)
		e.mock.SetResult(success(a, SourceQuery))
		rep, err := e.svc.Reconcile(bg, time.Now())
		require.NoError(t, err)
		require.GreaterOrEqual(t, rep.Changed, 1)
		require.Equal(t, "SUCCEEDED", e.attemptRow(t, a.id).status)
		require.Equal(t, "RECONCILIATION", e.str(t, `SELECT result_source FROM payment_attempt WHERE id = $1`, a.id))
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		e.healthy(t)
	})

	// N-1: an EXPIRED attempt the gateway still answers "pending" after its expiry is exempt from R2 only when
	// that pending code means nothing was paid (not found / waiting for the buyer); a code meaning money is
	// debited or in flight (VNPay 07, MoMo 9000 / 7000, unknown) keeps being reported.
	t.Run("TestReconcileR2PendingCodes", func(t *testing.T) {
		const r2 = "R2 attempt not final > 72h"
		s := seedShow(t, e.pool, 10)
		type pend struct {
			provider Method
			code     string
			reported bool
		}
		cases := []pend{
			{MethodVNPay, "07", true}, {MethodVNPay, "91", false}, {MethodVNPay, "01", false},
			{MethodMoMo, "9000", true}, {MethodMoMo, "7000", true}, {MethodMoMo, "1000", false}, {MethodMoMo, "42", false},
			{MethodVNPay, "", true}, {MethodMoMo, "1234", true},
		}
		atts := make([]attemptRow, len(cases))
		ords := make([]order, len(cases))
		for i, c := range cases {
			o := e.newOrder(t, s, 1)
			a := e.attempt(t, o)
			e.expireWithAttempt(t, o, a)
			_, err := e.pool.Exec(bg, `UPDATE payment_attempt SET provider = $2::payment_provider, expires_at = now() - interval '72 hours',
                created_at = now() - interval '73 hours' WHERE id = $1`, a.id, string(c.provider))
			require.NoError(t, err)
			// the gateway answers after the attempt's expiry: pending, with its code
			out, err := e.svc.Apply(bg, VerifiedResult{Provider: c.provider, ProviderRef: a.ref, Outcome: OutcomePending,
				ResultCode: c.code, Source: SourceQuery})
			require.NoError(t, err)
			require.Equal(t, Duplicate, out)
			require.Equal(t, "EXPIRED", e.attemptRow(t, a.id).status)
			require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_attempt WHERE id = $1 AND result_source IS NULL
                AND last_queried_at > expires_at AND pending_code IS NOT DISTINCT FROM nullif($2, '')`, a.id, c.code))
			atts[i], ords[i] = a, o
		}
		rep, err := e.svc.Reconcile(bg, time.Now())
		require.NoError(t, err)
		for i, c := range cases {
			require.Equal(t, c.reported, hasViolation(rep.Violations, r2, atts[i].id), "%s %q: %v", c.provider, c.code, rep.Violations)
		}

		// the debited VNPay 07 attempt is paid after all: the success still takes the late path, and R2 stops
		a := atts[0]
		out, err := e.svc.Apply(bg, VerifiedResult{Provider: MethodVNPay, ProviderRef: a.ref, ProviderTxnID: "VNP-" + a.ref,
			Outcome: OutcomeSuccess, Amount: a.amount, ResultCode: "00", Source: SourceReconciliation})
		require.NoError(t, err)
		require.Equal(t, Late, out)
		require.Equal(t, "SUCCEEDED", e.attemptRow(t, a.id).status)
		require.Equal(t, "PAID", e.orderStatus(t, ords[0].id))
		rep, err = e.svc.Reconcile(bg, time.Now())
		require.NoError(t, err)
		require.False(t, hasViolation(rep.Violations, r2, a.id), "%v", rep.Violations)
		require.True(t, hasViolation(rep.Violations, r2, atts[3].id), "%v", rep.Violations)
		e.healthy(t)

		// settle the rest by hand so the R2 counts of the next subtest are its own
		ids := make([]string, len(atts))
		for i, a := range atts {
			ids[i] = a.id
		}
		_, err = e.pool.Exec(bg, `UPDATE payment_attempt SET result_source = 'QUERY' WHERE id = ANY($1::uuid[]) AND result_source IS NULL`, ids)
		require.NoError(t, err)
	})

	// last: it leaves violations behind on purpose
	t.Run("TestReconcileReportsM3", func(t *testing.T) {
		s := seedShow(t, e.pool, 10)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.expire(t, o)
		// money without ticket, written by hand: the attempt SUCCEEDED on an EXPIRED order, no refund
		_, err := e.pool.Exec(bg, `UPDATE payment_attempt SET status = 'SUCCEEDED', succeeded_at = now() WHERE id = $1`, a.id)
		require.NoError(t, err)
		// and a refund nobody finished for a day (R1)
		var stuck string
		require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO refund (order_id, payment_attempt_id, kind, status, amount, source, approved_at,
            updated_at) VALUES ($1, $2, 'DUPLICATE_PAYMENT', 'PROCESSING', $3, 'SYSTEM', now() - interval '2 days',
            now() - interval '25 hours') RETURNING id::text`, o.id, e.attempt(t, e.newOrder(t, s, 1)).id, a.amount).Scan(&stuck))

		// and an attempt nobody will ever query again (R2: CREATED / PENDING for more than 72 h)
		old := e.attempt(t, e.newOrder(t, s, 1))
		_, err = e.pool.Exec(bg, `UPDATE payment_attempt SET created_at = now() - interval '73 hours' WHERE id = $1`, old.id)
		require.NoError(t, err)

		// R2 also covers an EXPIRED attempt > 72 h whose gateway result was never obtained (every query failed) …
		lost := e.attempt(t, e.newOrder(t, s, 1))
		_, err = e.pool.Exec(bg, `UPDATE payment_attempt SET status = 'EXPIRED', expires_at = now() - interval '72 hours',
            created_at = now() - interval '73 hours' WHERE id = $1`, lost.id)
		require.NoError(t, err)
		// … but not one the gateway answered after its expiry with a never-paid pending code, nor one with a result
		answered := e.attempt(t, e.newOrder(t, s, 1))
		_, err = e.pool.Exec(bg, `UPDATE payment_attempt SET status = 'EXPIRED', expires_at = now() - interval '72 hours',
            created_at = now() - interval '73 hours', last_queried_at = now() - interval '71 hours', pending_code = 'PENDING'
            WHERE id = $1`, answered.id)
		require.NoError(t, err)
		failed := e.attempt(t, e.newOrder(t, s, 1))
		_, err = e.pool.Exec(bg, `UPDATE payment_attempt SET status = 'EXPIRED', expires_at = now() - interval '72 hours',
            created_at = now() - interval '73 hours', result_source = 'QUERY', result_code = '24' WHERE id = $1`, failed.id)
		require.NoError(t, err)

		m3, r1 := ReconcileViolations.Get("M3 money without ticket"), ReconcileViolations.Get("R1 refund stuck > 24h")
		r2 := ReconcileViolations.Get("R2 attempt not final > 72h")
		rep, err := e.svc.Reconcile(bg, time.Now())
		require.NoError(t, err)
		require.True(t, hasViolation(rep.Violations, "M3 money without ticket", a.id), "%v", rep.Violations)
		require.True(t, hasViolation(rep.Violations, "R1 refund stuck > 24h", stuck), "%v", rep.Violations)
		require.Equal(t, m3+1, ReconcileViolations.Get("M3 money without ticket"))
		require.Equal(t, r1+1, ReconcileViolations.Get("R1 refund stuck > 24h"))
		require.True(t, hasViolation(rep.Violations, "R2 attempt not final > 72h", old.id), "%v", rep.Violations)
		require.True(t, hasViolation(rep.Violations, "R2 attempt not final > 72h", lost.id), "%v", rep.Violations)
		require.False(t, hasViolation(rep.Violations, "R2 attempt not final > 72h", answered.id), "%v", rep.Violations)
		require.False(t, hasViolation(rep.Violations, "R2 attempt not final > 72h", failed.id), "%v", rep.Violations)
		require.Equal(t, r2+2, ReconcileViolations.Get("R2 attempt not final > 72h"))

		// the hourly inventory check sees only the inventory side (healthy here)
		v, err := e.svc.CheckInventory(bg)
		require.NoError(t, err)
		require.Empty(t, v)
		// an I2 drift is reported by it
		_, err = e.pool.Exec(bg, `UPDATE ticket_type SET held_count = held_count + 1 WHERE id = $1`, s.TTID)
		require.NoError(t, err)
		v, err = e.svc.CheckInventory(bg)
		require.NoError(t, err)
		require.True(t, hasViolation(v, "I2 held_count ≠ ACTIVE holds", s.TTID), "%v", v)
	})
}
