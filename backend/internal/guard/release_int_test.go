//go:build int

package guard

// Task 10: an admission the buyer gave back (POST /wr/v1/release) is refused on POST /v1/me/orders,
// from Redis (rv:{jti}) and from PG alone (admission revoked_at) — and only that admission: the customer
// is not revoked, so a later admission of theirs passes.

import (
	"testing"

	"github.com/stretchr/testify/require"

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

// GO-API-106: an admission whose order was paid is ended (order.paid → release_active.lua + PG released/revoked):
// POST /v1/me/orders refuses its token exactly as an admin revoke does (ADMISSION_INVALID), from Redis and from PG
// alone; the customer is not revoked, so the admission they get after joining again passes.
func TestPaidAdmission(t *testing.T) {
	e := startEnv(t)
	run := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) { e.reset(t); f(t) })
	}
	paid := func(t *testing.T, a admission) {
		t.Helper()
		ok, err := store.New(e.rdb, "main").ReleaseActive(bg, a.cid, a.jti, 0)
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, pg.NewRepo(e.pool).MarkReleasedAndAdvance(bg, []string{a.jti}, "waiting-room", nil))
	}

	run("paid → ADMISSION_INVALID (as admin revoke); the customer's next admission passes", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		g := e.guardOf(nil)
		a := e.admit(t, admitOpts{sessionID: sid, entry: map[string]string{"admJwt": "jwt"}})
		require.NoError(t, g.Check(bg, req(a.token, "header"), a.cid))
		paid(t, a)
		rejects(t, e.guardOf(nil).Check(bg, req(a.token, "header"), a.cid), core.ErrAdmissionInvalid)

		next := e.admit(t, admitOpts{sessionID: sid, cid: a.cid})
		require.NoError(t, e.guardOf(nil).Check(bg, req(next.token, "header"), next.cid))
	})
	run("FLUSHALL after a payment: PG alone refuses the paid token, not the customer", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid, entry: map[string]string{"admJwt": "jwt"}})
		paid(t, a)
		next := e.admit(t, admitOpts{sessionID: sid, cid: a.cid})
		require.NoError(t, e.rdb.FlushAll(bg).Err())
		g := e.guardOf(nil)
		rejects(t, g.Check(bg, req(a.token, "header"), a.cid), core.ErrAdmissionInvalid)
		require.NoError(t, g.Check(bg, req(next.token, "header"), next.cid))
	})
}
