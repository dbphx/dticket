//go:build int

package risk

// The flag store against the real schema: dedupe, score window, the fan-out counts, PAYMENT_FANOUT and the
// staff actions. The HTTP wiring (Turnstile, the gate before the guard, async evaluation after create) is
// tested in internal/orders; the backoffice routes in internal/catalogadmin.

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/blocklist"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
)

var bg = context.Background()

type fixture struct {
	pool          *pgxpool.Pool
	rdb           *redis.Client
	svc           *Service
	eventID, show string
	tts           []string
}

var seq atomic.Int64

func setup(t *testing.T) *fixture {
	t.Helper()
	purl := testkit.StartPG(t)
	pool, err := platform.NewPGPool(bg, purl, 10, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	opt, err := redis.ParseURL(testkit.StartRedis(t))
	require.NoError(t, err)
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })
	f := &fixture{pool: pool, rdb: rdb, svc: NewService(Options{Pool: pool, Redis: rdb})}
	f.eventID, f.show, f.tts = f.seedShow(t, 3)
	return f
}

func (f *fixture) seedShow(t *testing.T, types int) (eventID, showID string, tts []string) {
	t.Helper()
	var cat, venue string
	require.NoError(t, f.pool.QueryRow(bg, `INSERT INTO category (name) VALUES ('Nhạc') RETURNING id::text`).Scan(&cat))
	require.NoError(t, f.pool.QueryRow(bg, `INSERT INTO venue (name, province_code) VALUES ('Nhà hát', '79') RETURNING id::text`).Scan(&venue))
	require.NoError(t, f.pool.QueryRow(bg, `INSERT INTO event (slug, title, category_id, organizer_name, status)
      VALUES ($1, 'Đêm nhạc', $2, 'BTC', 'ON_SALE') RETURNING id::text`, fmt.Sprintf("risk-%d", seq.Add(1)), cat).Scan(&eventID))
	require.NoError(t, f.pool.QueryRow(bg, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      VALUES ($1, $2, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING id::text`, eventID, venue).Scan(&showID))
	for i := 1; i <= types; i++ {
		var id string
		require.NoError(t, f.pool.QueryRow(bg, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity,
            sale_starts_at, sale_ends_at)
          VALUES ($1, $2, $3, $3, 500000, 'GA', 100, now() - interval '1 hour', now() + interval '1 day') RETURNING id::text`,
			showID, i, fmt.Sprintf("T%d", i)).Scan(&id))
		tts = append(tts, id)
	}
	return eventID, showID, tts
}

func (f *fixture) customer(t *testing.T) string {
	t.Helper()
	cid := uuid.NewString()
	_, err := f.pool.Exec(bg, `INSERT INTO customer (id, email, phone, phone_verified_at, full_name)
      VALUES ($1::uuid, $1::text || '@test.local', '+84' || $1::text, now(), 'Khách thử')`, cid)
	require.NoError(t, err)
	return cid
}

// order inserts a bare order row of cid on the fixture's show.
func (f *fixture) order(t *testing.T, cid, status string) string {
	t.Helper()
	id := uuid.NewString()
	_, err := f.pool.Exec(bg, `INSERT INTO orders (id, code, customer_id, event_id, show_id, status, subtotal_amount, total_amount,
        pricing_snapshot) VALUES ($1, $2, $3, $4, $5, $6::order_status, 500000, 500000, '{}')`,
		id, "R"+id[:12], cid, f.eventID, f.show, status)
	require.NoError(t, err)
	return id
}

// pay gives the order a SUCCEEDED attempt with fingerprint fp and makes it PAID.
func (f *fixture) pay(t *testing.T, orderID, fp string) {
	t.Helper()
	aid := uuid.NewString()
	_, err := f.pool.Exec(bg, `INSERT INTO payment_attempt (id, order_id, seq, provider, method, provider_ref, amount, pricing_snapshot,
        status, payer_fingerprint) VALUES ($1, $2, 1, 'VNPAY', 'VNPAY', $3, 500000, '{}', 'SUCCEEDED', $4)`, aid, orderID, aid[:20], fp)
	require.NoError(t, err)
	_, err = f.pool.Exec(bg, `UPDATE orders SET status = 'PAID', paid_attempt_id = $2, paid_at = now() WHERE id = $1`, orderID, aid)
	require.NoError(t, err)
}

func (f *fixture) flags(t *testing.T, cid string) []string {
	t.Helper()
	rows, err := f.pool.Query(bg, `SELECT rule FROM risk_flag WHERE customer_id = $1 ORDER BY rule`, cid)
	require.NoError(t, err)
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var r string
		require.NoError(t, rows.Scan(&r))
		out = append(out, r)
	}
	return out
}

func sptr(s string) *string { return &s }

func TestRiskStore(t *testing.T) {
	f := setup(t)

	t.Run("Record dedupes a rule per (customer, show) while OPEN; Score sums the last 24 h", func(t *testing.T) {
		cid := f.customer(t)
		n, err := f.svc.Record(bg, cid, f.show, nil, []Hit{TurnstileFailed("missing", "enforce"), TurnstileFailed("invalid", "enforce")})
		require.NoError(t, err)
		require.Equal(t, 1, n)
		score, err := f.svc.Score(bg, cid, f.show)
		require.NoError(t, err)
		require.Equal(t, 20, score)
		// an old flag no longer counts (and no longer blocks a new one of the same rule)
		_, err = f.pool.Exec(bg, `UPDATE risk_flag SET created_at = now() - interval '25 hours' WHERE customer_id = $1`, cid)
		require.NoError(t, err)
		score, err = f.svc.Score(bg, cid, f.show)
		require.NoError(t, err)
		require.Equal(t, 0, score)
		n, err = f.svc.Record(bg, cid, f.show, nil, []Hit{TurnstileFailed("invalid", "log")})
		require.NoError(t, err)
		require.Equal(t, 1, n)
		// unknown show: skipped, not an error
		n, err = f.svc.Record(bg, cid, uuid.NewString(), nil, []Hit{TurnstileFailed("missing", "enforce")})
		require.NoError(t, err)
		require.Zero(t, n)
	})

	t.Run("checkout: superhuman + type sweep, written with the order id", func(t *testing.T) {
		cid := f.customer(t)
		oid := f.order(t, cid, "PENDING_PAYMENT")
		now := time.Now()
		iat := now.Add(-200 * time.Millisecond)
		items := []OrderLine{{f.tts[0], 1}, {f.tts[1], 1}, {f.tts[2], 1}}
		hits, err := f.svc.EvaluateCheckout(bg, CheckoutInput{OrderID: oid, CustomerID: cid, ShowID: f.show, CreatedAt: now,
			AdmissionIssuedAt: &iat, Items: items})
		require.NoError(t, err)
		require.Len(t, hits, 2)
		require.Equal(t, []string{"SUPERHUMAN_CHECKOUT", "TYPE_SWEEP"}, f.flags(t, cid))
		var withOrder int
		require.NoError(t, f.pool.QueryRow(bg, `SELECT count(*) FROM risk_flag WHERE customer_id = $1 AND order_id = $2`, cid, oid).Scan(&withOrder))
		require.Equal(t, 2, withOrder)
		blocked, score, err := f.svc.Blocked(bg, cid, f.show)
		require.NoError(t, err)
		require.Equal(t, 60, score)
		require.False(t, blocked)
		// a paused type is not on sale: two of three on-sale types... the sweep of the 2 left fires
		_, err = f.pool.Exec(bg, `UPDATE ticket_type SET status = 'PAUSED' WHERE id = $1`, f.tts[2])
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = f.pool.Exec(bg, `UPDATE ticket_type SET status = 'ACTIVE' WHERE id = $1`, f.tts[2]) })
		c2 := f.customer(t)
		hits, err = f.svc.EvaluateCheckout(bg, CheckoutInput{OrderID: f.order(t, c2, "PENDING_PAYMENT"), CustomerID: c2, ShowID: f.show,
			CreatedAt: time.Now(), Items: items[:2]})
		require.NoError(t, err)
		require.Equal(t, []string{"TYPE_SWEEP"}, f.flags(t, c2))
		require.Len(t, hits, 1)
	})

	t.Run("IP fan-out: the 6th distinct customer on one IP in 10 min is flagged, not the 5th", func(t *testing.T) {
		ip := "203.0.113.7"
		var last string
		for i := 1; i <= 6; i++ {
			cid := f.customer(t)
			_, err := f.svc.EvaluateCheckout(bg, CheckoutInput{OrderID: f.order(t, cid, "PENDING_PAYMENT"), CustomerID: cid, ShowID: f.show,
				CreatedAt: time.Now(), IP: sptr(ip), Items: []OrderLine{{f.tts[0], 1}}})
			require.NoError(t, err)
			if i == 5 {
				require.Empty(t, f.flags(t, cid))
			}
			last = cid
		}
		require.Equal(t, []string{"IP_FANOUT_ORDER"}, f.flags(t, last))
		// orders older than the window do not count
		_, err := f.pool.Exec(bg, `UPDATE risk_checkout_event SET created_at = now() - interval '11 minutes' WHERE ip = $1::inet`, ip)
		require.NoError(t, err)
		cid := f.customer(t)
		_, err = f.svc.EvaluateCheckout(bg, CheckoutInput{OrderID: f.order(t, cid, "PENDING_PAYMENT"), CustomerID: cid, ShowID: f.show,
			CreatedAt: time.Now(), IP: sptr(ip)})
		require.NoError(t, err)
		require.Empty(t, f.flags(t, cid))
	})

	t.Run("device fan-out: the 3rd customer with one device hash is flagged", func(t *testing.T) {
		dev := "dev-" + uuid.NewString()
		var cids []string
		for i := 0; i < 3; i++ {
			cid := f.customer(t)
			cids = append(cids, cid)
			_, err := f.svc.EvaluateCheckout(bg, CheckoutInput{OrderID: f.order(t, cid, "PENDING_PAYMENT"), CustomerID: cid, ShowID: f.show,
				CreatedAt: time.Now(), DeviceHash: sptr(dev)})
			require.NoError(t, err)
		}
		require.Empty(t, f.flags(t, cids[1]))
		require.Equal(t, []string{"DEVICE_FANOUT_ORDER"}, f.flags(t, cids[2]))
	})

	t.Run("PAYMENT_FANOUT: the 4th customer paying with one payer-specific fingerprint; bank-only never", func(t *testing.T) {
		fp := "NCB/ATM/970419xxxxxx" + fmt.Sprint(seq.Add(1)%10000)
		var last, lastOrder string
		for i := 1; i <= 4; i++ {
			cid := f.customer(t)
			oid := f.order(t, cid, "PENDING_PAYMENT")
			f.pay(t, oid, fp)
			hits, err := f.svc.EvaluatePaid(bg, oid)
			require.NoError(t, err)
			if i < 4 {
				require.Empty(t, hits)
			}
			last, lastOrder = cid, oid
		}
		require.Equal(t, []string{"PAYMENT_FANOUT"}, f.flags(t, last))
		var oid string
		require.NoError(t, f.pool.QueryRow(bg, `SELECT order_id::text FROM risk_flag WHERE customer_id = $1`, last).Scan(&oid))
		require.Equal(t, lastOrder, oid)
		for i := 0; i < 5; i++ {
			cid := f.customer(t)
			o := f.order(t, cid, "PENDING_PAYMENT")
			f.pay(t, o, "NCB/ATM")
			hits, err := f.svc.EvaluatePaid(bg, o)
			require.NoError(t, err)
			require.Empty(t, hits)
		}
	})

	t.Run("async: AfterCreate never blocks and Wait sees the flag", func(t *testing.T) {
		cid := f.customer(t)
		iat := time.Now().Add(-100 * time.Millisecond)
		f.svc.AfterCreate(bg, CheckoutInput{OrderID: f.order(t, cid, "PENDING_PAYMENT"), CustomerID: cid, ShowID: f.show,
			CreatedAt: time.Now(), AdmissionIssuedAt: &iat})
		f.svc.Wait()
		require.Equal(t, []string{"SUPERHUMAN_CHECKOUT"}, f.flags(t, cid))
	})

	t.Run("dismiss and action", func(t *testing.T) {
		cid := f.customer(t)
		_, err := f.svc.Record(bg, cid, f.show, nil, []Hit{hit(SuperhumanCheckout, nil), hit(DeviceFanoutOrder, nil)})
		require.NoError(t, err)
		list, err := f.svc.List(bg, f.show, StatusOpen)
		require.NoError(t, err)
		var mine []FlagView
		for _, v := range list {
			if v.CustomerID == cid {
				mine = append(mine, v)
			}
		}
		require.Len(t, mine, 2)
		require.Equal(t, 90, mine[0].CustomerScore)
		require.True(t, mine[0].Blocked)

		staff := uuid.NewString()
		v, err := f.svc.Dismiss(bg, mine[0].ID, staff, "")
		require.NoError(t, err)
		require.Equal(t, StatusDismissed, v.Status)
		require.NotNil(t, v.ResolvedBy)
		require.Equal(t, staff, *v.ResolvedBy)
		_, err = f.svc.Dismiss(bg, mine[0].ID, staff, "")
		require.ErrorIs(t, err, ErrNotOpen)
		_, err = f.svc.Dismiss(bg, uuid.NewString(), staff, "")
		require.ErrorIs(t, err, ErrNotFound)

		v, err = f.svc.Action(bg, mine[1].ID, staff, "bot")
		require.NoError(t, err)
		require.Equal(t, StatusActioned, v.Status)
		require.Equal(t, "locked", v.CustomerState)
		var status string
		require.NoError(t, f.pool.QueryRow(bg, `SELECT status FROM customer WHERE id = $1`, cid).Scan(&status))
		require.Equal(t, "locked", status)
		marked, err := f.rdb.Exists(bg, blocklist.Key(cid)).Result()
		require.NoError(t, err)
		require.EqualValues(t, 1, marked)
		var audits int
		require.NoError(t, f.pool.QueryRow(bg, `SELECT count(*) FROM audit_log WHERE (action = 'CUSTOMER_BLOCK' AND target = $1)
          OR (action IN ('RISK_FLAG_ACTION', 'RISK_FLAG_DISMISS') AND target IN ($2, $3))`, cid, mine[0].ID, mine[1].ID).Scan(&audits))
		require.Equal(t, 3, audits)
	})
}
