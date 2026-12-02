//go:build int

package guard

// Task 10: an admission the buyer gave back (POST /wr/v1/release) is refused on POST /v1/me/orders,
// from Redis (rv:{jti}) and from PG alone (admission revoked_at) — and only that admission: the customer
// is not revoked, so a later admission of theirs passes.

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

func TestReleasedAdmission(t *testing.T) {
	e := startEnv(t)
	run := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) { e.reset(t); f(t) })
	}
	release := func(t *testing.T, sid string, a admission) {
		t.Helper()
		_, err := pg.NewRepo(e.pool).ReleaseAdmission(bg, sid, a.cid, a.jti)
		require.NoError(t, err)
		ok, err := store.New(e.rdb, "main").ReleaseAdmission(bg, a.cid, a.jti)
		require.NoError(t, err)
		require.True(t, ok)
	}

	run("released → ADMISSION_INVALID; the customer's next admission passes", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		g := e.guardOf(nil)
		a := e.admit(t, admitOpts{sessionID: sid, entry: map[string]string{"admJwt": "jwt"}})
		require.NoError(t, g.Check(bg, req(a.token, "header"), a.cid))
		release(t, sid, a)
		rejects(t, g.Check(bg, req(a.token, "header"), a.cid), core.ErrAdmissionInvalid)

		next := e.admit(t, admitOpts{sessionID: sid, cid: a.cid})
		require.NoError(t, g.Check(bg, req(next.token, "header"), next.cid))
	})
	run("FLUSHALL after a release: PG alone refuses the released token, not the customer", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid, entry: map[string]string{"admJwt": "jwt"}})
		release(t, sid, a)
		next := e.admit(t, admitOpts{sessionID: sid, cid: a.cid})
		require.NoError(t, e.rdb.FlushAll(bg).Err())
		g := e.guardOf(nil)
		rejects(t, g.Check(bg, req(a.token, "header"), a.cid), core.ErrAdmissionInvalid)
		require.NoError(t, g.Check(bg, req(next.token, "header"), next.cid))
	})
}

// GO-API-106: an admission whose order was paid is ended, driven through the waiting room's order.paid consumer
// (controller.OrderSink, the Kafka path): POST /v1/me/orders refuses its token exactly as an admin revoke does
// (ADMISSION_INVALID), from Redis and from PG alone (the projection fed by the admission.revoked event, or the
// waiting room's table); the customer is not revoked, so the admission they get after joining again passes. An
// order.paid without an admissionJti never kills a token.
func TestPaidAdmission(t *testing.T) {
	e := startEnv(t)
	run := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) { e.reset(t); f(t) })
	}
	sink := controller.NewOrderSink(controller.OrderSinkDeps{Stores: store.NewRegistry(e.rdb), Repo: pg.NewRepo(e.pool)})
	paid := func(t *testing.T, a admission, named bool) {
		t.Helper()
		time.Sleep(5 * time.Millisecond) // the payment is recorded after the redeem
		ev := adapters.OrderPaidEvent{OrderID: uuid.NewString(), CustomerID: a.cid, EventID: uuid.NewString(), OccurredAt: time.Now()}
		if named {
			ev.Jti = a.jti
		}
		require.NoError(t, sink.OrderPaid(bg, ev))
	}

	run("paid → ADMISSION_INVALID (as admin revoke); the customer's next admission passes", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		g := e.guardOf(nil)
		a := e.admit(t, admitOpts{sessionID: sid, entry: map[string]string{"admJwt": "jwt"}})
		require.NoError(t, g.Check(bg, req(a.token, "header"), a.cid))
		paid(t, a, true)
		rejects(t, e.guardOf(nil).Check(bg, req(a.token, "header"), a.cid), core.ErrAdmissionInvalid)

		next := e.admit(t, admitOpts{sessionID: sid, cid: a.cid})
		require.NoError(t, e.guardOf(nil).Check(bg, req(next.token, "header"), next.cid))
	})
	run("FLUSHALL after a payment: PG alone refuses the paid token, not the customer", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid, entry: map[string]string{"admJwt": "jwt"}})
		paid(t, a, true)
		next := e.admit(t, admitOpts{sessionID: sid, cid: a.cid})
		require.NoError(t, e.rdb.FlushAll(bg).Err())
		g := e.guardOf(nil)
		rejects(t, g.Check(bg, req(a.token, "header"), a.cid), core.ErrAdmissionInvalid)
		require.NoError(t, g.Check(bg, req(next.token, "header"), next.cid))
	})
	run("order.paid without admissionJti (a carried order): the token is kept, from Redis and from PG", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid, entry: map[string]string{"admJwt": "jwt"}})
		paid(t, a, false)
		require.NoError(t, e.guardOf(nil).Check(bg, req(a.token, "header"), a.cid))
		require.NoError(t, e.rdb.FlushAll(bg).Err())
		require.NoError(t, e.guardOf(nil).Check(bg, req(a.token, "header"), a.cid))
	})
	run("a slot-only (no-jti) payment, then a payment naming the admission: the token is dead (N1)", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid, entry: map[string]string{"admJwt": "jwt"}})
		paid(t, a, false)
		require.NoError(t, e.guardOf(nil).Check(bg, req(a.token, "header"), a.cid))
		paid(t, a, true)
		rejects(t, e.guardOf(nil).Check(bg, req(a.token, "header"), a.cid), core.ErrAdmissionInvalid)
		require.NoError(t, e.rdb.FlushAll(bg).Err())
		rejects(t, e.guardOf(nil).Check(bg, req(a.token, "header"), a.cid), core.ErrAdmissionInvalid)
	})
}

// GO-API-106 review: order.paid revokes one admission per paid order, so the guard's PG list (reloaded every 30 s
// per api process) must hold only admissions that are still live: an expired one is skipped by the read, and
// CleanupRevocations deletes expired admission rows of the projection; customer revocations stay.
func TestRevokedListSkipsExpiredAdmissions(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	sid := e.seedLive(t, liveOpts{})
	live := e.admit(t, admitOpts{sessionID: sid})
	gone := e.admit(t, admitOpts{sessionID: sid})
	cust := e.admit(t, admitOpts{sessionID: sid})
	_, err := e.pool.Exec(bg, `UPDATE waiting_room_admission SET revoked_at = now() WHERE jti = ANY($1::uuid[])`,
		[]string{live.jti, gone.jti})
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `INSERT INTO waiting_room_revocation (session_id, customer_id, reason, by_staff)
		VALUES ($1, $2, 'test', $3)`, sid, cust.cid, uuid.NewString())
	require.NoError(t, err)
	// the admission expires after its revocation was published (the event carries the old expires_at); age both copies
	_, err = e.pool.Exec(bg, `UPDATE waiting_room_admission SET expires_at = now() - interval '1 second' WHERE jti = $1`, gone.jti)
	require.NoError(t, err)

	dir := e.dirOf(e.pool)
	cids, jtis, err := dir.Revoked(bg, sid)
	require.NoError(t, err)
	if e.source != "wrpg" {
		_, err = e.pool.Exec(bg, `UPDATE commerce.wr_revocation SET expires_at = now() - interval '1 second' WHERE subject = $1`, gone.jti)
		require.NoError(t, err)
		cids, jtis, err = dir.Revoked(bg, sid)
		require.NoError(t, err)
		var exp *time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT expires_at FROM commerce.wr_revocation WHERE subject = $1`, live.jti).Scan(&exp))
		require.NotNil(t, exp, "the event carries the admission's expires_at")
	}
	require.True(t, jtis[strings.ToLower(live.jti)])
	require.False(t, jtis[strings.ToLower(gone.jti)], "expired: not in the list")
	require.True(t, cids[strings.ToLower(cust.cid)])

	if e.source != "wrpg" {
		n, err := CleanupRevocations(bg, e.pool)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		var left int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*)::int FROM commerce.wr_revocation`).Scan(&left))
		require.Equal(t, 2, left) // the live admission and the customer
	}
}
