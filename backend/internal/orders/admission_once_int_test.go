//go:build int

package orders

import (
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/guard"
)

// secondShow adds another SCHEDULED show (GA "Vé thường") to s's event and returns it.
func secondShow(t *testing.T, e *env, s seededShow) seededShow {
	t.Helper()
	n := s
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      SELECT event_id, venue_id, starts_at + interval '1 day', ends_at + interval '1 day' FROM show WHERE id = $1
      RETURNING id::text`, s.ShowID).Scan(&n.ShowID))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity,
        max_per_order, sale_starts_at, sale_ends_at)
      VALUES ($1, 1, 'GA', 'Vé thường', 500000, 'GA', 100, 10, now() - interval '1 hour', now() + interval '1 day')
      RETURNING id::text`, n.ShowID).Scan(&n.TTID))
	bumpAndProject(t, e.pool, s.EventID)
	return n
}

// withSpacing rebuilds the order route with valve 2's spacing set to d (valve 2 serializes one admission's
// holds 3 s apart; the database guarantee must hold without it).
func (e *env) withSpacing(d time.Duration) {
	tun := guard.DefaultTuning()
	tun.RedisTimeout = redisTimeout
	tun.HoldSpacing = d
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	e.guard = guard.New(guard.Deps{Redis: e.rdb, Pool: e.pool, QueueSource: guard.QueueSourceWRPG, JwksURL: e.queue.url,
		Tuning: &tun, Log: log})
	e.h = api.NewServer(api.Deps{Orders: New(e.svc, e.auth, e.guard).WithCustomerSource(e.customerSource())})
}

// GO-API-124 F4 (stress R4, invariant W5): one admission buys at most one live order. "PAID ends the turn"
// (GO-API-106) was enforced only by rv:{jti}, written asynchronously from Kafka: the stress run bought a second
// PAID order 3.2 s after the first. Commerce now refuses a second live order of the same admission in the
// create transaction (partial unique index orders_one_live_per_admission), 409 ADMISSION_USED.
func TestOneLiveOrderPerAdmission(t *testing.T) {
	e := startEnv(t)

	t.Run("two concurrent orders with one admission: exactly one succeeds", func(t *testing.T) {
		e.reset(t)
		e.withSpacing(time.Millisecond)
		ev := seedShow(t, e.pool, showOpts{Capacity: 100})
		ev2 := secondShow(t, e, ev)
		e.seedQueueLive(t, ev.EventID, 3)
		a := e.admittedIn(t, ev.EventID, 3)
		var wg sync.WaitGroup
		codes := make([]int, 2)
		bodies := make([]errBody, 2)
		for i, s := range []seededShow{ev, ev2} {
			wg.Go(func() { codes[i], bodies[i], _ = e.orderOf(s, a) })
		}
		wg.Wait()
		require.ElementsMatch(t, []int{201, 409}, codes, "%v %+v", codes, bodies)
		var live string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text FROM orders WHERE admission_jti = $1`, a.jti).Scan(&live))
		for i := range codes {
			if codes[i] == 409 {
				require.Equal(t, "ADMISSION_USED", bodies[i].Error.Code)
				// review round 1: the web sends the buyer to the admission's order
				require.Equal(t, map[string]any{"orderId": live}, bodies[i].Error.Details)
			}
		}
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE admission_jti = $1`, a.jti))
	})

	t.Run("an admission whose order is PAID buys nothing more, before its revocation lands", func(t *testing.T) {
		e.reset(t)
		e.withSpacing(time.Millisecond)
		ev := seedShow(t, e.pool, showOpts{Capacity: 100})
		e.seedQueueLive(t, ev.EventID, 3)
		a := e.admittedIn(t, ev.EventID, 3)
		code, _, raw := e.orderOf(ev, a)
		require.Equal(t, 201, code, raw)
		var orderID, holdID string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text, hold_id::text FROM orders WHERE admission_jti = $1`, a.jti).Scan(&orderID, &holdID))
		e.markPaid(t, orderID, holdID)
		code, body, raw := e.orderOf(ev, a)
		require.Equal(t, 409, code, raw)
		require.Equal(t, "ADMISSION_USED", body.Error.Code)
		require.Equal(t, map[string]any{"orderId": orderID}, body.Error.Details)
	})

	t.Run("a cancelled order gives the admission back (its hold budget still applies)", func(t *testing.T) {
		e.reset(t)
		e.withSpacing(time.Millisecond)
		ev := seedShow(t, e.pool, showOpts{Capacity: 100})
		e.seedQueueLive(t, ev.EventID, 3)
		a := e.admittedIn(t, ev.EventID, 3)
		code, _, raw := e.orderOf(ev, a)
		require.Equal(t, 201, code, raw)
		var orderID string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text FROM orders WHERE admission_jti = $1`, a.jti).Scan(&orderID))
		r := e.cancel(a.buyerT, orderID, "cancel-1")
		require.Equal(t, 200, r.Code, r.Body.String())
		code, _, raw = e.orderOf(ev, a)
		require.Equal(t, 201, code, raw)
	})
}
