//go:build int

package controller

// Gap 9 (chaos CH-14): a ticket that lived only in a killed queue-http's 1 s writer buffer was lost when
// Redis was lost afterwards. The leader reconciles Redis → PG from the change feed (touched) every 5 ticks,
// through the same idempotent upsert, so PG is at most one period behind Redis.

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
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

	// I3: a pass is paged; each page's success moves the persisted cursor, so a failure keeps the work before it
	joinN := func(t *testing.T, n int) []string {
		t.Helper()
		cids := make([]string, n)
		for i := range cids {
			cids[i], _ = join(t)
		}
		return cids
	}
	pgCount := func(t *testing.T, sid string) int {
		t.Helper()
		var n int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*)::int FROM waiting_room_ticket WHERE session_id = $1`, sid).Scan(&n))
		return n
	}
	e.run(t, "a failed page keeps the pages before it; the next pass resumes after them", func(t *testing.T) {
		hn, sid := setup(t)
		joinN(t, 2*reconcilePage+200)
		calls := 0
		var seen []pg.TicketRow
		hr := &hookRepo{Repo: e.srp, upsert: func(rows []pg.TicketRow) error {
			calls++
			if calls == 2 {
				return errors.New("conn closed")
			}
			seen = append(seen, rows...)
			return e.srp.UpsertTicketsSync(bg, sid, rows)
		}}
		hn.c.repo = hr
		n, err := hn.c.ReconcileTickets(bg)
		require.Error(t, err)
		require.Equal(t, reconcilePage, n)
		first := len(seen)
		n, err = hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.Equal(t, reconcilePage+200, n, "page 1 is not read again")
		require.Len(t, seen, first+reconcilePage+200)
		require.Equal(t, 2*reconcilePage+200, pgCount(t, sid))
	})

	e.run(t, "a row PG refuses for good is skipped, not retried forever", func(t *testing.T) {
		hn, sid := setup(t)
		cids := joinN(t, 10)
		poison := cids[4]
		hn.c.repo = &hookRepo{Repo: e.srp, upsert: func(rows []pg.TicketRow) error {
			for _, r := range rows {
				if r.CustomerID == poison {
					return &pgconn.PgError{Code: "22P02", Message: "invalid input"}
				}
			}
			return e.srp.UpsertTicketsSync(bg, sid, rows)
		}}
		n, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.Equal(t, 9, n)
		require.Equal(t, 9, pgCount(t, sid))
		require.True(t, hn.logs.has(slog.LevelError, "ticket reconcile: rows skipped"))
	})

	e.run(t, "a session switch mid-pass stops the pass (M3)", func(t *testing.T) {
		hn, sid := setup(t)
		joinN(t, reconcilePage+50)
		calls := 0
		hn.c.repo = &hookRepo{Repo: e.srp, upsert: func(rows []pg.TicketRow) error {
			calls++
			if calls == 1 {
				// the next session was seeded between two pages
				require.NoError(t, e.rdb.HSet(bg, e.k.Cfg, "sessionId", uuid.NewString()).Err())
			}
			return e.srp.UpsertTicketsSync(bg, sid, rows)
		}}
		n, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.Equal(t, reconcilePage, n)
		require.Equal(t, 1, calls)
	})

	e.run(t, "a new leader resumes from the persisted cursor, however old (M1)", func(t *testing.T) {
		_, sid := setup(t)
		old := time.Now().Add(-2 * time.Minute).UnixMilli()
		var cids []string
		for range 3 {
			cid := uuid.NewString()
			seq := int64(len(cids) + 1)
			e.putEntry(t, cid, store.Entry{Seq: &seq, Status: core.EntryWaiting})
			require.NoError(t, e.rdb.HSet(bg, e.k.Entry(cid), "updatedAt", old).Err())
			require.NoError(t, e.rdb.ZAdd(bg, e.k.Touched, zMember(old, cid)).Err())
			cids = append(cids, cid)
		}
		// the old leader died before its pass; ctl-B takes over
		require.NoError(t, e.rdb.Del(bg, e.k.Leader).Err())
		b := e.makeController(t, t0+10_000, func(d *Deps) { d.ID = "ctl-B" })
		b.tick(t)
		require.True(t, b.c.IsLeader())
		_, err := b.c.ReconcileTickets(bg)
		require.NoError(t, err)
		for _, cid := range cids {
			require.NotNil(t, row(t, sid, cid))
		}
		cur, ok, err := e.st.ReconcileCursor(bg)
		require.NoError(t, err)
		require.True(t, ok, "the cursor is in Redis for the next leader")
		require.Greater(t, cur.Ms, int64(0))
	})

	// round 2 / I3: only per-row data errors (22, 23 but 23503) may skip rows, and never a whole page
	for _, code := range []string{"25006", "42501", "42P01", "23503"} {
		e.run(t, "error "+code+" on every row keeps the cursor and the page", func(t *testing.T) {
			hn, sid := setup(t)
			joinN(t, 10)
			hn.c.repo = &hookRepo{Repo: e.srp, upsert: func([]pg.TicketRow) error {
				return &pgconn.PgError{Code: code, Message: "refused"}
			}}
			n, err := hn.c.ReconcileTickets(bg)
			require.Error(t, err)
			require.Zero(t, n)
			_, ok, err := e.st.ReconcileCursor(bg)
			require.NoError(t, err)
			require.False(t, ok, "the cursor did not move")
			hn.c.repo = e.srp
			n, err = hn.c.ReconcileTickets(bg)
			require.NoError(t, err)
			require.Equal(t, 10, n, "the page is retried")
			require.Equal(t, 10, pgCount(t, sid))
		})
	}

	// round 4 / I1: a row PG refuses for its data is skipped even alone in the last page of the feed; it must
	// not hold back every later write
	e.run(t, "a lone poisoned row at the end of the feed is skipped; later rows still reach PG", func(t *testing.T) {
		hn, sid := setup(t)
		joinN(t, 3)
		_, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		poison, _ := join(t) // the only new member: a one-row page
		hn.c.repo = &hookRepo{Repo: e.srp, upsert: func(rows []pg.TicketRow) error {
			for _, r := range rows {
				if r.CustomerID == poison {
					return &pgconn.PgError{Code: "23514", Message: "check violation"}
				}
			}
			return e.srp.UpsertTicketsSync(bg, sid, rows)
		}}
		before := hn.c.ReconcileSkipped()
		_, err = hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.Nil(t, row(t, sid, poison))
		require.Equal(t, before+1, hn.c.ReconcileSkipped(), "counted")
		require.True(t, hn.logs.has(slog.LevelError, "ticket reconcile: rows skipped"))
		later, _ := join(t)
		_, err = hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.NotNil(t, row(t, sid, later), "the feed moved past the poisoned row")
	})

	e.run(t, "a data error on every row of a page skips them all and moves on", func(t *testing.T) {
		hn, _ := setup(t)
		joinN(t, 4)
		hn.c.repo = &hookRepo{Repo: e.srp, upsert: func([]pg.TicketRow) error {
			return &pgconn.PgError{Code: "22P02", Message: "invalid input"}
		}}
		n, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.Zero(t, n)
		require.EqualValues(t, 4, hn.c.ReconcileSkipped())
		cur, ok, err := e.st.ReconcileCursor(bg)
		require.NoError(t, err)
		require.True(t, ok)
		require.Greater(t, cur.Ms, int64(0))
	})

	// round 2 / M3: the session can change between reading the entries and the upsert
	e.run(t, "a session switch after GetEntries writes nothing", func(t *testing.T) {
		hn, sid := setup(t)
		joinN(t, 5)
		hn.c.store = &hookStore{Store: e.sst, getEntries: func(ctx context.Context, cids []string) ([]*store.Entry, error) {
			out, err := e.sst.GetEntries(ctx, cids)
			require.NoError(t, e.rdb.HSet(bg, e.k.Cfg, "sessionId", uuid.NewString()).Err())
			return out, err
		}}
		n, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.Zero(t, n)
		require.Zero(t, pgCount(t, sid))
	})

	// round 2: a late script in the cursor's ms may sort before the cursor's member; when the page budget
	// runs out the next pass re-reads that whole ms
	e.run(t, "members sharing one score across a page boundary are all written", func(t *testing.T) {
		hn, sid := setup(t)
		defer func(p, m int) { reconcilePage, reconcileMaxPages = p, m }(reconcilePage, reconcileMaxPages)
		reconcilePage, reconcileMaxPages = 2, 1
		ids := []string{uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()}
		slices.Sort(ids)
		at := time.Now().UnixMilli()
		put := func(cid string) {
			seq := int64(1)
			e.putEntry(t, cid, store.Entry{Seq: &seq, Status: core.EntryWaiting})
			require.NoError(t, e.rdb.HSet(bg, e.k.Entry(cid), "updatedAt", at).Err())
			require.NoError(t, e.rdb.ZAdd(bg, e.k.Touched, zMember(at, cid)).Err())
		}
		for _, cid := range ids[1:] {
			put(cid)
		}
		_, err := hn.c.ReconcileTickets(bg) // ids[1], ids[2]; budget used
		require.NoError(t, err)
		put(ids[0]) // same ms, sorts before the cursor's member
		for range 4 {
			_, err = hn.c.ReconcileTickets(bg)
			require.NoError(t, err)
		}
		for _, cid := range ids {
			require.NotNil(t, row(t, sid, cid), cid)
		}
	})

	// round 2: once caught up, a pass with no new writes reads nothing
	e.run(t, "an idle feed is not re-read", func(t *testing.T) {
		hn, sid := setup(t)
		joinN(t, 3)
		_, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		reads, upserts := 0, 0
		hn.c.store = &hookStore{Store: e.sst, getEntries: func(ctx context.Context, cids []string) ([]*store.Entry, error) {
			reads++
			return e.sst.GetEntries(ctx, cids)
		}}
		hn.c.repo = &hookRepo{Repo: e.srp, upsert: func(rows []pg.TicketRow) error {
			upserts++
			return e.srp.UpsertTicketsSync(bg, sid, rows)
		}}
		for range 3 {
			n, err := hn.c.ReconcileTickets(bg)
			require.NoError(t, err)
			require.Zero(t, n)
		}
		require.Zero(t, reads)
		require.Zero(t, upserts)
		cid, _ := join(t)
		n, err := hn.c.ReconcileTickets(bg)
		require.NoError(t, err)
		require.GreaterOrEqual(t, n, 1)
		require.NotNil(t, row(t, sid, cid))
	})

	e.run(t, "the tick runs a pass every 5 ticks", func(t *testing.T) {
		hn, sid := setup(t)
		cid, _ := join(t)
		hn.ticks(t, 5)
		require.Eventually(t, func() bool { return row(t, sid, cid) != nil }, 5*time.Second, 50*time.Millisecond)
	})
}

func zMember(score int64, m string) redis.Z { return redis.Z{Score: float64(score), Member: m} }

// hookRepo replaces UpsertTicketsSync; everything else goes to the embedded Repo.
type hookRepo struct {
	Repo
	upsert func(rows []pg.TicketRow) error
}

func (h *hookRepo) UpsertTicketsSync(_ context.Context, _ string, rows []pg.TicketRow) error {
	return h.upsert(rows)
}

// hookStore replaces GetEntries; everything else goes to the embedded Store.
type hookStore struct {
	Store
	getEntries func(ctx context.Context, cids []string) ([]*store.Entry, error)
}

func (h *hookStore) GetEntries(ctx context.Context, cids []string) ([]*store.Entry, error) {
	return h.getEntries(ctx, cids)
}
