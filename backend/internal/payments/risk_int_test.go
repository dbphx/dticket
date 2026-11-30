//go:build int

package payments

// Checkout anti-bot on the payment side (07 §8.1): PAYMENT_FANOUT after Apply made an order PAID, and the
// per-customer rate limit of POST /v1/me/orders/{id}/payments.

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/ratelimit"
	"github.com/dticket/backend/internal/risk"
)

func TestPaymentFanoutFlag(t *testing.T) {
	e := startEnv(t)
	rs := risk.NewService(risk.Options{Pool: e.pool, Log: e.log})
	e.svc.Risk = rs
	s := seedShow(t, e.pool, 100)
	fp := "NCB/ATM/970419xxxxxx0042"
	var last order
	var all []order
	for i := 0; i < 4; i++ {
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		r := success(a, SourceIPN)
		r.PayerFingerprint = fp
		out, err := e.svc.Apply(bg, r)
		require.NoError(t, err)
		require.Equal(t, Applied, out)
		// a duplicate result is not a new payment: no second evaluation
		out, err = e.svc.Apply(bg, r)
		require.NoError(t, err)
		require.Equal(t, Duplicate, out)
		last = o
		all = append(all, o)
		rs.Wait()
	}
	// every customer who paid with the fingerprint is flagged, each with their own paid order
	require.Equal(t, 4, e.count(t, `SELECT count(*) FROM risk_flag WHERE rule = 'PAYMENT_FANOUT'`))
	for _, o := range all {
		require.Equal(t, o.id, e.str(t, `SELECT order_id::text FROM risk_flag WHERE rule = 'PAYMENT_FANOUT' AND customer_id = $1`, o.b.cid))
	}
	// the paid order is untouched
	require.Equal(t, "PAID", e.orderStatus(t, last.id))
}

func TestPaymentCreateRateLimited(t *testing.T) {
	e := startEnv(t)
	tun := guard.DefaultTuning()
	tun.RedisTimeout = 2 * time.Second
	g := guard.New(guard.Deps{Redis: e.rdb, Pool: e.pool, QueueSource: guard.QueueSourceWRPG, // the order path's tests seed the waiting room's tables; the projection source is internal/guard's (both sources)
		JwksURL: e.queue.url, ApiTaskCount: 1, Tuning: &tun, Log: e.log})
	auth := api.NewRemoteBuyerAuth(e.identity.url, "mock-identity", "dticket", e.log)
	e.h = api.NewServer(api.Deps{Orders: orders.New(e.osvc, auth, g),
		Payments: New(e.svc, auth).WithRateLimit(ratelimit.New(e.rdb, e.log))})
	s := seedShow(t, e.pool, 100)
	o := e.newOrder(t, s, 1)
	codes := map[int]int{}
	for i := 0; i < 11; i++ {
		r := e.pay(o, "pay-"+uuid.NewString(), "NOPE")
		codes[r.Code]++
		if r.Code == http.StatusTooManyRequests {
			require.NotEmpty(t, r.Header().Get("Retry-After"))
		}
	}
	require.Equal(t, 1, codes[http.StatusTooManyRequests], "%v", codes)
	require.Equal(t, 10, codes[http.StatusUnprocessableEntity]+codes[http.StatusBadRequest], "%v", codes)
}
