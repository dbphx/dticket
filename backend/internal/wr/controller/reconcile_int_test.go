//go:build int

package controller

// Gap 9 (chaos CH-14): a ticket that lived only in a killed queue-http's 1 s writer buffer was lost when
// Redis was lost afterwards. The leader reconciles Redis → PG from the change feed (touched) every 5 ticks,
// through the same idempotent upsert, so PG is at most one period behind Redis.

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

func TestReconcileTickets(t *testing.T) {
	e := startEnv(t)

	// an ACTIVE session whose cfg the first tick wrote to Redis
	setup := func(t *testing.T) (*harness, string) {
		t.Helper()
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 0)
		e.setCeiling(t, 100_000)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		require.Equal(t, sid, e.cfg(t).SessionID)
		return hn, sid
	}
	join := func(t *testing.T) (string, store.Entry) {
		t.Helper()
		cid := uuid.NewString()
		r, err := e.st.Join(bg, cid, nil)
		require.NoError(t, err)
		require.Equal(t, store.JoinNew, r.Kind)
		return cid, *r.Entry
	}
	row := func(t *testing.T, sid, cid string) *pg.TicketRow {
		t.Helper()
		r, err := e.repo.Ticket(bg, sid, cid)
		require.NoError(t, err)
		return r
	}

	e.run(t, "writes entries missing in PG with their Redis updatedAt", func(t *testing.T) {
		hn, sid := setup(t)
		a, ea := join(t)
		b, _ := join(t)
		require.Nil(t, row(t, sid, a), "nothing flushed by any writer")
		n, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.Equal(t, 2, n)
		ra := row(t, sid, a)
		require.NotNil(t, ra)
		require.Equal(t, core.EntryWaiting, ra.Status)
		require.Equal(t, ea.Seq, ra.Seq)
		require.Equal(t, ea.UpdatedAt, ra.UpdatedAt.UnixMilli())
		require.NotNil(t, row(t, sid, b))
	})

	e.run(t, "never regresses a newer PG row", func(t *testing.T) {
		hn, sid := setup(t)
		cid, en := join(t)
		newer := pg.TicketRow{CustomerID: cid, Seq: en.Seq, Status: core.EntryAbandoned,
			JoinedAt: time.UnixMilli(en.UpdatedAt), UpdatedAt: time.UnixMilli(en.UpdatedAt + 5_000)}
		require.NoError(t, e.repo.UpsertTicketsSync(bg, sid, []pg.TicketRow{newer}))
		_, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.Equal(t, core.EntryAbandoned, row(t, sid, cid).Status)
	})

	e.run(t, "the next pass reads only what changed since the last one, and a change is picked up", func(t *testing.T) {
		hn, sid := setup(t)
		cid, _ := join(t)
		_, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		time.Sleep(5 * time.Millisecond) // a later Redis TIME stamp
		left, err := e.st.Leave(bg, cid)
		require.NoError(t, err)
		require.True(t, left)
		other, _ := join(t)
		n, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.LessOrEqual(t, n, 3, "the first pass's entries are not all read again")
		require.Equal(t, core.EntryAbandoned, row(t, sid, cid).Status)
		require.NotNil(t, row(t, sid, other))
	})

	e.run(t, "skips a reservation in flight (ADMITTED without its JWT)", func(t *testing.T) {
		hn, sid := setup(t)
		cid := uuid.NewString()
		seq, exp, jti := int64(1), time.Now().Add(time.Minute).UnixMilli(), "j1"
		e.putEntry(t, cid, store.Entry{Seq: &seq, Status: core.EntryAdmitted, Jti: &jti, AdmExp: &exp})
		require.NoError(t, e.rdb.HSet(bg, e.k.Entry(cid), "updatedAt", time.Now().UnixMilli()).Err())
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Touched, zMember(time.Now().UnixMilli(), cid)).Err())
		_, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.Nil(t, row(t, sid, cid))
	})

	e.run(t, "not the leader: nothing", func(t *testing.T) {
		_, sid := setup(t)
		cid, _ := join(t)
		standby := e.makeController(t, t0+10_000, func(d *Deps) { d.ID = "ctl-B" })
		n, err := standby.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.Zero(t, n)
		require.Nil(t, row(t, sid, cid))
	})

	e.run(t, "the tick runs a pass every 5 ticks", func(t *testing.T) {
		hn, sid := setup(t)
		cid, _ := join(t)
		hn.ticks(t, 5)
		require.Eventually(t, func() bool { return row(t, sid, cid) != nil }, 5*time.Second, 50*time.Millisecond)
	})
}

func zMember(score int64, m string) redis.Z { return redis.Z{Score: float64(score), Member: m} }
