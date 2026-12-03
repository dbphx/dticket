//go:build int

package payments

// GO-API-127: payment recovery after the VNPay sandbox test (docs/superpowers/reports/2026-12-03-vnpay-sandbox.md).
//   P4 (B5): a worker whose process lacks the attempt's gateway leaves the job to a capable worker.

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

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

func TestPaymentRecovery(t *testing.T) {
	e := startEnv(t)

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
