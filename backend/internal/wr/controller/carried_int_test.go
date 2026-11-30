//go:build int

package controller

// Buyers already in the checkout when the queue goes live (spec 06 §6, plan 2026-11-29 "Count Buyers
// Already Inside", Review Focus 1, 3, 4, 5; focus 2 is internal/orders TestCarriedBuyerAtGoLive).

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

type cShow struct{ EventID, ShowID string }

// seedCShow: a show of a new event (not the queue under test).
func (e *env) seedCShow(t *testing.T) cShow { return e.seedCShowOf(t, uuid.NewString()) }

// gatedShow: a show of the event whose queue is under test (e.qid): the only event it covers.
func (e *env) gatedShow(t *testing.T) cShow { return e.seedCShowOf(t, e.qid) }

func (e *env) seedCShowOf(t *testing.T, eventID string) cShow {
	t.Helper()
	var s cShow
	var cat, venue string
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO category (name) VALUES ('Nhạc') RETURNING id::text`).Scan(&cat))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO venue (name, province_code) VALUES ('Nhà hát', '79') RETURNING id::text`).Scan(&venue))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO event (id, slug, title, category_id, organizer_name, status)
      VALUES ($1, $2, 'Đêm nhạc', $3, 'BTC', 'ON_SALE') RETURNING id::text`, eventID, "carried-"+uuid.NewString()[:8], cat).Scan(&s.EventID))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      VALUES ($1, $2, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING id::text`,
		s.EventID, venue).Scan(&s.ShowID))
	return s
}

// seedCOrder: a PENDING_PAYMENT order on s with an ACTIVE hold expiring in ttl; jti "" = made while the
// waiting room was off (a carried buyer).
func (e *env) seedCOrder(t *testing.T, s cShow, ttl time.Duration, jti string) string {
	t.Helper()
	cid, oid, hid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	var j any
	if jti != "" {
		j = jti
	}
	exp := time.Now().Add(ttl)
	_, err := e.pool.Exec(bg, `INSERT INTO identity.customer (id, phone) VALUES ($1, $2)`, cid, "+84"+cid[:9])
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `INSERT INTO orders (id, code, customer_id, event_id, show_id, status, hold_id,
        subtotal_amount, total_amount, pricing_snapshot, expires_at, admission_jti)
      VALUES ($1, $2, $3, $4, $5, 'PENDING_PAYMENT', $6, 100, 100, '{}', $7, $8)`,
		oid, "C"+oid[:8], cid, s.EventID, s.ShowID, hid, exp, j)
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `INSERT INTO hold (id, order_id, show_id, customer_id, expires_at, total_qty)
      VALUES ($1, $2, $3, $4, $5, 1)`, hid, oid, s.ShowID, cid, exp)
	require.NoError(t, err)
	// its order.created, as the waitingroom.orders consumer applies it (WR_ORDER_EVENTS=kafka: the controller
	// reads the projection)
	require.NoError(t, pg.ApplyCarriedCreated(bg, e.pool, pg.CarriedCreated{OrderID: oid, EventID: s.EventID, Jti: jti, HoldExpiresAt: exp}))
	return oid
}

// finishOrder ends a carried order as the checkout does: PAID (hold CONVERTED) or CANCELLED / EXPIRED
// (hold RELEASED / EXPIRED).
func (e *env) finishOrder(t *testing.T, oid, orderStatus, holdStatus string) {
	t.Helper()
	_, err := e.pool.Exec(bg, `UPDATE orders SET status = $2 WHERE id = $1`, oid, orderStatus)
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `UPDATE hold SET status = $2, ended_at = now() WHERE order_id = $1`, oid, holdStatus)
	require.NoError(t, err)
	require.NoError(t, pg.ApplyCarriedEnded(bg, e.pool, oid, "", orderStatus)) // order.paid / cancelled / expired
}

func (e *env) runCarried(t *testing.T, name string, fn func(t *testing.T)) {
	e.run(t, name, func(t *testing.T) {
		_, err := e.pool.Exec(bg, `TRUNCATE hold, orders, identity.customer, show, event, venue, category, waitingroom.carried_order CASCADE`)
		require.NoError(t, err)
		fn(t)
	})
}

// carriedOf: the carry: members of a queue's `active`, sorted. It also checks the companion zset
// `carried` holds exactly the same members with the same scores.
func (e *env) carriedOf(t *testing.T, k core.Keys) []string {
	t.Helper()
	var out []string
	inActive := map[string]float64{}
	for _, z := range e.rdb.ZRangeWithScores(bg, k.Active, 0, -1).Val() {
		if m := z.Member.(string); strings.HasPrefix(m, store.CarryPrefix) {
			out = append(out, strings.TrimPrefix(m, store.CarryPrefix))
			inActive[m] = z.Score
		}
	}
	inCarried := map[string]float64{}
	for _, z := range e.rdb.ZRangeWithScores(bg, k.Carried, 0, -1).Val() {
		inCarried[z.Member.(string)] = z.Score
	}
	require.Equal(t, inActive, inCarried, "`carried` mirrors the carry: members of `active`")
	slices.Sort(out)
	return out
}

// seedAdmission: a live (unreleased, unrevoked, unexpired) admission row of session sid.
func (e *env) seedAdmission(t *testing.T, sid, jti string) {
	t.Helper()
	_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_admission (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at)
      VALUES ($1, $2, $3, 1, 'k', 't', now(), now() + interval '1 hour')`, jti, sid, uuid.NewString())
	require.NoError(t, err)
}

func sortedIDs(xs ...string) []string { slices.Sort(xs); return xs }

func zmem(score float64, m string) redis.Z { return redis.Z{Score: score, Member: m} }

// called puts customers c1..cn at seq 1..n with serving = issued = n, so each can redeem.
func (e *env) calledN(t *testing.T, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		e.putEntry(t, fmt.Sprintf("c%d", i), store.Entry{Seq: i64p(int64(i))})
	}
	e.setIssued(t, int64(n))
	e.setServing(t, int64(n))
}

func (e *env) redeemAs(t *testing.T, st *store.Store, i int) store.RedeemOutcome {
	t.Helper()
	r, err := st.Redeem(bg, fmt.Sprintf("c%d", i), int64(i), uuid.NewString())
	require.NoError(t, err)
	return r
}

func requireFull(t *testing.T, r store.RedeemOutcome) {
	t.Helper()
	require.Equal(t, store.RedeemError, r.Kind, "%+v", r)
	require.Equal(t, core.ErrBusy, r.Code)
	require.Equal(t, "CHECKOUT_FULL", r.Details["reason"])
}

// The queue under test is an event's (E): an event is gated only by its own queue, so only E's queue
// counts E's carried buyers; main counts none.
func TestCarriedBuyers(t *testing.T) {
	e := startEnvQid(t, uuid.NewString())

	// Review Focus 1
	e.runCarried(t, "maxActive 3 with 2 carried: one redeem, then CHECKOUT_FULL; a finished carried order frees its place within one tick", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(3)})
		sh := e.gatedShow(t)
		o1 := e.seedCOrder(t, sh, 10*time.Minute, "")
		o2 := e.seedCOrder(t, sh, 10*time.Minute, "")
		live := uuid.NewString()
		e.seedAdmission(t, sid, live)
		e.seedCOrder(t, sh, 10*time.Minute, live) // came through this queue: its admission counts, not the order
		e.calledN(t, 3)
		hn := e.makeController(t, t0+10_000)

		r := hn.tick(t)
		require.EqualValues(t, 2, r.Carried)
		require.Equal(t, sortedIDs(o1, o2), e.carriedOf(t, e.k))
		require.Equal(t, store.RedeemReserved, e.redeemAs(t, e.st, 1).Kind)
		requireFull(t, e.redeemAs(t, e.st, 2))
		c, err := e.st.Counters(bg)
		require.NoError(t, err)
		require.Equal(t, [3]int64{3, 2, 1}, [3]int64{c.ActiveCount, c.Carried, c.Admitted()})

		e.finishOrder(t, o1, "PAID", "CONVERTED")
		require.EqualValues(t, 1, hn.ticks(t, 1).Carried)
		require.Equal(t, store.RedeemReserved, e.redeemAs(t, e.st, 2).Kind)
		requireFull(t, e.redeemAs(t, e.st, 3))

		e.finishOrder(t, o2, "CANCELLED", "RELEASED")
		require.EqualValues(t, 0, hn.ticks(t, 1).Carried)
		require.Empty(t, e.carriedOf(t, e.k))
		require.Equal(t, store.RedeemReserved, e.redeemAs(t, e.st, 3).Kind)
	})

	// switch ON -> OFF -> ON: the buyers the first session admitted still hold PENDING_PAYMENT orders under its
	// jti while the new session's `active` starts empty; they count as carried, so 2x maxActive never buy at once
	e.runCarried(t, "an order under an earlier session's jti counts as carried in the new session", func(t *testing.T) {
		s1 := e.insertSession(t, sessOver{State: "ENDED"})
		old := uuid.NewString()
		e.seedAdmission(t, s1, old)
		e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(3), Epoch: 8})
		o := e.seedCOrder(t, e.gatedShow(t), 10*time.Minute, old)
		hn := e.makeController(t, t0+10_000)
		require.EqualValues(t, 1, hn.tick(t).Carried)
		require.Equal(t, []string{o}, e.carriedOf(t, e.k))
	})

	e.runCarried(t, "more carried than maxActive: nobody is admitted until enough of them finish (none is cancelled)", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(3)})
		sh := e.gatedShow(t)
		var os []string
		for range 4 {
			os = append(os, e.seedCOrder(t, sh, 10*time.Minute, ""))
		}
		e.calledN(t, 1)
		hn := e.makeController(t, t0+10_000)
		require.EqualValues(t, 4, hn.tick(t).Carried)
		requireFull(t, e.redeemAs(t, e.st, 1))
		e.finishOrder(t, os[0], "EXPIRED", "EXPIRED")
		require.EqualValues(t, 3, hn.ticks(t, 1).Carried)
		requireFull(t, e.redeemAs(t, e.st, 1))
		e.finishOrder(t, os[1], "PAID", "CONVERTED")
		require.EqualValues(t, 2, hn.ticks(t, 1).Carried)
		require.Equal(t, store.RedeemReserved, e.redeemAs(t, e.st, 1).Kind)
		var pending int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM orders WHERE status = 'PENDING_PAYMENT'`).Scan(&pending))
		require.Equal(t, 2, pending, "the controller never touches the orders")
	})

	e.runCarried(t, "synced on the first tick of a scheduled session, before it can open", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "SCHEDULED", OpensAt: i64p(t0 + 30*minute)})
		o := e.seedCOrder(t, e.gatedShow(t), 10*time.Minute, "")
		hn := e.makeController(t, t0)
		r := hn.tick(t)
		require.Equal(t, core.StateOff, r.State)
		require.Equal(t, []string{o}, e.carriedOf(t, e.k))
	})

	e.runCarried(t, "a draining queue ends without waiting for the carried buyers, and the end clears them", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "DRAINING"})
		o := e.seedCOrder(t, e.gatedShow(t), 10*time.Minute, "")
		hn := e.makeController(t, t0+10_000)
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Active, zmem(float64(time.Now().Add(time.Hour).UnixMilli()), "jti-x")).Err())
		hn.tick(t)
		require.Equal(t, []string{o}, e.carriedOf(t, e.k))
		require.NoError(t, e.rdb.ZRem(bg, e.k.Active, "jti-x").Err()) // the last admission finishes
		r := hn.ticks(t, 1)
		require.Equal(t, "ENDED", e.pgSessionState(t, sid))
		require.EqualValues(t, 0, r.Carried)
		require.Empty(t, e.carriedOf(t, e.k), "the ending tick removes the carried members from both sets")
		require.Zero(t, e.rdb.Exists(bg, e.k.Carried).Val())
		hn.ticks(t, 1)
		require.Empty(t, e.carriedOf(t, e.k), "and they never come back once ENDED")
	})

	e.runCarried(t, "clearing the carried buyers fails at the end: PG still reaches ENDED, a later tick clears them", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "DRAINING"})
		o := e.seedCOrder(t, e.gatedShow(t), 10*time.Minute, "")
		hn := e.makeController(t, t0+10_000)
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Active, zmem(float64(time.Now().Add(time.Hour).UnixMilli()), "jti-x")).Err())
		hn.tick(t) // one admission left: still draining
		require.Equal(t, []string{o}, e.carriedOf(t, e.k))
		require.NoError(t, e.rdb.ZRem(bg, e.k.Active, "jti-x").Err())
		e.sst.fail(1, "ClearCarried")
		r := hn.ticks(t, 1)
		require.Equal(t, core.StateOff, r.State)
		require.Equal(t, "ENDED", e.pgSessionState(t, sid), "the PG write is never skipped by a failed clear")
		require.Equal(t, []string{o}, e.carriedOf(t, e.k), "the failed clear left them")
		hn.ticks(t, 1)
		require.Empty(t, e.carriedOf(t, e.k), "the next tick (no live session) clears them")
	})

	e.runCarried(t, "ended by admin (PG ENDED while ACTIVE): the next tick clears the carried members", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(3)})
		sh := e.gatedShow(t)
		o1, o2 := e.seedCOrder(t, sh, 10*time.Minute, ""), e.seedCOrder(t, sh, 10*time.Minute, "")
		e.calledN(t, 1)
		hn := e.makeController(t, t0+10_000)
		require.EqualValues(t, 2, hn.tick(t).Carried)
		require.Equal(t, store.RedeemReserved, e.redeemAs(t, e.st, 1).Kind)
		require.Equal(t, sortedIDs(o1, o2), e.carriedOf(t, e.k))
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, sid)
		require.NoError(t, err)
		hn.ticks(t, 1)
		require.Empty(t, e.carriedOf(t, e.k))
		require.EqualValues(t, 1, e.rdb.ZCard(bg, e.k.Active).Val(), "the admission stays")
	})

	// Review Focus 3 (GO-API-73): main covers no event any more
	e.runCarried(t, "E and main both live: E counts only E's orders; main counts none, not even an ungated event's", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(3)})
		ev, other := e.gatedShow(t), e.seedCShow(t)
		onE := e.seedCOrder(t, ev, 10*time.Minute, "")
		e.seedCOrder(t, other, 10*time.Minute, "")
		_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at,
            rate, max_active, created_by) VALUES ($1, 'main', 1, 'ACTIVE', $2, $3, 70, 3, $4)`,
			uuid.NewString(), time.UnixMilli(t0-15*minute), time.UnixMilli(t0), uuid.NewString())
		require.NoError(t, err)
		mSt := store.New(e.rdb, core.MainQid)
		require.NoError(t, e.rdb.Set(bg, mSt.K.Boot, "test-boot", 0).Err())

		he := e.makeController(t, t0+10_000)
		hm := e.makeController(t, t0+10_000, func(d *Deps) { d.Store, d.Qid, d.ID = mSt, core.MainQid, "ctl-main" })
		require.EqualValues(t, 1, he.tick(t).Carried)
		require.EqualValues(t, 0, hm.tick(t).Carried)
		require.Equal(t, []string{onE}, e.carriedOf(t, e.k))
		require.Empty(t, e.carriedOf(t, mSt.K))
	})

	// Review Focus 4
	e.runCarried(t, "new leader after Redis lost `active`: carried members back after one tick, no duplicates, admissions untouched", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(3)})
		sh := e.gatedShow(t)
		o1, o2 := e.seedCOrder(t, sh, 10*time.Minute, ""), e.seedCOrder(t, sh, 10*time.Minute, "")
		e.calledN(t, 1)
		ha := e.makeController(t, t0+10_000)
		ha.tick(t)
		require.Equal(t, store.RedeemReserved, e.redeemAs(t, e.st, 1).Kind)

		// lost from both (e.g. a partial restore): the next sync puts them back in both
		require.NoError(t, e.rdb.ZRem(bg, e.k.Active, store.CarryPrefix+o1, store.CarryPrefix+o2).Err())
		require.NoError(t, e.rdb.Del(bg, e.k.Carried).Err())
		require.NoError(t, e.rdb.Del(bg, e.k.Leader).Err())
		hb := e.makeController(t, t0+11_000, func(d *Deps) { d.ID = "ctl-B" })
		for range 3 {
			r := hb.ticks(t, 1)
			require.True(t, r.Leader)
			require.EqualValues(t, 2, r.Carried)
			require.Equal(t, sortedIDs(o1, o2), e.carriedOf(t, e.k))
			require.EqualValues(t, 3, e.rdb.ZCard(bg, e.k.Active).Val(), "2 carried + 1 admission, each once")
		}
	})

	e.runCarried(t, "Redis flushed: the recovery job puts the carried members back before the queue reopens, the tick keeps them", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(3)})
		sh := e.gatedShow(t)
		o1, o2 := e.seedCOrder(t, sh, 10*time.Minute, ""), e.seedCOrder(t, sh, 10*time.Minute, "")
		e.seedRedis(t, sid, core.StateActive, 3)
		e.flushAll(t)
		require.NoError(t, e.jobs().recovery.Run(bg, RecoveryBootMissing, jc()))
		require.Equal(t, core.StateActive, e.cfg(t).State)
		require.Equal(t, sortedIDs(o1, o2), e.carriedOf(t, e.k))
		hn := e.makeController(t, t0+10_000)
		r := hn.tick(t)
		require.True(t, r.Leader)
		require.EqualValues(t, 2, r.Carried)
		require.EqualValues(t, 2, e.rdb.ZCard(bg, e.k.Active).Val())
		require.Equal(t, sortedIDs(o1, o2), e.carriedOf(t, e.k))
	})

	// Review Focus 5
	e.runCarried(t, "PG down for longer than the hold: the carried member stays meanwhile, then drops by its score", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(1)})
		o := e.seedCOrder(t, e.gatedShow(t), 1500*time.Millisecond, "")
		e.calledN(t, 1)
		hn := e.makeController(t, t0+10_000)
		require.EqualValues(t, 1, hn.tick(t).Carried)

		e.srp.fail(-1, "LiveSession", "CarriedOrders")
		require.EqualValues(t, 1, hn.ticks(t, 1).Carried, "PG unreadable: the member already there is kept")
		require.Equal(t, []string{o}, e.carriedOf(t, e.k))
		requireFull(t, e.redeemAs(t, e.st, 1))

		time.Sleep(1600 * time.Millisecond) // the hold's expiry passes while PG is still down
		require.EqualValues(t, 0, hn.ticks(t, 1).Carried)
		require.Empty(t, e.carriedOf(t, e.k))
		require.Equal(t, store.RedeemReserved, e.redeemAs(t, e.st, 1).Kind)
		require.Positive(t, e.srp.count("CarriedOrders"))
	})
}
