//go:build int

package orders

// Hold expiry (07 §6): the hold.expire job, OnHoldExpiring and the sweeper.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/jobs"
)

// newOrder creates a GA order of qty on s for a new buyer and returns (buyer, orderId, holdId).
func (e *env) newOrder(t *testing.T, s seededShow, qty int) (buyerT, string, string) {
	t.Helper()
	b := e.buyer(t)
	r := e.create(b, "k", gaBody(s, qty))
	require.Equal(t, 201, r.Code, r.Body.String())
	id := viewOf(t, r).OrderID
	var hold string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT hold_id::text FROM orders WHERE id = $1`, id).Scan(&hold))
	return b, id, hold
}

// expireNow moves the hold (and the order's copy) ago into the past.
func (e *env) expireNow(t *testing.T, holdID string, ago time.Duration) {
	t.Helper()
	_, err := e.pool.Exec(bg, `UPDATE hold SET expires_at = now() - make_interval(secs => $2) WHERE id = $1`, holdID, ago.Seconds())
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `UPDATE orders SET expires_at = h.expires_at FROM hold h WHERE h.id = $1 AND orders.hold_id = h.id`, holdID)
	require.NoError(t, err)
}

func (e *env) jobPayload(t *testing.T, holdID string) json.RawMessage {
	t.Helper()
	var p []byte
	require.NoError(t, e.pool.QueryRow(bg, `SELECT payload FROM job WHERE dedupe_key = $1`, "hold:"+holdID).Scan(&p))
	return p
}

func (e *env) orderStatus(t *testing.T, id string) string {
	t.Helper()
	var s string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT status::text FROM orders WHERE id = $1`, id).Scan(&s))
	return s
}

func (e *env) holdStatus(t *testing.T, id string) string {
	t.Helper()
	var s string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT status::text FROM hold WHERE id = $1`, id).Scan(&s))
	return s
}

type fakeQuerier struct {
	calls atomic.Int32
	fn    func(ctx context.Context, orderID string) error
}

func (f *fakeQuerier) QueryPending(ctx context.Context, orderID string) error {
	f.calls.Add(1)
	if f.fn != nil {
		return f.fn(ctx, orderID)
	}
	return nil
}

func (e *env) insertAttempt(t *testing.T, orderID, status string, expiresIn time.Duration) string {
	t.Helper()
	id := AttemptID(orderID, "pay-"+status)
	_, err := e.pool.Exec(bg, `INSERT INTO payment_attempt (id, order_id, seq, provider, method, provider_ref, amount,
        pricing_snapshot, status, expires_at)
      VALUES ($1, $2, (SELECT count(*) + 1 FROM payment_attempt WHERE order_id = $2), 'VNPAY', 'VNPAY_QR', $3, 500000,
        '{}', $4::attempt_status, now() + make_interval(secs => $5))`, id, orderID, ProviderRef(id), status, expiresIn.Seconds())
	require.NoError(t, err)
	return id
}

func TestExpire(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	e.seedCfg(t, cfgOpts{state: "OFF"})
	ctx := context.Background()

	t.Run("TestHoldExpireJob", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		b, id, hold := e.newOrder(t, s, 2)
		p := e.jobPayload(t, hold)

		// not due yet: the job asks to run again at expires_at + 2 s, nothing changes
		err := e.svc.HandleHoldExpire(ctx, p)
		var retry jobs.ErrRetryAt
		require.True(t, errors.As(err, &retry), "%v", err)
		var exp time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT expires_at FROM hold WHERE id = $1`, hold).Scan(&exp))
		require.WithinDuration(t, exp.Add(2*time.Second), retry.At, time.Millisecond)
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, id))

		// OnHoldExpiring itself re-checks under the order lock: not due → retry at expires_at + 2 s
		_, err = e.svc.OnHoldExpiring(ctx, hold)
		require.True(t, errors.As(err, &retry), "%v", err)
		require.WithinDuration(t, exp.Add(2*time.Second), retry.At, time.Millisecond)
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, id))

		e.expireNow(t, hold, time.Second)
		require.NoError(t, e.svc.HandleHoldExpire(ctx, p))
		require.Equal(t, "EXPIRED", e.orderStatus(t, id))
		require.Equal(t, "EXPIRED", e.holdStatus(t, hold))
		require.Equal(t, 0, e.held(t, s.TTID))
		require.Equal(t, 0, e.count(t, `SELECT held_qty FROM customer_show_quota WHERE customer_id = $1`, b.cid))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.expired' AND payload->>'orderId' = $1
            AND payload->>'customerId' = $2 AND payload->>'showId' = $3`, id, b.cid, s.ShowID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM order_status_history WHERE order_id = $1
            AND from_status = 'PENDING_PAYMENT' AND to_status = 'EXPIRED' AND reason = 'HOLD_EXPIRED'`, id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE id = $1 AND expired_at IS NOT NULL`, id))

		// at least once: a second delivery is a no-op
		require.NoError(t, e.svc.HandleHoldExpire(ctx, p))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.expired' AND payload->>'orderId' = $1`, id))
		res, err := e.svc.OnHoldExpiring(ctx, hold)
		require.NoError(t, err)
		require.Equal(t, ResultSkipRelease, res)

		// the buyer sees it
		g := e.do("GET", "/v1/me/orders/"+id, map[string]string{"Authorization": b.auth})
		require.Equal(t, "EXPIRED", viewOf(t, g).Status)
	})

	t.Run("TestExpireSkipsPaid", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		_, id, hold := e.newOrder(t, s, 1)
		_, err := e.pool.Exec(bg, `UPDATE orders SET status = 'PAID' WHERE id = $1`, id)
		require.NoError(t, err)
		e.expireNow(t, hold, time.Second)
		res, err := e.svc.OnHoldExpiring(ctx, hold)
		require.NoError(t, err)
		require.Equal(t, ResultSkipRelease, res)
		require.NoError(t, e.svc.HandleHoldExpire(ctx, e.jobPayload(t, hold)))
		require.Equal(t, "PAID", e.orderStatus(t, id))
		require.Equal(t, "ACTIVE", e.holdStatus(t, hold))
		require.Equal(t, 1, e.held(t, s.TTID))
	})

	t.Run("TestExpireQueriesPendingAttempt", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		q := &fakeQuerier{}
		e.svc.Payments = q
		defer func() { e.svc.Payments = nil }()

		// step (1) finds nothing: the expired attempt goes EXPIRED, the live one stays PENDING for polling
		_, id, hold := e.newOrder(t, s, 1)
		gone := e.insertAttempt(t, id, "PENDING", -time.Minute)
		live := e.insertAttempt(t, id, "CREATED", time.Minute)
		e.expireNow(t, hold, time.Second)
		res, err := e.svc.OnHoldExpiring(ctx, hold)
		require.NoError(t, err)
		require.Equal(t, ResultReleased, res)
		require.Equal(t, int32(1), q.calls.Load())
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_attempt WHERE id = $1 AND status = 'EXPIRED'`, gone))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_attempt WHERE id = $1 AND status = 'CREATED'`, live))
		require.Equal(t, "EXPIRED", e.orderStatus(t, id))

		// step (1) pays the order (as payments.Apply would): SKIP_RELEASE
		_, id2, hold2 := e.newOrder(t, s, 1)
		e.insertAttempt(t, id2, "PENDING", time.Minute)
		e.expireNow(t, hold2, time.Second)
		q.fn = func(ctx context.Context, orderID string) error {
			_, err := e.pool.Exec(ctx, `UPDATE orders SET status = 'PAID' WHERE id = $1`, orderID)
			return err
		}
		res, err = e.svc.OnHoldExpiring(ctx, hold2)
		require.NoError(t, err)
		require.Equal(t, ResultSkipRelease, res)
		require.Equal(t, "PAID", e.orderStatus(t, id2))

		// a query error does not block the expiry
		_, id3, hold3 := e.newOrder(t, s, 1)
		e.insertAttempt(t, id3, "PENDING", time.Minute)
		e.expireNow(t, hold3, time.Second)
		q.fn = func(context.Context, string) error { return errors.New("gateway down") }
		res, err = e.svc.OnHoldExpiring(ctx, hold3)
		require.NoError(t, err)
		require.Equal(t, ResultReleased, res)

		// no attempt: the querier is not called
		before := q.calls.Load()
		_, _, hold4 := e.newOrder(t, s, 1)
		e.expireNow(t, hold4, time.Second)
		res, err = e.svc.OnHoldExpiring(ctx, hold4)
		require.NoError(t, err)
		require.Equal(t, ResultReleased, res)
		require.Equal(t, before, q.calls.Load())
	})

	t.Run("TestSweeperReleasesWithoutJob", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		_, lost, lostHold := e.newOrder(t, s, 1)
		_, queued, queuedHold := e.newOrder(t, s, 1)
		_, fresh, freshHold := e.newOrder(t, s, 1)
		_, err := e.pool.Exec(bg, `DELETE FROM job WHERE dedupe_key = $1`, "hold:"+lostHold)
		require.NoError(t, err)
		e.expireNow(t, lostHold, 10*time.Second)
		e.expireNow(t, queuedHold, 10*time.Second) // its job is still pending: the job's to run
		_, err = e.pool.Exec(bg, `DELETE FROM job WHERE dedupe_key = $1`, "hold:"+freshHold)
		require.NoError(t, err)
		e.expireNow(t, freshHold, time.Second) // < 5 s past: left alone this round

		n, err := e.svc.Sweep(ctx)
		require.NoError(t, err)
		require.GreaterOrEqual(t, n, 1)
		require.Equal(t, "EXPIRED", e.orderStatus(t, lost))
		require.Equal(t, "EXPIRED", e.holdStatus(t, lostHold))
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, queued))
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, fresh))

		// a job that failed for good (done_at set, hold still ACTIVE) is the sweeper's too
		_, err = e.pool.Exec(bg, `UPDATE job SET done_at = now() WHERE dedupe_key = $1`, "hold:"+queuedHold)
		require.NoError(t, err)
		_, err = e.svc.Sweep(ctx)
		require.NoError(t, err)
		require.Equal(t, "EXPIRED", e.orderStatus(t, queued))
	})

	t.Run("TestRunnerExpires", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		_, id, hold := e.newOrder(t, s, 1)
		e.expireNow(t, hold, 3*time.Second)
		_, err := e.pool.Exec(bg, `UPDATE job SET run_at = now() WHERE dedupe_key = $1`, "hold:"+hold)
		require.NoError(t, err)
		r := jobs.NewRunner(e.pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
		r.PollInterval = 50 * time.Millisecond
		e.svc.Register(r)
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { _ = r.Run(rctx); close(done) }()
		defer func() { cancel(); <-done }()
		require.Eventually(t, func() bool { return e.orderStatus(t, id) == "EXPIRED" }, 10*time.Second, 50*time.Millisecond)
		require.Eventually(t, func() bool {
			return e.count(t, `SELECT count(*) FROM job WHERE dedupe_key = $1 AND done_at IS NOT NULL`, "hold:"+hold) == 1
		}, 5*time.Second, 50*time.Millisecond)
	})
}
