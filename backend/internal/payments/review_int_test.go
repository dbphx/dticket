//go:build int

package payments

// GO-API-127 review round 1: alert volume (one P1 per gateway, not per attempt), the no-capable-worker loop made
// visible, and extra coverage asked by the review.

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// syncBuf is a goroutine-safe log sink.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestPaymentRecoveryReview(t *testing.T) {
	e := startEnv(t)

	gatewayIncidents := func(t *testing.T, typ, status string) int {
		return e.count(t, `SELECT count(*) FROM payment_incident WHERE type = $1 AND status = $2 AND details->>'provider' = 'MOCK'`, typ, status)
	}

	// 1. one attempt's incident is a ticket (WARN alert=P3), not a page
	t.Run("TestUnconfirmedIsTicketLevel", func(t *testing.T) {
		var buf syncBuf
		svc := NewService(e.pool, slog.New(slog.NewJSONHandler(&buf, nil)), e.mock)
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.lostIPN(t, o, a, 31*time.Minute)
		_, err := svc.OpenUnconfirmed(bg)
		require.NoError(t, err)
		_, c := e.unconfirmed(t, a.id)
		require.Equal(t, 1, c)
		var line string
		for _, l := range strings.Split(buf.String(), "\n") {
			if strings.Contains(l, a.id) && strings.Contains(l, "payment unconfirmed") {
				line = l
			}
		}
		require.NotEmpty(t, line, buf.String())
		require.Contains(t, line, `"level":"WARN"`)
		require.Contains(t, line, `"alert":"P3"`)
	})

	// 1. a CREATED attempt never got a pay URL from the gateway: never an incident
	t.Run("TestUnconfirmedSkipsCreated", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.lostIPN(t, o, a, 31*time.Minute)
		_, err := e.pool.Exec(bg, `UPDATE payment_attempt SET status = 'CREATED' WHERE id = $1`, a.id)
		require.NoError(t, err)
		_, err = e.svc.OpenUnconfirmed(bg)
		require.NoError(t, err)
		_, c := e.unconfirmed(t, a.id)
		require.Equal(t, 0, c)
	})

	// 1. the page: one GATEWAY_API_DOWN per gateway after gatewayDownAfter failures in a row, closed by a success
	t.Run("TestGatewayAPIDownOncePerProvider", func(t *testing.T) {
		var buf syncBuf
		down := NewService(e.pool, slog.New(slog.NewJSONHandler(&buf, nil)), &queryDown{Mock: e.mock})
		s := seedShow(t, e.pool, 100)
		for i := 0; i < gatewayDownAfter+3; i++ {
			a := e.attempt(t, e.newOrder(t, s, 1))
			require.NoError(t, down.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+a.id+`","n":1}`)))
			if i+1 < gatewayDownAfter {
				require.Equal(t, 0, gatewayIncidents(t, "GATEWAY_API_DOWN", "OPEN"), "failure %d", i+1)
			}
		}
		require.Equal(t, 1, gatewayIncidents(t, "GATEWAY_API_DOWN", "OPEN"))
		require.Equal(t, 1, strings.Count(buf.String(), `"alert":"P1"`), buf.String())
		// another process's first success closes it (a process looks for an open one at most once a minute when it
		// has no failure of its own: a fresh service stands for a process that has not looked yet)
		a := e.attempt(t, e.newOrder(t, s, 1))
		require.NoError(t, NewService(e.pool, e.log, e.mock).HandleQuery(bg, json.RawMessage(`{"attemptId":"`+a.id+`","n":1}`)))
		require.Equal(t, 0, gatewayIncidents(t, "GATEWAY_API_DOWN", "OPEN"))
		require.Equal(t, 1, gatewayIncidents(t, "GATEWAY_API_DOWN", "RESOLVED"))
	})

	// 2. a refund no worker can do for 30 minutes: REFUND_STALLED once, reason names the gateway
	t.Run("TestRefundHandedBackTooLong", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		_, rid := e.cancelledPaid(t, s)
		noMock := NewService(e.pool, e.log, e.vnpay)
		payload := json.RawMessage(`{"refundId":"` + rid + `"}`)
		before := JobHandbacks.Get("MOCK.refund")
		requireRetryAt(t, noMock.HandleRefund(bg, payload), 2*time.Minute)
		require.Equal(t, before+1, JobHandbacks.Get("MOCK.refund"))
		stalled := func() int {
			return e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'REFUND_STALLED' AND details->>'refundId' = $1
                AND details->>'error' LIKE '%no worker has provider MOCK%'`, rid)
		}
		require.Equal(t, 0, stalled())
		_, err := e.pool.Exec(bg, `UPDATE refund SET handback_since = now() - interval '31 minutes' WHERE id = $1`, rid)
		require.NoError(t, err)
		requireRetryAt(t, noMock.HandleRefund(bg, payload), 2*time.Minute)
		requireRetryAt(t, noMock.HandleRefund(bg, payload), 2*time.Minute)
		require.Equal(t, 1, stalled())
		// a capable worker does it and clears the mark
		require.NoError(t, e.svc.HandleRefund(bg, payload))
		require.Equal(t, "SUCCEEDED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, rid))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM refund WHERE id = $1 AND handback_since IS NOT NULL`, rid))
	})

	// 2. queries no worker can do for 30 minutes: one GATEWAY_NO_WORKER per gateway, closed by a capable worker
	t.Run("TestQueryHandedBackTooLong", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		noMock := NewService(e.pool, e.log, e.vnpay)
		before := JobHandbacks.Get("MOCK.query")
		var ids []string
		for i := 0; i < 2; i++ {
			a := e.attempt(t, e.newOrder(t, s, 1))
			ids = append(ids, a.id)
			requireRetryAt(t, noMock.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+a.id+`","n":1}`)), 2*time.Minute)
		}
		require.Equal(t, before+2, JobHandbacks.Get("MOCK.query"))
		require.Equal(t, 0, gatewayIncidents(t, "GATEWAY_NO_WORKER", "OPEN"))
		_, err := e.pool.Exec(bg, `UPDATE payment_attempt SET handback_since = now() - interval '31 minutes' WHERE id = ANY($1::uuid[])`, ids)
		require.NoError(t, err)
		for _, id := range ids {
			requireRetryAt(t, noMock.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+id+`","n":1}`)), 2*time.Minute)
		}
		require.Equal(t, 1, gatewayIncidents(t, "GATEWAY_NO_WORKER", "OPEN"))
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+ids[0]+`","n":1}`)))
		require.Equal(t, 0, gatewayIncidents(t, "GATEWAY_NO_WORKER", "OPEN"))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM payment_attempt WHERE id = $1 AND handback_since IS NOT NULL`, ids[0]))
	})

	// review: a refund that crashed between its claim and the write of the answer (PROCESSING, one call claimed),
	// with the gateway query down: never called again, rescheduled
	t.Run("TestRefundCrashAfterClaimQueryDown", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		_, rid := e.cancelledPaid(t, s)
		_, err := e.pool.Exec(bg, `UPDATE refund SET status = 'PROCESSING', attempt_count = 1 WHERE id = $1`, rid)
		require.NoError(t, err)
		g := &switchGateway{Mock: NewMock(mockSecret, "https://shop.example")}
		g.down.Store(true)
		requireRetryAt(t, NewService(e.pool, e.log, g).HandleRefund(bg, json.RawMessage(`{"refundId":"`+rid+`"}`)), 2*time.Minute)
		require.Equal(t, int32(0), g.refunds.Load())
		require.Equal(t, int32(1), g.queries.Load())
		require.Equal(t, 1, e.count(t, `SELECT attempt_count FROM refund WHERE id = $1`, rid))
	})

	// review: four sweeps at once open exactly one incident and one outbox row
	t.Run("TestOpenUnconfirmedConcurrent", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.lostIPN(t, o, a, 31*time.Minute)
		var wg sync.WaitGroup
		errs := make(chan error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := NewService(e.pool, e.log, e.mock).OpenUnconfirmed(context.Background())
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		_, c := e.unconfirmed(t, a.id)
		require.Equal(t, 1, c)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'payment.incident_opened'
            AND payload->>'type' = 'PAYMENT_UNCONFIRMED' AND payload->>'orderId' = $1`, o.id))
	})

	// review: the incident also closes when the result comes by IPN, and by the reconciliation
	t.Run("TestUnconfirmedClosesByIPNAndReconciliation", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.lostIPN(t, o, a, 31*time.Minute)
		_, err := e.svc.OpenUnconfirmed(bg)
		require.NoError(t, err)
		r := e.ipn(e.mock.SignForm(a.ref, OutcomeSuccess, a.amount, "TX-IPN-LATE"))
		require.Equal(t, 200, r.Code, r.Body.String())
		st, _ := e.unconfirmed(t, a.id)
		require.Equal(t, "RESOLVED", st)
		require.Equal(t, "IPN", e.str(t, `SELECT details->'resolution'->>'source' FROM payment_incident
            WHERE type = 'PAYMENT_UNCONFIRMED' AND attempt_id = $1`, a.id))

		o2 := e.newOrder(t, s, 1)
		a2 := e.attempt(t, o2)
		e.lostIPN(t, o2, a2, 31*time.Minute)
		_, err = e.svc.OpenUnconfirmed(bg)
		require.NoError(t, err)
		e.mock.SetResult(VerifiedResult{ProviderRef: a2.ref, ProviderTxnID: "TX-RECON", Outcome: OutcomeSuccess, Amount: a2.amount})
		_, err = e.svc.reconcileAttempt(bg, a2.id)
		require.NoError(t, err)
		st, _ = e.unconfirmed(t, a2.id)
		require.Equal(t, "RESOLVED", st)
		require.Equal(t, "RECONCILIATION", e.str(t, `SELECT details->'resolution'->>'source' FROM payment_incident
            WHERE type = 'PAYMENT_UNCONFIRMED' AND attempt_id = $1`, a2.id))
		e.healthy(t)
	})
}
