//go:build int

package controller

// Port of apps/queue/test/controller/order-consumer.int.test.ts. Spec 06 §7.6: order.paid frees the
// checkout slot (ZREM active jti + released_at); expired/cancelled do not.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

func TestOrderConsumer(t *testing.T) {
	e := startEnv(t)

	admitted := func(t *testing.T, sid string) (cid, jti string) {
		cid, jti = uuid.NewString(), uuid.NewString()
		exp := time.Now().UnixMilli() + 600_000
		require.NoError(t, e.repo.InsertAdmission(bg, pg.AdmissionRow{
			JTI: jti, SessionID: sid, CustomerID: cid, Seq: 1, KID: "k", Token: "jwt",
			RedeemedAt: time.Now().Add(-120 * time.Second), ExpiresAt: time.UnixMilli(exp),
		}))
		tok := "jwt"
		e.putEntry(t, cid, store.Entry{Seq: i64p(1), Status: core.EntryAdmitted, Jti: &jti, AdmExp: &exp, AdmJwt: &tok})
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Active, redis.Z{Score: float64(exp), Member: jti}).Err())
		return cid, jti
	}
	released := func(t *testing.T, jti string) *time.Time {
		var at *time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT released_at FROM waiting_room_admission WHERE jti = $1`, jti).Scan(&at))
		return at
	}
	inActive := func(t *testing.T, jti string) bool {
		_, err := e.rdb.ZScore(bg, e.k.Active, jti).Result()
		if errors.Is(err, redis.Nil) {
			return false
		}
		require.NoError(t, err)
		return true
	}
	// cursor returns last_id, or nil when the consumer has no cursor row
	cursor := func(t *testing.T) *string {
		var id *string
		err := e.pool.QueryRow(bg, `SELECT last_id FROM waiting_room_outbox_cursor WHERE consumer = 'waiting-room'`).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		require.NoError(t, err)
		return id
	}
	insertEvent := func(t *testing.T, typ string, payload any) string {
		id, err := adapters.InsertOrderEvent(bg, e.pool, typ, payload, "")
		require.NoError(t, err)
		return id
	}
	exec := func(t *testing.T, sql string, args ...any) {
		_, err := e.pool.Exec(bg, sql, args...)
		require.NoError(t, err)
	}
	makeConsumer := func(t *testing.T, isLeader func() bool) *OrderConsumer {
		if isLeader == nil {
			isLeader = func() bool { return true }
		}
		c := NewOrderConsumer(OrderConsumerDeps{Stores: store.NewRegistry(e.rdb), Repo: e.srp, Source: adapters.NewPgOutboxSource(e.pool), IsLeader: isLeader})
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(bg, 5*time.Second)
			defer cancel()
			require.NoError(t, c.Stop(ctx))
		})
		return c
	}
	poll := func(t *testing.T, c *OrderConsumer) int {
		n, err := c.PollOnce(bg)
		require.NoError(t, err)
		return n
	}
	waitFor := func(t *testing.T, d time.Duration, cond func() bool) time.Duration {
		start := time.Now()
		for time.Since(start) < d {
			if cond() {
				return time.Since(start)
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("condition not met within %s", d)
		return 0
	}

	e.run(t, "order.paid outbox row → active slot released within 2s; order.expired does NOT release", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		paidCid, paidJti := admitted(t, sid)
		otherCid, otherJti := admitted(t, sid)
		makeConsumer(t, nil).Start(bg)
		insertEvent(t, "order.expired", map[string]any{"customerId": otherCid, "orderId": uuid.NewString()})
		insertEvent(t, "order.cancelled", map[string]any{"customerId": otherCid, "orderId": uuid.NewString()})
		insertEvent(t, "order.paid", map[string]any{"customerId": paidCid, "orderId": uuid.NewString(), "admissionJti": paidJti})
		took := waitFor(t, 2*time.Second, func() bool { return !inActive(t, paidJti) && released(t, paidJti) != nil })
		require.Less(t, took, 2*time.Second)
		require.True(t, inActive(t, otherJti))
		require.Nil(t, released(t, otherJti))
		// GO-API-106: the paid admission is ended: USED_UP (the buyer joins again to buy more), its token revoked
		en, err := e.st.GetEntry(bg, paidCid)
		require.NoError(t, err)
		require.Equal(t, core.EntryUsedUp, en.Status)
		require.EqualValues(t, 1, e.rdb.Exists(bg, e.k.RvJti(paidJti)).Val())
		require.Zero(t, e.rdb.Exists(bg, e.k.RvJti(otherJti)).Val())
		require.Zero(t, e.rdb.Exists(bg, e.k.RvCid(paidCid)).Val())
		other, err := e.st.GetEntry(bg, otherCid)
		require.NoError(t, err)
		require.Equal(t, core.EntryAdmitted, other.Status)
		require.NotNil(t, cursor(t))
	})

	e.run(t, "processes each event once: the cursor advances with markReleased; a restart does not reprocess", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		cid, jti := admitted(t, sid)
		c1 := makeConsumer(t, nil)
		insertEvent(t, "order.paid", map[string]any{"customerId": cid})
		exec(t, `UPDATE commerce.outbox SET created_at = now() - interval '5 seconds'`)
		require.Equal(t, 1, poll(t, c1))
		require.Equal(t, 0, poll(t, c1))
		first := released(t, jti)
		require.NotNil(t, first)
		e.srp.reset()
		c2 := makeConsumer(t, nil)
		require.Equal(t, 0, poll(t, c2))
		require.Equal(t, 0, e.srp.count("MarkReleasedAndAdvance"))
		require.True(t, released(t, jti).Equal(*first))
	})

	e.run(t, "a failed PG transaction keeps the cursor (retried later; ZREM is idempotent)", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		cid, jti := admitted(t, sid)
		c := makeConsumer(t, nil)
		insertEvent(t, "order.paid", map[string]any{"customerId": cid})
		exec(t, `UPDATE commerce.outbox SET created_at = now() - interval '5 seconds'`)
		e.srp.fail(1, "MarkReleasedAndAdvance")
		_, err := c.PollOnce(bg)
		require.ErrorIs(t, err, errPgDown)
		require.Nil(t, cursor(t))
		require.Equal(t, 1, poll(t, c))
		require.NotNil(t, released(t, jti))
	})

	e.run(t, "a row committed late, with created_at older than the cursor, is still released (30 s overlap re-read)", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		xc, _ := admitted(t, sid)
		yc, yj := admitted(t, sid)
		c := makeConsumer(t, nil)
		insertEvent(t, "order.paid", map[string]any{"customerId": xc})
		exec(t, `UPDATE commerce.outbox SET created_at = now() - interval '5 seconds'`)
		require.Equal(t, 1, poll(t, c))
		// y's order transaction began before x's (created_at = its start) but commits only now
		late := insertEvent(t, "order.paid", map[string]any{"customerId": yc})
		exec(t, `UPDATE commerce.outbox SET created_at = now() - interval '20 seconds' WHERE id = $1`, late)
		poll(t, c)
		require.False(t, inActive(t, yj))
		require.NotNil(t, released(t, yj))
		// beyond the 30 s overlap it is out of reach (documented limit)
		zc, zj := admitted(t, sid)
		lost := insertEvent(t, "order.paid", map[string]any{"customerId": zc})
		exec(t, `UPDATE commerce.outbox SET created_at = now() - interval '60 seconds' WHERE id = $1`, lost)
		poll(t, c)
		require.Nil(t, released(t, zj))
	})

	e.run(t, "the overlap never releases an admission redeemed after the payment (the customer re-joined)", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		xc, xj := admitted(t, sid)
		c := makeConsumer(t, nil)
		insertEvent(t, "order.paid", map[string]any{"customerId": xc})
		exec(t, `UPDATE commerce.outbox SET created_at = now() - interval '5 seconds'`)
		require.Equal(t, 1, poll(t, c))
		// a second admission after the paid order: the next polls re-read that order, but must not free this one
		exec(t, `UPDATE waiting_room_admission SET seq = 0 WHERE jti = $1`, xj)
		jti2 := uuid.NewString()
		exp := time.Now().UnixMilli() + 600_000
		require.NoError(t, e.repo.InsertAdmission(bg, pg.AdmissionRow{
			JTI: jti2, SessionID: sid, CustomerID: xc, Seq: 1, KID: "k", Token: "jwt2", RedeemedAt: time.Now(), ExpiresAt: time.UnixMilli(exp),
		}))
		tok := "jwt2"
		e.putEntry(t, xc, store.Entry{Seq: i64p(1), Status: core.EntryAdmitted, Jti: &jti2, AdmExp: &exp, AdmJwt: &tok})
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Active, redis.Z{Score: float64(exp), Member: jti2}).Err())
		require.Equal(t, 0, poll(t, c))
		require.True(t, inActive(t, jti2))
		require.Nil(t, released(t, jti2))
		require.Zero(t, e.rdb.Exists(bg, e.k.RvJti(jti2)).Val())
		require.Equal(t, core.EntryAdmitted, e.entry(t, xc).Status)
	})

	e.run(t, "ZREM only when e:{cid}.jti matches; unknown customers just advance the cursor", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		xc, xj := admitted(t, sid)
		require.NoError(t, e.rdb.HSet(bg, e.k.Entry(xc), "jti", uuid.NewString()).Err()) // entry moved on to another admission
		c := makeConsumer(t, nil)
		insertEvent(t, "order.paid", map[string]any{"customerId": xc})
		insertEvent(t, "order.paid", map[string]any{"customerId": uuid.NewString()})
		insertEvent(t, "order.paid", map[string]any{"nonsense": true})
		exec(t, `UPDATE commerce.outbox SET created_at = now() - interval '5 seconds'`)
		require.Equal(t, 3, poll(t, c))
		require.True(t, inActive(t, xj))
		require.NotNil(t, released(t, xj))
		// a no-jti event only frees the slot: no rv, the entry (now on another admission) is untouched
		require.Zero(t, e.rdb.Exists(bg, e.k.RvJti(xj)).Val())
		en, err := e.st.GetEntry(bg, xc)
		require.NoError(t, err)
		require.Equal(t, core.EntryAdmitted, en.Status)
		require.Zero(t, e.rdb.Exists(bg, e.k.RvJti(*en.Jti)).Val())
	})

	e.run(t, "only polls while leader", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		xc, xj := admitted(t, sid)
		var leader atomic.Bool
		makeConsumer(t, leader.Load).Start(bg)
		insertEvent(t, "order.paid", map[string]any{"customerId": xc})
		time.Sleep(1_500 * time.Millisecond)
		require.True(t, inActive(t, xj))
		leader.Store(true)
		waitFor(t, 2*time.Second, func() bool { return !inActive(t, xj) })
	})

	e.run(t, "createController runs it in the controller lifecycle: consumes once the controller leads, stops with it", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		xc, xj := admitted(t, sid)
		require.NoError(t, e.rdb.Set(bg, e.k.Leader, "someone-else", 1_500*time.Millisecond).Err()) // another leader for a moment
		ctl, err := NewRole(RoleOptions{
			Redis: e.rdb, Pool: e.pool, Metrics: &adapters.DevMetrics{}, ID: "ctl-orders", OrderEventsMode: OrderEventsOutbox,
			Opening: &fakeOpening{}, Recovery: &fakeRecovery{}, Logger: discardLogger(),
		})
		require.NoError(t, err)
		require.NoError(t, ctl.Start(bg))
		defer func() {
			ctx, cancel := context.WithTimeout(bg, 5*time.Second)
			defer cancel()
			require.NoError(t, ctl.Stop(ctx))
		}()
		insertEvent(t, "order.paid", map[string]any{"customerId": xc})
		time.Sleep(time.Second)
		require.False(t, ctl.IsLeader())
		require.True(t, inActive(t, xj))
		waitFor(t, 4*time.Second, func() bool { return ctl.IsLeader() && !inActive(t, xj) })
	})
}

// TestOrderConsumerReleasesAcrossQueues: one consumer (one cursor) serves every queue: an order.paid frees
// the slot in the queue of the admission's session (main or an event's own queue).
func TestOrderConsumerReleasesAcrossQueues(t *testing.T) {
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
	for _, p := range []map[string]any{{"customerId": mc}, {"customerId": ec, "admissionJti": ej}} {
		_, err := adapters.InsertOrderEvent(bg, e.pool, "order.paid", p, "")
		require.NoError(t, err)
	}
	_, err = e.pool.Exec(bg, `UPDATE commerce.outbox SET created_at = now() - interval '5 seconds'`)
	require.NoError(t, err)

	c := NewOrderConsumer(OrderConsumerDeps{Stores: reg, Repo: e.srp, Source: adapters.NewPgOutboxSource(e.pool),
		IsLeader: func() bool { return true }})
	n, err := c.PollOnce(bg)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.False(t, inActive(t, "main", mj))
	require.False(t, inActive(t, ev, ej))
	require.True(t, inActive(t, ev, keepJ))
	var released int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM waiting_room_admission WHERE released_at IS NOT NULL`).Scan(&released))
	require.Equal(t, 2, released)
	var consumers int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM waiting_room_outbox_cursor`).Scan(&consumers))
	require.Equal(t, 1, consumers)
}

// TestRoleWiringPerQueue: under WR_ORDER_EVENTS=outbox only the main role carries the OrderConsumer; every role reads the global
// writer lag (wr:main:writerLag) and shares the process's stores.
func TestRoleWiringPerQueue(t *testing.T) {
	e := startEnv(t)
	reg := store.NewRegistry(e.rdb)
	ev := uuid.NewString()
	mk := func(qid string, mode OrderEvents) *Controller {
		c, err := NewRole(RoleOptions{Redis: e.rdb, Pool: e.pool, Metrics: &adapters.DevMetrics{}, Qid: qid, Stores: reg,
			Logger: discardLogger(), OrderEventsMode: mode})
		require.NoError(t, err)
		return c
	}
	// WR_ORDER_EVENTS=kafka (the default): no poller at all, cmd/queue runs the consumer group
	require.Empty(t, mk(core.MainQid, "").sidecars)
	require.Empty(t, mk(core.MainQid, OrderEventsKafka).sidecars)
	m, x := mk(core.MainQid, OrderEventsOutbox), mk(ev, OrderEventsOutbox)
	require.Len(t, m.sidecars, 1)
	require.IsType(t, &OrderConsumer{}, m.sidecars[0])
	require.Empty(t, x.sidecars)
	require.Same(t, reg.For(ev), x.store)
	require.Same(t, reg.For(core.MainQid), x.lag)
	require.Same(t, reg.For(core.MainQid), m.lag)
}

// TestOrderConsumerReleasesOnlyThePaidAdmission: a buyer admitted in two event queues who pays an E order
// (payload.admissionJti = E's jti) is released in E only; F keeps the slot (the buyer can still check out
// there). A payload without admissionJti falls back to the customer match, in main only (as before).
func TestOrderConsumerReleasesOnlyThePaidAdmission(t *testing.T) {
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

	for _, p := range []map[string]any{
		{"customerId": buyer, "admissionJti": ej},
		{"customerId": mainBuyer, "admissionJti": nil}, // no admission: today's customer match, main only
	} {
		_, err := adapters.InsertOrderEvent(bg, e.pool, "order.paid", p, "")
		require.NoError(t, err)
	}
	_, err := e.pool.Exec(bg, `UPDATE commerce.outbox SET created_at = now() - interval '5 seconds'`)
	require.NoError(t, err)

	c := NewOrderConsumer(OrderConsumerDeps{Stores: reg, Repo: e.srp, Source: adapters.NewPgOutboxSource(e.pool),
		IsLeader: func() bool { return true }})
	n, err := c.PollOnce(bg)
	require.NoError(t, err)
	require.Equal(t, 2, n)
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
	_, err = adapters.InsertOrderEvent(bg, e.pool, "order.paid", map[string]any{"customerId": other}, "")
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `UPDATE commerce.outbox SET created_at = now() - interval '2 seconds' WHERE payload->>'customerId' = $1`, other)
	require.NoError(t, err)
	_, err = c.PollOnce(bg)
	require.NoError(t, err)
	require.True(t, inActive(t, E, oj))
	require.Nil(t, releasedAt(t, oj))
}

// TestPaidEndsAdmission (GO-API-106): "A vào mua, thanh toán xong nếu thoát ra thì vẫn xếp hàng lại". maxActive 1;
// both order.paid paths (the outbox poller and the Kafka OrderSink). A pays → A's admission is ended: rv:{jti}
// for its remaining lifetime, out of `active`, entry USED_UP, PG released_at + revoked_at (jti only, no customer
// revocation). B (called, refused CHECKOUT_FULL while A held the slot) redeems at once. A joins again and gets a
// new number at the back; A is admitted only once B's slot frees too.
func TestPaidEndsAdmission(t *testing.T) {
	e := startEnv(t)
	paths := map[string]func(t *testing.T, cid, jti string){
		"outbox": func(t *testing.T, cid, jti string) {
			_, err := adapters.InsertOrderEvent(bg, e.pool, "order.paid", map[string]any{"customerId": cid, "admissionJti": jti}, "")
			require.NoError(t, err)
			src := adapters.NewPgOutboxSource(e.pool)
			src.SettleMs = 0
			c := NewOrderConsumer(OrderConsumerDeps{Stores: store.NewRegistry(e.rdb), Repo: e.srp, Source: src,
				IsLeader: func() bool { return true }})
			_, err = c.PollOnce(bg)
			require.NoError(t, err)
		},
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
// as before GO-API-106 (ZREM + released_at), but no rv:{jti}, no revoked_at, the entry stays ADMITTED. Both paths.
func TestPaidWithoutJtiOnlyFreesTheSlot(t *testing.T) {
	e := startEnv(t)
	paths := map[string]func(t *testing.T, cid string){
		"outbox": func(t *testing.T, cid string) {
			_, err := adapters.InsertOrderEvent(bg, e.pool, "order.paid", map[string]any{"customerId": cid, "orderId": uuid.NewString()}, "")
			require.NoError(t, err)
			src := adapters.NewPgOutboxSource(e.pool)
			src.SettleMs = 0
			c := NewOrderConsumer(OrderConsumerDeps{Stores: store.NewRegistry(e.rdb), Repo: e.srp, Source: src,
				IsLeader: func() bool { return true }})
			_, err = c.PollOnce(bg)
			require.NoError(t, err)
		},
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
// rv:{jti}, entry USED_UP, PG revoked_at. Both paths; the outbox poll also re-reads both events in its overlap.
func TestNamedPaymentAfterSlotOnlyRelease(t *testing.T) {
	e := startEnv(t)
	outbox := func(t *testing.T, cid, jti string) {
		p := map[string]any{"customerId": cid, "orderId": uuid.NewString()}
		if jti != "" {
			p["admissionJti"] = jti
		}
		_, err := adapters.InsertOrderEvent(bg, e.pool, "order.paid", p, "")
		require.NoError(t, err)
		src := adapters.NewPgOutboxSource(e.pool)
		src.SettleMs = 0
		c := NewOrderConsumer(OrderConsumerDeps{Stores: store.NewRegistry(e.rdb), Repo: e.srp, Source: src,
			IsLeader: func() bool { return true }})
		_, err = c.PollOnce(bg)
		require.NoError(t, err)
	}
	sinkPay := func(t *testing.T, cid, jti string) {
		sink := NewOrderSink(OrderSinkDeps{Stores: store.NewRegistry(e.rdb), Repo: e.repo})
		require.NoError(t, sink.OrderPaid(bg, adapters.OrderPaidEvent{OrderID: uuid.NewString(), CustomerID: cid,
			EventID: uuid.NewString(), Jti: jti, OccurredAt: time.Now()}))
	}
	for name, pay := range map[string]func(t *testing.T, cid, jti string){"outbox": outbox, "kafka sink": sinkPay} {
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
