//go:build int

package payments

// GO-API-127 review round 1: alert volume (one P1 per gateway, not per attempt), the no-capable-worker loop made
// visible, and extra coverage asked by the review.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

	// review 2 (b): an attempt without a pay URL never reached the buyer: no ticket; one with a pay URL: one ticket
	t.Run("TestUnconfirmedNeedsPayURL", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.lostIPN(t, o, a, 31*time.Minute)
		_, err := e.pool.Exec(bg, `UPDATE payment_attempt SET pay_url = NULL WHERE id = $1`, a.id)
		require.NoError(t, err)
		o2 := e.newOrder(t, s, 1)
		a2 := e.attempt(t, o2)
		e.lostIPN(t, o2, a2, 31*time.Minute)
		_, err = e.svc.OpenUnconfirmed(bg)
		require.NoError(t, err)
		_, c := e.unconfirmed(t, a.id)
		require.Equal(t, 0, c, "no pay URL")
		_, c = e.unconfirmed(t, a2.id)
		require.Equal(t, 1, c, "with a pay URL")
	})

	// review 2 (a): GATEWAY_API_DOWN is decided from the failures and successes of every pod (shared in Postgres)
	apiDown := func(t *testing.T, status string) int { return gatewayIncidents(t, "GATEWAY_API_DOWN", status) }
	resetHealth := func(t *testing.T) {
		_, err := e.pool.Exec(bg, `DELETE FROM payment_gateway_health WHERE provider = 'MOCK'`)
		require.NoError(t, err)
		_, err = e.pool.Exec(bg, `UPDATE payment_incident SET status = 'RESOLVED', resolved_at = now()
            WHERE type = 'GATEWAY_API_DOWN' AND status = 'OPEN'`)
		require.NoError(t, err)
	}
	pod := func() *Service { return NewService(e.pool, e.log, &queryDown{Mock: e.mock}) }
	failQuery := func(t *testing.T, svc *Service, s seededShow) {
		a := e.attempt(t, e.newOrder(t, s, 1))
		require.NoError(t, svc.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+a.id+`","n":1}`)))
	}
	okQuery := func(t *testing.T, svc *Service, s seededShow) {
		a := e.attempt(t, e.newOrder(t, s, 1))
		require.NoError(t, svc.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+a.id+`","n":1}`)))
	}

	t.Run("TestGatewayAPIDownAcrossPods", func(t *testing.T) {
		resetHealth(t)
		s := seedShow(t, e.pool, 100)
		before := e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'GATEWAY_API_DOWN'`)
		// 5 failures spread over 3 pods (2, 2, 1): no pod alone reaches 5, together they do
		p1, p2, p3 := pod(), pod(), pod()
		failQuery(t, p1, s)
		failQuery(t, p2, s)
		failQuery(t, p3, s)
		failQuery(t, p1, s)
		require.Equal(t, 0, apiDown(t, "OPEN"), "4 failures")
		failQuery(t, p2, s)
		require.Equal(t, 1, apiDown(t, "OPEN"), "5 failures over 3 pods")
		failQuery(t, p3, s)
		require.Equal(t, before+1, e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'GATEWAY_API_DOWN'`), "opened once")

		// one pod succeeds while the others still fail: stays open (no flapping, no second row)
		okQuery(t, NewService(e.pool, e.log, e.mock), s)
		require.NoError(t, NewService(e.pool, e.log, e.mock).GatewayTick(bg))
		require.Equal(t, 1, apiDown(t, "OPEN"))
		failQuery(t, p1, s)
		require.Equal(t, before+1, e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'GATEWAY_API_DOWN'`))

		// 5 quiet minutes (no failure, at least one success): closes, once
		_, err := e.pool.Exec(bg, `UPDATE payment_gateway_health SET bucket = bucket - interval '10 minutes' WHERE provider = 'MOCK'`)
		require.NoError(t, err)
		require.NoError(t, NewService(e.pool, e.log, e.mock).GatewayTick(bg))
		require.Equal(t, 1, apiDown(t, "OPEN"), "no success in the last 5 minutes yet")
		okQuery(t, NewService(e.pool, e.log, e.mock), s)
		require.NoError(t, NewService(e.pool, e.log, e.mock).GatewayTick(bg))
		require.Equal(t, 0, apiDown(t, "OPEN"))
		require.NoError(t, NewService(e.pool, e.log, e.mock).GatewayTick(bg))
		require.Equal(t, before+1, e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'GATEWAY_API_DOWN'`))
	})

	t.Run("TestGatewayAPIDownConcurrentOpeners", func(t *testing.T) {
		resetHealth(t)
		s := seedShow(t, e.pool, 100)
		before := e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'GATEWAY_API_DOWN'`)
		var ids []string
		for i := 0; i < 12; i++ {
			ids = append(ids, e.attempt(t, e.newOrder(t, s, 1)).id)
		}
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				svc := pod()
				for _, id := range ids[g*3 : g*3+3] {
					_ = svc.HandleQuery(context.Background(), json.RawMessage(`{"attemptId":"`+id+`","n":1}`))
				}
			}(g)
		}
		wg.Wait()
		require.Equal(t, before+1, e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'GATEWAY_API_DOWN'`))
		resetHealth(t)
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
		require.Equal(t, 1, gatewayIncidents(t, "GATEWAY_NO_WORKER", "OPEN"), "the refund path pages too")
		// a capable worker does it and clears the mark
		require.NoError(t, e.svc.HandleRefund(bg, payload))
		require.Equal(t, "SUCCEEDED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, rid))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM refund WHERE id = $1 AND handback_since IS NOT NULL`, rid))
		require.NoError(t, e.svc.GatewayTick(bg))
		require.Equal(t, 0, gatewayIncidents(t, "GATEWAY_NO_WORKER", "OPEN"), "nothing of MOCK is handed back any more")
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
		// a capable worker takes the first one: its mark goes, but the second is still handed back: stays open
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+ids[0]+`","n":1}`)))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM payment_attempt WHERE id = $1 AND handback_since IS NOT NULL`, ids[0]))
		require.NoError(t, e.svc.GatewayTick(bg))
		require.Equal(t, 1, gatewayIncidents(t, "GATEWAY_NO_WORKER", "OPEN"))
		// review 2 (c): the second gets its result by IPN, not by a query job: its mark goes too, and the
		// periodic check closes the incident
		a1 := e.attemptRow(t, ids[1])
		r := e.ipn(e.mock.SignForm(a1.ref, OutcomeSuccess, a1.amount, "TX-NOWORKER"))
		require.Equal(t, 200, r.Code, r.Body.String())
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM payment_attempt WHERE id = $1 AND handback_since IS NOT NULL`, ids[1]))
		require.NoError(t, e.svc.GatewayTick(bg))
		require.Equal(t, 0, gatewayIncidents(t, "GATEWAY_NO_WORKER", "OPEN"))
	})

	// review 2 (c): two workers racing cannot insert REFUND_STALLED twice for one refund
	t.Run("TestRefundStalledUnique", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		a, rid := e.cancelledPaid(t, s)
		ins := `INSERT INTO payment_incident (order_id, attempt_id, type, details)
          SELECT order_id, id, 'REFUND_STALLED', jsonb_build_object('refundId', $2::text) FROM payment_attempt WHERE id = $1`
		_, err := e.pool.Exec(bg, ins, a.id, rid)
		require.NoError(t, err)
		_, err = e.pool.Exec(bg, ins, a.id, rid)
		require.Error(t, err, "a second OPEN REFUND_STALLED for the same refund")
		// and the code path is safe under a race
		var wg sync.WaitGroup
		_, rid2 := e.cancelledPaid(t, s)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				e.svc.refundStalled(context.Background(), rid2, errors.New("race"), false)
			}()
		}
		wg.Wait()
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'REFUND_STALLED' AND details->>'refundId' = $1`, rid2))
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
