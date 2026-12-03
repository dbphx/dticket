//go:build int

package payments

// GO-API-127: payment recovery after the VNPay sandbox test (docs/superpowers/reports/2026-12-03-vnpay-sandbox.md).
//   P1 (B2): a lost IPN while the gateway API is down — the payment.query chain keeps its schedule, a
//            PAYMENT_UNCONFIRMED incident opens once per attempt, and a late result closes it.
//   P3 (B4): a refund whose gateway query fails backs off and keeps retrying (REFUND_STALLED after a while),
//            never calling the refund again without a query proving the first call did not happen.
//   P4 (B5): a worker whose process lacks the attempt's gateway leaves the job to a capable worker.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/jobs"
)

func requireRetryAt(t *testing.T, err error, within time.Duration) jobs.ErrRetryAt {
	t.Helper()
	var r jobs.ErrRetryAt
	require.True(t, errors.As(err, &r), "want jobs.ErrRetryAt, got %v", err)
	require.WithinDuration(t, time.Now(), r.At, within)
	require.True(t, r.At.After(time.Now()))
	return r
}

// cancelledPaid: a MOCK attempt paid after its order was cancelled; Apply creates an APPROVED LATE_PAYMENT
// refund. Returns the attempt and the refund id.
func (e *env) cancelledPaid(t *testing.T, s seededShow) (attemptRow, string) {
	t.Helper()
	o := e.newOrder(t, s, 1)
	a := e.attempt(t, o)
	c := e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/cancel", "", map[string]string{"Authorization": o.b.auth, "Idempotency-Key": "c"})
	require.Equal(t, 200, c.Code)
	out, err := e.svc.Apply(bg, success(a, SourceIPN))
	require.NoError(t, err)
	require.Equal(t, Refunded, out)
	var rid string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text FROM refund WHERE payment_attempt_id = $1`, a.id).Scan(&rid))
	return a, rid
}

// queryDown: the gateway's query API answers an unsigned error (the VNPay sandbox today, report B1).
type queryDown struct{ *Mock }

func (q *queryDown) Query(context.Context, Attempt) (VerifiedResult, error) {
	return VerifiedResult{}, &GatewayError{Provider: MethodMock, Op: "query", Code: "99", Message: "Unexpected error"}
}

// queryJobAt is the run_at of the n-th payment.query job of attempt id, as an offset from the attempt's creation.
func (e *env) queryJobAt(t *testing.T, id string, n int) (time.Duration, bool) {
	t.Helper()
	var secs float64
	err := e.pool.QueryRow(bg, `SELECT extract(epoch FROM j.run_at - a.created_at)::float8 FROM job j, payment_attempt a
      WHERE j.dedupe_key = $1 AND a.id = $2`, id+":"+strconv.Itoa(n), id).Scan(&secs)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false
	}
	require.NoError(t, err)
	return time.Duration(secs * float64(time.Second)).Round(time.Second), true
}

// lostIPN: o's attempt a was paid at the gateway, its IPN lost and every query failed; its hold expired ago.
func (e *env) lostIPN(t *testing.T, o order, a attemptRow, ago time.Duration) {
	t.Helper()
	e.expireWithAttempt(t, o, a)
	_, err := e.pool.Exec(bg, `UPDATE payment_attempt SET expires_at = now() - make_interval(secs => $2),
        pending_code = NULL, last_queried_at = NULL WHERE id = $1`, a.id, ago.Seconds())
	require.NoError(t, err)
}

func (e *env) unconfirmed(t *testing.T, attemptID string) (status string, n int) {
	t.Helper()
	n = e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'PAYMENT_UNCONFIRMED' AND attempt_id = $1`, attemptID)
	if n > 0 {
		status = e.str(t, `SELECT status FROM payment_incident WHERE type = 'PAYMENT_UNCONFIRMED' AND attempt_id = $1`, attemptID)
	}
	return status, n
}

// switchGateway: refund and refund query fail (unsigned 99) while down; counts the calls.
type switchGateway struct {
	*Mock
	down             atomic.Bool
	refunds, queries atomic.Int32
}

func (g *switchGateway) Refund(ctx context.Context, rq RefundReq) (RefundResult, error) {
	g.refunds.Add(1)
	if g.down.Load() {
		return RefundResult{}, &GatewayError{Provider: MethodMock, Op: "refund", Code: "99", Message: "Unexpected error"}
	}
	return g.Mock.Refund(ctx, rq)
}

func (g *switchGateway) QueryRefund(ctx context.Context, rq RefundReq) (RefundResult, error) {
	g.queries.Add(1)
	if g.down.Load() {
		return RefundResult{}, &GatewayError{Provider: MethodMock, Op: "query", Code: "99", Message: "Unexpected error"}
	}
	return g.Mock.QueryRefund(ctx, rq)
}

func TestPaymentRecovery(t *testing.T) {
	e := startEnv(t)

	t.Run("TestRefundBacksOffWhileGatewayDown", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		_, rid := e.cancelledPaid(t, s)
		g := &switchGateway{Mock: NewMock(mockSecret, "https://shop.example")}
		g.down.Store(true)
		svc := NewService(e.pool, e.log, g)
		payload := json.RawMessage(`{"refundId":"` + rid + `"}`)
		stalled := func() int {
			return e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'REFUND_STALLED' AND details->>'refundId' = $1`, rid)
		}
		// bounded exponential back-off: 1, 2, 4, 8, 16, 32 minutes, then every hour
		wait := []time.Duration{1, 2, 4, 8, 16, 32, 60, 60, 60}
		var firstUpdate time.Time
		for i, w := range wait {
			if i == 1 {
				require.NoError(t, e.pool.QueryRow(bg, `SELECT updated_at FROM refund WHERE id = $1`, rid).Scan(&firstUpdate))
			}
			r := requireRetryAt(t, svc.HandleRefund(bg, payload), w*time.Minute+5*time.Second)
			require.Greater(t, time.Until(r.At), w*time.Minute-5*time.Second, "run %d", i+1)
			require.Equal(t, "FAILED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, rid), "run %d: still retryable", i+1)
			if i+1 < refundStalledAfter {
				require.Equal(t, 0, stalled(), "run %d", i+1)
			}
		}
		// visible after refundStalledAfter failures in a row, once, while the retries go on
		require.Equal(t, 1, stalled())
		// the refund was called once; every later run stopped at the query (never return money twice)
		require.Equal(t, int32(1), g.refunds.Load())
		require.Equal(t, int32(len(wait)-1), g.queries.Load())
		require.Equal(t, 1, e.count(t, `SELECT attempt_count FROM refund WHERE id = $1`, rid))
		require.Equal(t, len(wait), e.count(t, `SELECT gateway_errors FROM refund WHERE id = $1`, rid))
		require.Contains(t, e.str(t, `SELECT failure_reason FROM refund WHERE id = $1`, rid), "gateway error 99")
		// a failed retry is not progress: updated_at stays, so R1 (refund unchanged > 24 h) still sees it
		var lastUpdate time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT updated_at FROM refund WHERE id = $1`, rid).Scan(&lastUpdate))
		require.True(t, lastUpdate.Equal(firstUpdate), "updated_at moved: %v → %v", firstUpdate, lastUpdate)

		// the gateway is back: the query proves the first call did not happen, the refund is called again
		g.down.Store(false)
		require.NoError(t, svc.HandleRefund(bg, payload))
		require.Equal(t, "SUCCEEDED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, rid))
		require.Equal(t, int32(2), g.refunds.Load())
		require.Equal(t, 0, e.count(t, `SELECT gateway_errors FROM refund WHERE id = $1`, rid))
	})

	t.Run("TestQueryChainSurvivesGatewayErrors", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		down := NewService(e.pool, e.log, &queryDown{Mock: e.mock})
		// every step of the schedule fails at the gateway: none is lost, the next one is always queued
		want := []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}
		for h := 2; h <= 24; h++ {
			want = append(want, time.Duration(h)*time.Hour)
		}
		for n := 1; n <= len(want); n++ {
			at, ok := e.queryJobAt(t, a.id, n)
			require.True(t, ok, "query %d queued", n)
			if n <= queryTailFrom {
				require.Equal(t, want[n-1], at, "query %d", n)
			} else { // the hourly tail is spread over up to queryTailJitter so a gateway outage does not end in one burst
				require.GreaterOrEqual(t, at, want[n-1], "query %d", n)
				require.Less(t, at, want[n-1]+queryTailJitter, "query %d", n)
			}
			require.NoError(t, down.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+a.id+`","n":`+strconv.Itoa(n)+`}`)), "query %d", n)
		}
		// after +24 h the daily reconciliation (D-1 / D-2 sweep) takes over
		_, ok := e.queryJobAt(t, a.id, len(want)+1)
		require.False(t, ok)
		require.Equal(t, 0, e.count(t, `SELECT query_count FROM payment_attempt WHERE id = $1`, a.id), "a failed query is not an answer")
	})

	t.Run("TestQueryTailStopsOnNotPaid", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		// up to +60 m a pending answer chains the next query, as before
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+a.id+`","n":3}`)))
		_, ok := e.queryJobAt(t, a.id, 4)
		require.True(t, ok)
		// past +60 m, an expired attempt the gateway answered "nothing paid" for needs no hourly tail
		e.expireWithAttempt(t, o, a)
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+a.id+`","n":4}`)))
		_, ok = e.queryJobAt(t, a.id, 5)
		require.False(t, ok)
	})

	t.Run("TestLostIPNOpensIncidentOnce", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.lostIPN(t, o, a, 31*time.Minute)
		// expired 10 minutes ago: still within the query schedule, no incident yet
		o2 := e.newOrder(t, s, 1)
		a2 := e.attempt(t, o2)
		e.lostIPN(t, o2, a2, 10*time.Minute)
		// expired 31 minutes ago but the gateway answered "nothing paid" after the expiry: settled
		o3 := e.newOrder(t, s, 1)
		a3 := e.attempt(t, o3)
		e.expireWithAttempt(t, o3, a3)
		_, err := e.pool.Exec(bg, `UPDATE payment_attempt SET expires_at = now() - interval '31 minutes',
            last_queried_at = now(), pending_code = 'PENDING' WHERE id = $1`, a3.id)
		require.NoError(t, err)

		before := PaymentUnconfirmed.Get("MOCK")
		n, err := e.svc.OpenUnconfirmed(bg)
		require.NoError(t, err)
		require.GreaterOrEqual(t, n, 1)
		st, c := e.unconfirmed(t, a.id)
		require.Equal(t, 1, c)
		require.Equal(t, "OPEN", st)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'PAYMENT_UNCONFIRMED' AND attempt_id = $1
            AND order_id = $2 AND details->>'provider' = 'MOCK' AND details->>'providerRef' = $3`, a.id, o.id, a.ref))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'payment.incident_opened'
            AND payload->>'type' = 'PAYMENT_UNCONFIRMED' AND payload->>'orderId' = $1`, o.id))
		require.Greater(t, PaymentUnconfirmed.Get("MOCK"), before)
		_, c = e.unconfirmed(t, a2.id)
		require.Equal(t, 0, c)
		_, c = e.unconfirmed(t, a3.id)
		require.Equal(t, 0, c)

		// exactly once per attempt
		_, err = e.svc.OpenUnconfirmed(bg)
		require.NoError(t, err)
		_, c = e.unconfirmed(t, a.id)
		require.Equal(t, 1, c)

		// the threshold is configurable
		short := NewService(e.pool, e.log, e.mock)
		short.UnconfirmedAfter = 5 * time.Minute
		_, err = short.OpenUnconfirmed(bg)
		require.NoError(t, err)
		_, c = e.unconfirmed(t, a2.id)
		require.Equal(t, 1, c)
	})

	t.Run("TestLateResultClosesIncident", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		// the money is found by a late query: the order is paid late, the incident closed and linked
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.lostIPN(t, o, a, 31*time.Minute)
		_, err := e.svc.OpenUnconfirmed(bg)
		require.NoError(t, err)
		e.mock.SetResult(VerifiedResult{ProviderRef: a.ref, ProviderTxnID: "TX-FOUND", Outcome: OutcomeSuccess, Amount: a.amount})
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+a.id+`","n":5}`)))
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		st, _ := e.unconfirmed(t, a.id)
		require.Equal(t, "RESOLVED", st)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'PAYMENT_UNCONFIRMED' AND attempt_id = $1
            AND resolved_at IS NOT NULL AND details->'resolution'->>'applyOutcome' = 'LATE'
            AND details->'resolution'->>'source' = 'QUERY'`, a.id))

		// the gateway finally answers "nothing paid": the incident was a false alarm, closed as such
		o2 := e.newOrder(t, s, 1)
		a2 := e.attempt(t, o2)
		e.lostIPN(t, o2, a2, 31*time.Minute)
		_, err = e.svc.OpenUnconfirmed(bg)
		require.NoError(t, err)
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+a2.id+`","n":5}`)))
		st, _ = e.unconfirmed(t, a2.id)
		require.Equal(t, "RESOLVED", st)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'PAYMENT_UNCONFIRMED' AND attempt_id = $1
            AND details->'resolution'->>'result' = 'NOT_PAID'`, a2.id))
		e.healthy(t)
	})

	t.Run("TestWorkerWithoutGatewayLeavesRefund", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		_, rid := e.cancelledPaid(t, s)
		noMock := NewService(e.pool, e.log, e.vnpay) // e.g. the dev-hpa k8s commerce: no MOCK (or no VNPAY) here
		requireRetryAt(t, noMock.HandleRefund(bg, json.RawMessage(`{"refundId":"`+rid+`"}`)), 2*time.Minute)
		require.Equal(t, "APPROVED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, rid))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM payment_incident WHERE details->>'refundId' = $1`, rid))
		// a capable worker then does it
		require.NoError(t, e.svc.HandleRefund(bg, json.RawMessage(`{"refundId":"`+rid+`"}`)))
		require.Equal(t, "SUCCEEDED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, rid))
	})

	t.Run("TestRefundOfUnknownProviderIsManual", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		a, rid := e.cancelledPaid(t, s)
		// a provider value no build of this code has an adapter for: no worker will ever do it
		_, err := e.pool.Exec(bg, `UPDATE payment_attempt SET provider = 'ZALOPAY' WHERE id = $1`, a.id)
		require.NoError(t, err)
		require.NoError(t, e.svc.HandleRefund(bg, json.RawMessage(`{"refundId":"`+rid+`"}`)))
		require.Equal(t, "MANUAL_REQUIRED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, rid))
	})

	t.Run("TestWorkerWithoutGatewayLeavesQuery", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.mock.SetResult(VerifiedResult{ProviderRef: a.ref, ProviderTxnID: "TX-P4", Outcome: OutcomeSuccess})
		noMock := NewService(e.pool, e.log, e.vnpay)
		payload := json.RawMessage(e.str(t, `SELECT payload::text FROM job WHERE dedupe_key = $1`, a.id+":1"))
		requireRetryAt(t, noMock.HandleQuery(bg, payload), 2*time.Minute)
		require.Equal(t, 0, e.count(t, `SELECT query_count FROM payment_attempt WHERE id = $1`, a.id))
		require.NoError(t, e.svc.HandleQuery(bg, payload))
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
	})
}
