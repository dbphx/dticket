//go:build int

package controller

// Port of apps/queue/test/controller/order-consumer.int.test.ts. Spec 06 §7.6: order.paid frees the
// checkout slot (ZREM active jti + released_at); expired/cancelled do not.

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// TestOrderSinkReleasesAcrossQueues: one sink serves every queue: an order.paid frees the slot in the queue of
// the admission's session (main or an event's own queue).
func TestOrderSinkReleasesAcrossQueues(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	reg := store.NewRegistry(e.rdb)
	ev := uuid.NewString()
	mainSid := e.insertSession(t, sessOver{State: "ACTIVE"})
	evRow, err := e.repo.CreateSession(bg, pg.NewSession{PrequeueAt: time.Now().Add(-time.Hour), OpensAt: time.Now().Add(-time.Minute),
		Rate: 5, CreatedBy: uuid.NewString(), QueueID: ev, EventID: &ev}, nil)
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ACTIVE' WHERE id = $1`, evRow.ID)
	require.NoError(t, err)

	admitted := func(t *testing.T, qid, sid string) (cid, jti string) {
		k := core.NewKeys(qid)
		cid, jti = uuid.NewString(), uuid.NewString()
		exp := time.Now().UnixMilli() + 600_000
		require.NoError(t, e.repo.InsertAdmission(bg, pg.AdmissionRow{
			JTI: jti, SessionID: sid, CustomerID: cid, Seq: 1, KID: "k", Token: "jwt",
			RedeemedAt: time.Now().Add(-120 * time.Second), ExpiresAt: time.UnixMilli(exp),
		}))
		tok := "jwt"
		require.NoError(t, e.rdb.HSet(bg, k.Entry(cid), store.EntryToHash(store.Entry{Seq: i64p(1), Status: core.EntryAdmitted,
			Jti: &jti, AdmExp: &exp, AdmJwt: &tok})).Err())
		require.NoError(t, e.rdb.ZAdd(bg, k.Active, redis.Z{Score: float64(exp), Member: jti}).Err())
		return cid, jti
	}
	inActive := func(t *testing.T, qid, jti string) bool {
		_, err := e.rdb.ZScore(bg, core.NewKeys(qid).Active, jti).Result()
		if errors.Is(err, redis.Nil) {
			return false
		}
		require.NoError(t, err)
		return true
	}
	mc, mj := admitted(t, "main", mainSid)
	ec, ej := admitted(t, ev, evRow.ID)
	_, keepJ := admitted(t, ev, evRow.ID) // not paid
	sink := NewOrderSink(OrderSinkDeps{Stores: reg, Repo: e.repo})
	for _, p := range [][2]string{{mc, ""}, {ec, ej}} {
		require.NoError(t, sink.OrderPaid(bg, adapters.OrderPaidEvent{OrderID: uuid.NewString(), CustomerID: p[0],
			EventID: uuid.NewString(), Jti: p[1], OccurredAt: time.Now()}))
	}
	require.False(t, inActive(t, "main", mj))
	require.False(t, inActive(t, ev, ej))
	require.True(t, inActive(t, ev, keepJ))
	var released int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM waiting_room_admission WHERE released_at IS NOT NULL`).Scan(&released))
	require.Equal(t, 2, released)
}

// TestRoleWiringPerQueue: no role carries an order poller (cmd/queue runs the waitingroom.orders consumer group);
// every role reads the global writer lag (wr:main:writerLag) and shares the process's stores.
func TestRoleWiringPerQueue(t *testing.T) {
	e := startEnv(t)
	reg := store.NewRegistry(e.rdb)
	ev := uuid.NewString()
	mk := func(qid string) *Controller {
		c, err := NewRole(RoleOptions{Redis: e.rdb, Pool: e.pool, Metrics: &adapters.DevMetrics{}, Qid: qid, Stores: reg,
			Logger: discardLogger()})
		require.NoError(t, err)
		return c
	}
	m, x := mk(core.MainQid), mk(ev)
	require.Empty(t, m.sidecars)
	require.Empty(t, x.sidecars)
	require.Same(t, reg.For(ev), x.store)
	require.Same(t, reg.For(core.MainQid), x.lag)
	require.Same(t, reg.For(core.MainQid), m.lag)
}

// TestOrderSinkReleasesOnlyThePaidAdmission: a buyer admitted in two event queues who pays an E order
// (payload.admissionJti = E's jti) is released in E only; F keeps the slot (the buyer can still check out
// there). A payload without admissionJti falls back to the customer match, in main only (as before).
func TestOrderSinkReleasesOnlyThePaidAdmission(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	reg := store.NewRegistry(e.rdb)
	evSession := func(ev string) string {
		row, err := e.repo.CreateSession(bg, pg.NewSession{PrequeueAt: time.Now().Add(-time.Hour), OpensAt: time.Now().Add(-time.Minute),
			Rate: 5, CreatedBy: uuid.NewString(), QueueID: ev, EventID: &ev}, nil)
		require.NoError(t, err)
		_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ACTIVE' WHERE id = $1`, row.ID)
		require.NoError(t, err)
		return row.ID
	}
	admit := func(t *testing.T, qid, sid, cid string) string {
		k := core.NewKeys(qid)
		jti := uuid.NewString()
		exp := time.Now().UnixMilli() + 600_000
		require.NoError(t, e.repo.InsertAdmission(bg, pg.AdmissionRow{
			JTI: jti, SessionID: sid, CustomerID: cid, Seq: 1, KID: "k", Token: "jwt",
			RedeemedAt: time.Now().Add(-120 * time.Second), ExpiresAt: time.UnixMilli(exp),
		}))
		tok := "jwt"
		require.NoError(t, e.rdb.HSet(bg, k.Entry(cid), store.EntryToHash(store.Entry{Seq: i64p(1), Status: core.EntryAdmitted,
			Jti: &jti, AdmExp: &exp, AdmJwt: &tok})).Err())
		require.NoError(t, e.rdb.ZAdd(bg, k.Active, redis.Z{Score: float64(exp), Member: jti}).Err())
		return jti
	}
	inActive := func(t *testing.T, qid, jti string) bool {
		_, err := e.rdb.ZScore(bg, core.NewKeys(qid).Active, jti).Result()
		if errors.Is(err, redis.Nil) {
			return false
		}
		require.NoError(t, err)
		return true
	}
	releasedAt := func(t *testing.T, jti string) *time.Time {
		var at *time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT released_at FROM waiting_room_admission WHERE jti = $1`, jti).Scan(&at))
		return at
	}
	E, F := uuid.NewString(), uuid.NewString()
	eSid, fSid := evSession(E), evSession(F)
	mainSid := e.insertSession(t, sessOver{State: "ACTIVE"})
	buyer := uuid.NewString()
	ej, fj := admit(t, E, eSid, buyer), admit(t, F, fSid, buyer)
	mainBuyer := uuid.NewString()
	mj := admit(t, "main", mainSid, mainBuyer)
	// a main admission of the same buyer: not touched by an order that names its E admission
	bmj := admit(t, "main", mainSid, buyer)

	sink := NewOrderSink(OrderSinkDeps{Stores: reg, Repo: e.repo})
	pay := func(cid, jti string) {
		require.NoError(t, sink.OrderPaid(bg, adapters.OrderPaidEvent{OrderID: uuid.NewString(), CustomerID: cid,
			EventID: uuid.NewString(), Jti: jti, OccurredAt: time.Now()}))
	}
	pay(buyer, ej)
	pay(mainBuyer, "") // no admission: the customer match, main only
	require.False(t, inActive(t, E, ej))
	require.NotNil(t, releasedAt(t, ej))
	require.True(t, inActive(t, F, fj), "F keeps the buyer's slot")
	require.Nil(t, releasedAt(t, fj))
	require.True(t, inActive(t, "main", bmj))
	require.Nil(t, releasedAt(t, bmj))
	require.False(t, inActive(t, "main", mj))
	require.NotNil(t, releasedAt(t, mj))

	// without admissionJti a customer's event-queue admission is never released (main only)
	other := uuid.NewString()
	oj := admit(t, E, eSid, other)
	pay(other, "")
	require.True(t, inActive(t, E, oj))
	require.Nil(t, releasedAt(t, oj))
}

// TestPaidEndsAdmission (GO-API-106): "A vào mua, thanh toán xong nếu thoát ra thì vẫn xếp hàng lại". maxActive 1;
// the Kafka OrderSink. A pays → A's admission is ended: rv:{jti}
// for its remaining lifetime, out of `active`, entry USED_UP, PG released_at + revoked_at (jti only, no customer
// revocation). B (called, refused CHECKOUT_FULL while A held the slot) redeems at once. A joins again and gets a
// new number at the back; A is admitted only once B's slot frees too.
func TestPaidEndsAdmission(t *testing.T) {
	e := startEnv(t)
	paths := map[string]func(t *testing.T, cid, jti string){
		"kafka sink": func(t *testing.T, cid, jti string) {
			sink := NewOrderSink(OrderSinkDeps{Stores: store.NewRegistry(e.rdb), Repo: e.repo})
			require.NoError(t, sink.OrderPaid(bg, adapters.OrderPaidEvent{OrderID: uuid.NewString(), CustomerID: cid,
				EventID: uuid.NewString(), Jti: jti, OccurredAt: time.Now()}))
		},
	}
	for name, pay := range paths {
		e.run(t, name, func(t *testing.T) {
			sid := e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(1)})
			e.seedRedis(t, sid, core.StateActive, 1)
			e.patchCfg(t, "maxActive", 1)
			a, b := uuid.NewString(), uuid.NewString()
			e.putEntry(t, a, store.Entry{Seq: i64p(1)})
			e.putEntry(t, b, store.Entry{Seq: i64p(2)})
			e.setIssued(t, 2)
			e.setServing(t, 2)
			e.setCeiling(t, 1_000)
			aj, _ := e.admit(t, sid, a, 1)
			rb, err := e.st.Redeem(bg, b, 2, uuid.NewString())
			require.NoError(t, err)
			requireFull(t, rb)

			time.Sleep(5 * time.Millisecond) // the payment is recorded after the redeem
			pay(t, a, aj)

			// A's admission is over
			en := e.entry(t, a)
			require.Equal(t, core.EntryUsedUp, en.Status)
			require.Equal(t, aj, *en.Jti)
			require.Zero(t, e.rdb.ZCard(bg, e.k.Active).Val())
			ttl := e.rdb.PTTL(bg, e.k.RvJti(aj)).Val()
			require.Greater(t, ttl, time.Minute, "rv:{jti} for the admission's remaining lifetime")
			require.Zero(t, e.rdb.Exists(bg, e.k.RvCid(a)).Val(), "never the customer")
			var released, revoked *time.Time
			require.NoError(t, e.pool.QueryRow(bg, `SELECT released_at, revoked_at FROM waiting_room_admission WHERE jti = $1`, aj).
				Scan(&released, &revoked))
			require.NotNil(t, released)
			require.NotNil(t, revoked)
			var rvRows int
			require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*)::int FROM waiting_room_revocation`).Scan(&rvRows))
			require.Zero(t, rvRows)

			// B takes the freed slot at once
			bj, _ := e.admit(t, sid, b, 2)

			// A comes back: a new number at the back (not the old admission handed back)
			r := e.join(t, a, i64p(1))
			require.Equal(t, store.JoinNew, r.Kind)
			require.EqualValues(t, 3, seqOf(t, r))
			e.setServing(t, 3)
			ra, err := e.st.Redeem(bg, a, 3, uuid.NewString())
			require.NoError(t, err)
			requireFull(t, ra) // B holds the only slot
			pay(t, b, bj)
			aj2, _ := e.admit(t, sid, a, 3)
			require.NotEqual(t, aj, aj2)
			require.Equal(t, core.EntryAdmitted, e.entry(t, a).Status)
			require.Zero(t, e.rdb.Exists(bg, e.k.RvJti(aj2)).Val(), "the new admission is live")
		})
	}
}

// TestPaidWithoutJtiOnlyFreesTheSlot (GO-API-106 review): an order.paid without admissionJti (a carried order made
// while the room was off) matches the customer's live admission in main redeemed before the payment, which may be
// a fresh admission the buyer took by queueing after making that order. It must not be ended: the slot is freed
// as before GO-API-106 (ZREM + released_at), but no rv:{jti}, no revoked_at, the entry stays ADMITTED.
func TestPaidWithoutJtiOnlyFreesTheSlot(t *testing.T) {
	e := startEnv(t)
	paths := map[string]func(t *testing.T, cid string){
		"kafka sink": func(t *testing.T, cid string) {
			sink := NewOrderSink(OrderSinkDeps{Stores: store.NewRegistry(e.rdb), Repo: e.repo})
			require.NoError(t, sink.OrderPaid(bg, adapters.OrderPaidEvent{OrderID: uuid.NewString(), CustomerID: cid,
				EventID: uuid.NewString(), OccurredAt: time.Now()}))
		},
	}
	for name, pay := range paths {
		e.run(t, name, func(t *testing.T) {
			sid := e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(1)})
			e.seedRedis(t, sid, core.StateActive, 1)
			e.patchCfg(t, "maxActive", 1)
			a := uuid.NewString()
			e.putEntry(t, a, store.Entry{Seq: i64p(1)})
			e.setIssued(t, 1)
			e.setServing(t, 1)
			e.setCeiling(t, 1_000)
			aj, _ := e.admit(t, sid, a, 1) // the fresh admission, taken after the carried order was made
			time.Sleep(5 * time.Millisecond)
			pay(t, a) // the old carried order, no admissionJti

			require.Zero(t, e.rdb.ZCard(bg, e.k.Active).Val(), "the slot is freed (as before)")
			require.Equal(t, core.EntryAdmitted, e.entry(t, a).Status)
			require.Zero(t, e.rdb.Exists(bg, e.k.RvJti(aj)).Val(), "the token lives on")
			var released, revoked *time.Time
			require.NoError(t, e.pool.QueryRow(bg, `SELECT released_at, revoked_at FROM waiting_room_admission WHERE jti = $1`, aj).
				Scan(&released, &revoked))
			require.NotNil(t, released)
			require.Nil(t, revoked)
		})
	}
}

// TestPaidThenRecovery (GO-API-106 review): the real WrRecoveryJob after a payment. PG has the admission released
// + revoked; the ticket row may still say ADMITTED (the Redis → PG ticket reconcile had not run yet). After a
// FLUSHALL and recovery: the entry is USED_UP (not a live admission handed back by join), rv:{jti} is restored
// from revoked_at, the jti is not in `active`, and the buyer joins again with a new number.
func TestPaidThenRecovery(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	sid := e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(1)})
	e.seedRedis(t, sid, core.StateActive, 3)
	require.NoError(t, e.repo.RaiseCeiling(bg, sid, 1_000))
	e.setCeiling(t, 1_000)
	a, b := uuid.NewString(), uuid.NewString()
	e.join(t, a, nil) // seq 1
	e.join(t, b, nil) // seq 2
	e.setServing(t, 2)
	aj, _ := e.admit(t, sid, a, 1)
	e.writeTickets(t, sid, []string{a, b}) // a's ticket row: ADMITTED
	time.Sleep(5 * time.Millisecond)
	sink := NewOrderSink(OrderSinkDeps{Stores: store.NewRegistry(e.rdb), Repo: e.repo})
	require.NoError(t, sink.OrderPaid(bg, adapters.OrderPaidEvent{OrderID: uuid.NewString(), CustomerID: a,
		EventID: uuid.NewString(), Jti: aj, OccurredAt: time.Now()}))

	e.flushAll(t)
	j := e.jobs()
	require.True(t, j.needed(t))
	require.NoError(t, j.recovery.Run(bg, RecoveryBootMissing, jc()))

	en := e.entry(t, a)
	require.NotNil(t, en)
	require.Equal(t, core.EntryUsedUp, en.Status)
	require.NotNil(t, e.get(t, e.k.RvJti(aj)), "rv:{jti} restored from revoked_at")
	require.Nil(t, e.get(t, e.k.RvCid(a)), "never the customer")
	_, err := e.rdb.ZScore(bg, e.k.Active, aj).Result()
	require.ErrorIs(t, err, redis.Nil, "the paid jti holds no slot")
	r := e.join(t, a, i64p(1))
	require.Equal(t, store.JoinNew, r.Kind)
	require.Greater(t, seqOf(t, r), int64(2))
}

// TestNamedPaymentAfterSlotOnlyRelease (GO-API-106 re-review N1): a no-jti payment (a carried order) frees the
// slot only (released_at, token alive); a later payment of an order that names that admission must still end it:
// rv:{jti}, entry USED_UP, PG revoked_at.
func TestNamedPaymentAfterSlotOnlyRelease(t *testing.T) {
	e := startEnv(t)
	sinkPay := func(t *testing.T, cid, jti string) {
		sink := NewOrderSink(OrderSinkDeps{Stores: store.NewRegistry(e.rdb), Repo: e.repo})
		require.NoError(t, sink.OrderPaid(bg, adapters.OrderPaidEvent{OrderID: uuid.NewString(), CustomerID: cid,
			EventID: uuid.NewString(), Jti: jti, OccurredAt: time.Now()}))
	}
	for name, pay := range map[string]func(t *testing.T, cid, jti string){"kafka sink": sinkPay} {
		e.run(t, name, func(t *testing.T) {
			sid := e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(1)})
			e.seedRedis(t, sid, core.StateActive, 1)
			a := uuid.NewString()
			e.putEntry(t, a, store.Entry{Seq: i64p(1)})
			e.setIssued(t, 1)
			e.setServing(t, 1)
			e.setCeiling(t, 1_000)
			aj, _ := e.admit(t, sid, a, 1)
			time.Sleep(5 * time.Millisecond)
			pay(t, a, "") // slot only
			require.Zero(t, e.rdb.ZCard(bg, e.k.Active).Val())
			require.Equal(t, core.EntryAdmitted, e.entry(t, a).Status)
			require.Zero(t, e.rdb.Exists(bg, e.k.RvJti(aj)).Val())

			time.Sleep(5 * time.Millisecond)
			pay(t, a, aj) // the order that names the admission
			require.Equal(t, core.EntryUsedUp, e.entry(t, a).Status)
			require.Greater(t, e.rdb.PTTL(bg, e.k.RvJti(aj)).Val(), time.Minute)
			require.Zero(t, e.rdb.ZCard(bg, e.k.Active).Val())
			var released, revoked *time.Time
			require.NoError(t, e.pool.QueryRow(bg, `SELECT released_at, revoked_at FROM waiting_room_admission WHERE jti = $1`, aj).
				Scan(&released, &revoked))
			require.NotNil(t, released)
			require.NotNil(t, revoked)
			require.Zero(t, e.rdb.Exists(bg, e.k.RvCid(a)).Val())
		})
	}
}
