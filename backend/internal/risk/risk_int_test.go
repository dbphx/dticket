//go:build int

package risk

// The flag store against the real schema: dedupe, score window, the fan-out counts, PAYMENT_FANOUT and the
// staff actions. The HTTP wiring (Turnstile, the gate before the guard, async evaluation after create) is
// tested in internal/orders; the backoffice routes in internal/catalogadmin.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/blocklist"
	"github.com/dticket/backend/internal/identity/identitytest"
	"github.com/dticket/backend/internal/platform/grpcx"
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
	// a flag's block goes through identity's CustomerAdminService over gRPC (caller commerce): identity sets
	// the marker in Redis
	ids := identityv1.NewCustomerAdminServiceClient(identitytest.Start(t, purl, rdb, "commerce"))
	f := &fixture{pool: pool, rdb: rdb, svc: NewService(Options{Pool: pool, Redis: rdb, Customers: GRPCBlocker{Client: ids}})}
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
	// commerce's projection of the show (risk flags only shows commerce knows)
	_, err := f.pool.Exec(bg, `INSERT INTO sale_event (id, status, version) VALUES ($1, 'ON_SALE', 1)`, eventID)
	require.NoError(t, err)
	_, err = f.pool.Exec(bg, `INSERT INTO sale_show (id, event_id, status, starts_at) VALUES ($1, $2, 'SCHEDULED', now() + interval '30 days')`,
		showID, eventID)
	require.NoError(t, err)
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
	_, err := f.pool.Exec(bg, `INSERT INTO identity.customer (id, email, phone, phone_verified_at, full_name)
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

	t.Run("IP fan-out: at the 6th distinct customer on one IP in 10 min every one of them is flagged, not at the 5th", func(t *testing.T) {
		ip := "203.0.113.7"
		var cids []string
		for i := 1; i <= 6; i++ {
			cid := f.customer(t)
			cids = append(cids, cid)
			_, err := f.svc.EvaluateCheckout(bg, CheckoutInput{OrderID: f.order(t, cid, "PENDING_PAYMENT"), CustomerID: cid, ShowID: f.show,
				CreatedAt: time.Now(), IP: sptr(ip), Items: []OrderLine{{f.tts[0], 1}}})
			require.NoError(t, err)
			if i == 5 {
				for _, c := range cids {
					require.Empty(t, f.flags(t, c))
				}
			}
		}
		for _, c := range cids {
			require.Equal(t, []string{"IP_FANOUT_ORDER"}, f.flags(t, c), c)
		}
		// each flag carries that customer's own order
		var mismatched int
		require.NoError(t, f.pool.QueryRow(bg, `SELECT count(*) FROM risk_flag f JOIN orders o ON o.id = f.order_id
          WHERE f.rule = 'IP_FANOUT_ORDER' AND o.customer_id <> f.customer_id`).Scan(&mismatched))
		require.Zero(t, mismatched)
		// a 7th: flagged too, the six are not flagged twice
		c7 := f.customer(t)
		_, err := f.svc.EvaluateCheckout(bg, CheckoutInput{OrderID: f.order(t, c7, "PENDING_PAYMENT"), CustomerID: c7, ShowID: f.show,
			CreatedAt: time.Now(), IP: sptr(ip)})
		require.NoError(t, err)
		require.Equal(t, []string{"IP_FANOUT_ORDER"}, f.flags(t, c7))
		require.Equal(t, []string{"IP_FANOUT_ORDER"}, f.flags(t, cids[0]))
		// orders older than the window do not count
		_, err = f.pool.Exec(bg, `UPDATE risk_checkout_event SET created_at = now() - interval '11 minutes' WHERE ip = $1::inet`, ip)
		require.NoError(t, err)
		cid := f.customer(t)
		_, err = f.svc.EvaluateCheckout(bg, CheckoutInput{OrderID: f.order(t, cid, "PENDING_PAYMENT"), CustomerID: cid, ShowID: f.show,
			CreatedAt: time.Now(), IP: sptr(ip)})
		require.NoError(t, err)
		require.Empty(t, f.flags(t, cid))
	})

	t.Run("device fan-out: at the 3rd customer with one device hash all three are flagged", func(t *testing.T) {
		dev := "dev-" + uuid.NewString()
		var cids []string
		for i := 0; i < 3; i++ {
			cid := f.customer(t)
			cids = append(cids, cid)
			_, err := f.svc.EvaluateCheckout(bg, CheckoutInput{OrderID: f.order(t, cid, "PENDING_PAYMENT"), CustomerID: cid, ShowID: f.show,
				CreatedAt: time.Now(), DeviceHash: sptr(dev)})
			require.NoError(t, err)
			if i == 1 {
				require.Empty(t, f.flags(t, cids[0]))
				require.Empty(t, f.flags(t, cids[1]))
			}
		}
		for _, c := range cids {
			require.Equal(t, []string{"DEVICE_FANOUT_ORDER"}, f.flags(t, c))
		}
	})

	t.Run("PAYMENT_FANOUT: at the 4th customer paying with one payer-specific fingerprint all four are flagged; bank-only never", func(t *testing.T) {
		fp := "NCB/ATM/970419xxxxxx" + fmt.Sprint(seq.Add(1)%10000)
		var cids, oids []string
		for i := 1; i <= 4; i++ {
			cid := f.customer(t)
			oid := f.order(t, cid, "PENDING_PAYMENT")
			f.pay(t, oid, fp)
			hits, err := f.svc.EvaluatePaid(bg, oid)
			require.NoError(t, err)
			if i < 4 {
				require.Empty(t, hits)
				require.Empty(t, f.flags(t, cid))
			}
			cids, oids = append(cids, cid), append(oids, oid)
		}
		for i, c := range cids {
			require.Equal(t, []string{"PAYMENT_FANOUT"}, f.flags(t, c))
			var oid string
			require.NoError(t, f.pool.QueryRow(bg, `SELECT order_id::text FROM risk_flag WHERE customer_id = $1`, c).Scan(&oid))
			require.Equal(t, oids[i], oid)
		}
		for i := 0; i < 5; i++ {
			cid := f.customer(t)
			o := f.order(t, cid, "PENDING_PAYMENT")
			f.pay(t, o, "NCB/ATM")
			hits, err := f.svc.EvaluatePaid(bg, o)
			require.NoError(t, err)
			require.Empty(t, hits)
		}
	})

	t.Run("fan-out write bound: 60-member device group → 50 flags, then the other 10, then no write at all", func(t *testing.T) {
		dev := "big-" + uuid.NewString()
		now := time.Now()
		var cids []string
		for i := 0; i < 59; i++ { // the group already exists (no evaluation ran for these orders)
			cid := f.customer(t)
			cids = append(cids, cid)
			_, err := f.pool.Exec(bg, `INSERT INTO risk_checkout_event (order_id, customer_id, show_id, device_hash, created_at)
              VALUES ($1, $2, $3, $4, $5)`, f.order(t, cid, "PENDING_PAYMENT"), cid, f.show, dev, now.Add(-time.Duration(60-i)*time.Second))
			require.NoError(t, err)
		}
		last := f.customer(t)
		cids = append(cids, last)
		in := CheckoutInput{OrderID: f.order(t, last, "PENDING_PAYMENT"), CustomerID: last, ShowID: f.show, CreatedAt: now, DeviceHash: sptr(dev)}
		count := func() int {
			var n int
			require.NoError(t, f.pool.QueryRow(bg, `SELECT count(*) FROM risk_flag WHERE rule = 'DEVICE_FANOUT_ORDER' AND customer_id = ANY($1::uuid[])`,
				cids).Scan(&n))
			return n
		}
		before := f.svc.recordTx.Load()
		_, err := f.svc.EvaluateCheckout(bg, in)
		require.NoError(t, err)
		require.Equal(t, FanoutWriteCap, count())
		require.EqualValues(t, FanoutWriteCap, f.svc.recordTx.Load()-before)
		require.Equal(t, []string{"DEVICE_FANOUT_ORDER"}, f.flags(t, last), "newest first: the customer who just ordered is in the first batch")

		before = f.svc.recordTx.Load()
		_, err = f.svc.EvaluateCheckout(bg, in) // the next evaluation of the group continues
		require.NoError(t, err)
		require.Equal(t, 60, count())
		require.EqualValues(t, 10, f.svc.recordTx.Load()-before)

		before = f.svc.recordTx.Load()
		_, err = f.svc.EvaluateCheckout(bg, in)
		require.NoError(t, err)
		require.Equal(t, 60, count())
		require.Zero(t, f.svc.recordTx.Load()-before, "everyone is flagged: no Record call")
	})

	t.Run("concurrent Record of one rule writes one flag", func(t *testing.T) {
		cid := f.customer(t)
		var wg sync.WaitGroup
		var written atomic.Int64
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				n, err := f.svc.Record(bg, cid, f.show, nil, []Hit{hit(SuperhumanCheckout, nil)})
				require.NoError(t, err)
				written.Add(int64(n))
			}()
		}
		wg.Wait()
		require.EqualValues(t, 1, written.Load())
		require.Equal(t, []string{"SUPERHUMAN_CHECKOUT"}, f.flags(t, cid))
	})

	t.Run("cleanup drops checkout events older than 24 h", func(t *testing.T) {
		cid := f.customer(t)
		oldOrder, newOrder := f.order(t, cid, "PENDING_PAYMENT"), f.order(t, cid, "CANCELLED")
		for _, o := range []string{oldOrder, newOrder} {
			_, err := f.svc.EvaluateCheckout(bg, CheckoutInput{OrderID: o, CustomerID: cid, ShowID: f.show, CreatedAt: time.Now()})
			require.NoError(t, err)
		}
		_, err := f.pool.Exec(bg, `UPDATE risk_checkout_event SET created_at = now() - interval '25 hours' WHERE order_id = $1`, oldOrder)
		require.NoError(t, err)
		n, err := f.svc.CleanupCheckoutEvents(bg)
		require.NoError(t, err)
		require.GreaterOrEqual(t, n, int64(1))
		var left int
		require.NoError(t, f.pool.QueryRow(bg, `SELECT count(*) FROM risk_checkout_event WHERE order_id IN ($1, $2)`, oldOrder, newOrder).Scan(&left))
		require.Equal(t, 1, left)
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
		require.NoError(t, f.pool.QueryRow(bg, `SELECT status FROM identity.customer WHERE id = $1`, cid).Scan(&status))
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

// Action when identity cannot block (down: a closed port): nothing changes, the flag stays OPEN, no audit is
// written and the answer is ErrIdentityUnavailable (503) with no view, so the backoffice never shows the
// customer as locked (Task 7 review: CustomerState "locked" only on success). A deleted customer is
// ErrCustomerGone (409 CUSTOMER_NOT_FOUND).
func TestActionIdentityDownChangesNothing(t *testing.T) {
	f := setup(t)
	cid := f.customer(t)
	hits := []Hit{{Rule: SuperhumanCheckout, Score: 40, Details: map[string]any{"gapMs": 100}}}
	_, err := f.svc.Record(bg, cid, f.show, nil, hits)
	require.NoError(t, err)
	var flag string
	require.NoError(t, f.pool.QueryRow(bg, `SELECT id::text FROM risk_flag WHERE customer_id = $1`, cid).Scan(&flag))

	cc, err := grpcx.Dial(bg, "127.0.0.1:1", grpcx.ClientOptions{Caller: "commerce"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	down := NewService(Options{Pool: f.pool, Customers: GRPCBlocker{Client: identityv1.NewCustomerAdminServiceClient(cc)}})
	v, err := down.Action(bg, flag, uuid.NewString(), "bot")
	require.ErrorIs(t, err, ErrIdentityUnavailable)
	require.Empty(t, v.CustomerState, "no view claims a block that did not happen")
	var status, cust string
	var audits int
	require.NoError(t, f.pool.QueryRow(bg, `SELECT status FROM risk_flag WHERE id = $1`, flag).Scan(&status))
	require.NoError(t, f.pool.QueryRow(bg, `SELECT status FROM identity.customer WHERE id = $1`, cid).Scan(&cust))
	require.NoError(t, f.pool.QueryRow(bg, `SELECT count(*) FROM audit_log WHERE target IN ($1, $2)`, cid, flag).Scan(&audits))
	require.Equal(t, []any{StatusOpen, "active", 0}, []any{status, cust, audits})
	_, err = NewService(Options{Pool: f.pool}).Action(bg, flag, uuid.NewString(), "bot")
	require.ErrorIs(t, err, ErrIdentityUnavailable, "no identity client configured")

	// a deleted customer: identity answers NOT_FOUND
	_, err = f.pool.Exec(bg, `UPDATE identity.customer SET status = 'deleted' WHERE id = $1`, cid)
	require.NoError(t, err)
	_, err = f.svc.Action(bg, flag, uuid.NewString(), "bot")
	require.ErrorIs(t, err, ErrCustomerGone)
	require.NoError(t, f.pool.QueryRow(bg, `SELECT status FROM risk_flag WHERE id = $1`, flag).Scan(&status))
	require.Equal(t, StatusOpen, status)
}
