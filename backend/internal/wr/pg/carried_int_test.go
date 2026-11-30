//go:build int

package pg

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
)

// Carried buyers (spec 06 §6): orders PENDING_PAYMENT with an ACTIVE hold and no admission, on the shows a
// queue covers.

type carriedShow struct{ EventID, ShowID string }

func seedCarriedShow(t *testing.T, pool *pgxpool.Pool) carriedShow {
	t.Helper()
	var s carriedShow
	var cat, venue string
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO category (name) VALUES ('Nhạc') RETURNING id::text`).Scan(&cat))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO venue (name, province_code) VALUES ('Nhà hát', '79') RETURNING id::text`).Scan(&venue))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO event (slug, title, category_id, organizer_name, status)
      VALUES ($1, 'Đêm nhạc', $2, 'BTC', 'ON_SALE') RETURNING id::text`, "carried-"+uuid.NewString()[:8], cat).Scan(&s.EventID))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      VALUES ($1, $2, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING id::text`,
		s.EventID, venue).Scan(&s.ShowID))
	return s
}

type carriedOrderOpts struct {
	Jti         string        // admission_jti; "" = NULL
	EmptyJti    bool          // admission_jti = ''
	OrderStatus string        // default PENDING_PAYMENT
	HoldStatus  string        // default ACTIVE
	HoldTTL     time.Duration // default 10 min; negative = already past
}

// seedCarriedOrder inserts a customer, an order on s and its hold; returns the order id and the hold expiry ms.
func seedCarriedOrder(t *testing.T, pool *pgxpool.Pool, s carriedShow, o carriedOrderOpts) (string, int64) {
	t.Helper()
	if o.OrderStatus == "" {
		o.OrderStatus = "PENDING_PAYMENT"
	}
	if o.HoldStatus == "" {
		o.HoldStatus = "ACTIVE"
	}
	if o.HoldTTL == 0 {
		o.HoldTTL = 10 * time.Minute
	}
	var jti any
	if o.Jti != "" {
		jti = o.Jti
	} else if o.EmptyJti {
		jti = ""
	}
	cid, oid, hid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exp := time.Now().Add(o.HoldTTL).UTC().Truncate(time.Millisecond)
	_, err := pool.Exec(ctx, `INSERT INTO identity.customer (id, phone) VALUES ($1, $2)`, cid, "+84"+cid[:9])
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO orders (id, code, customer_id, event_id, show_id, status, hold_id,
        subtotal_amount, total_amount, pricing_snapshot, expires_at, admission_jti)
      VALUES ($1, $2, $3, $4, $5, $6, $7, 100, 100, '{}', $8, $9)`,
		oid, "C"+oid[:8], cid, s.EventID, s.ShowID, o.OrderStatus, hid, exp, jti)
	require.NoError(t, err)
	var ended any
	if o.HoldStatus != "ACTIVE" {
		ended = time.Now()
	}
	_, err = pool.Exec(ctx, `INSERT INTO hold (id, order_id, show_id, customer_id, status, expires_at, total_qty, ended_at)
      VALUES ($1, $2, $3, $4, $5, $6, 1, $7)`, hid, oid, s.ShowID, cid, o.HoldStatus, exp, ended)
	require.NoError(t, err)
	// the same order as commerce's events build the projection: order.created, then its end if it ended
	require.NoError(t, ApplyCarriedCreated(ctx, pool, CarriedCreated{OrderID: oid, EventID: s.EventID, Jti: o.Jti, HoldExpiresAt: exp}))
	if o.OrderStatus != CarriedPending {
		require.NoError(t, ApplyCarriedEnded(ctx, pool, oid, "", o.OrderStatus))
	}
	return oid, exp.UnixMilli()
}

type admissionOpts struct{ Released, Expired, Revoked bool }

func seedAdmission(t *testing.T, pool *pgxpool.Pool, sid, jti string, o admissionOpts) {
	t.Helper()
	now := time.Now()
	exp := now.Add(10 * time.Minute)
	var rel, rev any
	if o.Expired {
		exp = now.Add(-time.Minute)
	}
	if o.Released {
		rel = now
	}
	if o.Revoked {
		rev = now
	}
	_, err := pool.Exec(ctx, `INSERT INTO waiting_room_admission (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at, released_at, revoked_at)
      VALUES ($1, $2, $3, 1, 'k', 't', $4, $5, $6, $7)`, jti, sid, uuid.NewString(), now, exp, rel, rev)
	require.NoError(t, err)
}

func carriedIDs(rows []CarriedOrder) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.OrderID
	}
	slices.Sort(out)
	return out
}

func sorted(xs ...string) []string { slices.Sort(xs); return xs }

// TestCarriedOrders runs on both sources: the waitingroom.carried_order projection (WR_ORDER_EVENTS=kafka, the
// default) and commerce's hold / orders (outbox, the rollback); same orders, same answers.
func TestCarriedOrders(t *testing.T) {
	c := startPgCtx(t)
	for _, src := range []string{"projection", "commerce"} {
		t.Run(src, func(t *testing.T) {
			repo := NewRepo(c.pool)
			if src == "commerce" {
				repo.WithCommerceCarried()
			}
			testCarriedOrders(t, c, repo, src)
		})
	}
}

func resetCarried(t *testing.T, c *pgCtx) {
	t.Helper()
	c.truncateAll(t)
	_, err := c.pool.Exec(ctx, `TRUNCATE hold, orders, identity.customer, show, event, venue, category, waitingroom.carried_order CASCADE`)
	require.NoError(t, err)
}

func testCarriedOrders(t *testing.T, c *pgCtx, repo *Repo, src string) {
	reset := func(t *testing.T) { resetCarried(t, c) }

	t.Run("only PENDING_PAYMENT orders with a live ACTIVE hold and no admission, scored by the hold expiry", func(t *testing.T) {
		reset(t)
		s := seedCarriedShow(t, c.pool)
		carried, exp := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{})
		emptyJti, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{EmptyJti: true})
		liveSid := c.seedSession(t, "ACTIVE", s.EventID)
		liveJti := uuid.NewString()
		seedAdmission(t, c.pool, liveSid, liveJti, admissionOpts{})
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: liveJti}) // came through the queue
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{OrderStatus: "PAID", HoldStatus: "CONVERTED"}) // paid
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{OrderStatus: "EXPIRED", HoldStatus: "EXPIRED"})
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{OrderStatus: "CANCELLED", HoldStatus: "RELEASED"})
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{HoldTTL: -time.Second}) // hold past, sweeper not run yet

		rows, err := repo.CarriedOrders(ctx, s.EventID, liveSid)
		require.NoError(t, err)
		require.Equal(t, sorted(carried, emptyJti), carriedIDs(rows))
		for _, r := range rows {
			if r.OrderID == carried {
				require.Equal(t, exp, r.ExpiresAtMs)
			}
		}
	})

	// switch ON -> OFF -> ON: a buyer admitted in an earlier session still holds a PENDING_PAYMENT order with
	// that session's jti while the new session's `active` is empty, so that order must count as carried
	t.Run("carried unless its jti is a live admission of the current session", func(t *testing.T) {
		reset(t)
		s := seedCarriedShow(t, c.pool)
		s1 := c.seedSession(t, "ENDED", s.EventID)
		s2 := c.seedSession(t, "ACTIVE", s.EventID)
		oldJti, liveJti, relJti, expJti, revJti := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
		seedAdmission(t, c.pool, s1, oldJti, admissionOpts{})
		seedAdmission(t, c.pool, s2, liveJti, admissionOpts{})
		seedAdmission(t, c.pool, s2, relJti, admissionOpts{Released: true})
		seedAdmission(t, c.pool, s2, expJti, admissionOpts{Expired: true})
		seedAdmission(t, c.pool, s2, revJti, admissionOpts{Revoked: true})
		prev, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: oldJti})
		seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: liveJti}) // already an active member under its jti
		rel, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: relJti})
		exp, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: expJti})
		rev, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{Jti: revJti})

		rows, err := repo.CarriedOrders(ctx, s.EventID, s2)
		require.NoError(t, err)
		require.Equal(t, sorted(prev, rel, exp, rev), carriedIDs(rows))
	})

	t.Run("longest-lasting holds first, so past the cap those are the ones kept", func(t *testing.T) {
		reset(t)
		s := seedCarriedShow(t, c.pool)
		short, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{HoldTTL: time.Minute})
		long, _ := seedCarriedOrder(t, c.pool, s, carriedOrderOpts{HoldTTL: 20 * time.Minute})
		rows, err := repo.CarriedOrders(ctx, s.EventID, uuid.NewString())
		require.NoError(t, err)
		require.Equal(t, []string{long, short}, []string{rows[0].OrderID, rows[1].OrderID}, "ORDER BY expires_at DESC before LIMIT")
	})

	t.Run("event queue E counts only E's orders; main counts none (an event is gated only by its own queue)", func(t *testing.T) {
		reset(t)
		e, other := seedCarriedShow(t, c.pool), seedCarriedShow(t, c.pool)
		onE, _ := seedCarriedOrder(t, c.pool, e, carriedOrderOpts{})
		onOther, _ := seedCarriedOrder(t, c.pool, other, carriedOrderOpts{})
		ids := func(qid string) []string {
			rows, err := repo.CarriedOrders(ctx, qid, uuid.NewString())
			require.NoError(t, err)
			return carriedIDs(rows)
		}

		// main live, no event queue: main counts nothing ("" is main too)
		c.seedSession(t, "ACTIVE", core.MainQid)
		require.Empty(t, ids(core.MainQid))
		require.Empty(t, ids(""))
		require.Equal(t, []string{onE}, ids(e.EventID))

		// E gets its own queue (even scheduled): E counts E's order, main still none
		eSid := c.seedSession(t, "SCHEDULED", e.EventID)
		require.Empty(t, ids(core.MainQid))
		require.Equal(t, []string{onE}, ids(e.EventID))
		require.Equal(t, []string{onOther}, ids(other.EventID))

		// E's queue ended: main does not take E over
		_, err := c.pool.Exec(ctx, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, eSid)
		require.NoError(t, err)
		require.Empty(t, ids(core.MainQid))
	})

	t.Run("an invalid qid is an error, not a full scan", func(t *testing.T) {
		_, err := repo.CarriedOrders(ctx, "NOT-A-QID", uuid.NewString())
		require.Error(t, err)
	})

	// partial indexes over the in-flight rows only (orders_pending_expiry / hold_expiry_idx) and the unique
	// order_id / pkey lookups: no new index is needed, the query never reads paid or ended rows
	t.Run("the query is served by existing indexes", func(t *testing.T) {
		reset(t)
		s := seedCarriedShow(t, c.pool)
		for range 50 {
			seedCarriedOrder(t, c.pool, s, carriedOrderOpts{})
		}
		_, err := c.pool.Exec(ctx, `ANALYZE hold; ANALYZE orders; ANALYZE waitingroom.carried_order`)
		require.NoError(t, err)
		tx, err := c.pool.Begin(ctx)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `SET LOCAL enable_seqscan = off`)
		require.NoError(t, err)
		explain := func(sql string, args ...any) string {
			var plan string
			rows, err := tx.Query(ctx, `EXPLAIN `+sql, args...)
			require.NoError(t, err)
			for rows.Next() {
				var line string
				require.NoError(t, rows.Scan(&line))
				plan += line + "\n"
			}
			require.NoError(t, rows.Err())
			return plan
		}
		if src == "projection" {
			plan := explain(carriedProjSQL, s.EventID, uuid.NewString())
			require.NotContains(t, plan, "Seq Scan", plan)
			require.Contains(t, plan, "carried_order_live", plan)
			return
		}
		for _, plan := range []string{explain(carriedEventSQL, s.EventID, uuid.NewString())} {
			require.NotContains(t, plan, "Seq Scan", plan)
			require.True(t, strings.Contains(plan, "orders_pending_expiry") || strings.Contains(plan, "hold_expiry_idx"), plan)
		}
	})
}

// The projection's own rules: an end status is final (a replayed order.created does not revive the order, an end
// seen before its order.created leaves a tombstone), a redelivery changes nothing, the hold's expiry filters by
// itself, and the cleanup removes only what is past CarriedRetention.
func TestCarriedProjection(t *testing.T) {
	c := startPgCtx(t)
	repo := NewRepo(c.pool)
	resetCarried(t, c)
	ev, sid := uuid.NewString(), uuid.NewString()
	ids := func() []string {
		rows, err := repo.CarriedOrders(ctx, ev, sid)
		require.NoError(t, err)
		return carriedIDs(rows)
	}
	created := func(oid string, ttl time.Duration) {
		require.NoError(t, ApplyCarriedCreated(ctx, c.pool, CarriedCreated{OrderID: oid, EventID: ev, HoldExpiresAt: time.Now().Add(ttl)}))
	}
	live, paid, early, past := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	created(live, 10*time.Minute)
	created(live, 10*time.Minute) // redelivered
	created(paid, 10*time.Minute)
	require.NoError(t, ApplyCarriedEnded(ctx, c.pool, paid, ev, "PAID"))
	created(paid, 10*time.Minute) // a replayed order.created after the order.paid
	require.NoError(t, ApplyCarriedEnded(ctx, c.pool, early, "", "CANCELLED"))
	created(early, 10*time.Minute) // its order.created arrives after (a DLQ replay)
	created(past, -time.Second)    // hold expired, order.expired not seen yet
	require.Equal(t, []string{live}, ids())
	require.Error(t, ApplyCarriedEnded(ctx, c.pool, live, ev, CarriedPending))

	// the paid row stays PAID even if a CANCELLED comes later (only a pending row changes)
	require.NoError(t, ApplyCarriedEnded(ctx, c.pool, paid, ev, "CANCELLED"))
	var st string
	require.NoError(t, c.pool.QueryRow(ctx, `SELECT status FROM waitingroom.carried_order WHERE order_id = $1`, paid).Scan(&st))
	require.Equal(t, "PAID", st)

	_, err := c.pool.Exec(ctx, `UPDATE waitingroom.carried_order SET updated_at = now() - interval '9 days'`)
	require.NoError(t, err)
	n, err := CleanupCarried(ctx, c.pool)
	require.NoError(t, err)
	require.EqualValues(t, 3, n, "paid, early (ended) and past (pending, hold expired); live kept")
	require.Equal(t, []string{live}, ids())
}

// Plan ruling "carried-buyers query cost": with thousands of live admissions and carried orders the per-tick
// query stays on the index carried_order_live for the event's live rows, and the admission check (uuid = uuid,
// no text cast) is a primary-key probe or one hashed pass, never a scan per row.
func TestCarriedProjectionPlanAtScale(t *testing.T) {
	c := startPgCtx(t)
	resetCarried(t, c)
	ev := uuid.NewString()
	sid := c.seedSession(t, "ACTIVE", ev)
	for _, q := range []string{
		`INSERT INTO waiting_room_admission (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at)
		   SELECT gen_random_uuid(), '` + sid + `', gen_random_uuid(), g, 'k', 't', now(), now() + interval '10 minutes' FROM generate_series(1, 5000) g`,
		`INSERT INTO waitingroom.carried_order (order_id, event_id, admission_jti, expires_at, status)
		   SELECT gen_random_uuid(), '` + ev + `', a.jti, now() + interval '10 minutes', 'PENDING_PAYMENT' FROM waiting_room_admission a`,
		`INSERT INTO waitingroom.carried_order (order_id, event_id, expires_at, status)
		   SELECT gen_random_uuid(), CASE WHEN g % 2 = 0 THEN '` + ev + `'::uuid ELSE gen_random_uuid() END, now() + interval '10 minutes',
		          CASE WHEN g % 3 = 0 THEN 'PENDING_PAYMENT' ELSE 'PAID' END FROM generate_series(1, 20000) g`,
		`ANALYZE waiting_room_admission`, `ANALYZE waitingroom.carried_order`,
	} {
		_, err := c.pool.Exec(ctx, q)
		require.NoError(t, err)
	}
	rows, err := NewRepo(c.pool).CarriedOrders(ctx, ev, sid)
	require.NoError(t, err)
	// 5000 under a live admission of this session: not carried; 20000/6 rounded pending on ev without a jti
	require.Len(t, rows, 3333)

	var plan string
	prows, err := c.pool.Query(ctx, `EXPLAIN (ANALYZE, BUFFERS) `+carriedProjSQL, ev, sid)
	require.NoError(t, err)
	for prows.Next() {
		var line string
		require.NoError(t, prows.Scan(&line))
		plan += line + "\n"
	}
	require.NoError(t, prows.Err())
	t.Logf("carried per-tick plan (5000 admissions, 8333 live rows of the event, 25000 rows):\n%s", plan)
	require.Contains(t, plan, "carried_order_live", plan)
	// the admission check is either a primary-key probe per row or one hashed pass over the session's admissions,
	// never a scan per carried row
	require.True(t, strings.Contains(plan, "waiting_room_admission_pkey") || strings.Contains(plan, "hashed SubPlan"), plan)
	require.NotContains(t, plan, "Seq Scan on carried_order", plan)
}
