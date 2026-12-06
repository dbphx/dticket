//go:build int

package pg

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
)

var allStates = []core.SessionState{core.SessionScheduled, core.SessionPrequeue, core.SessionOpening,
	core.SessionActive, core.SessionPaused, core.SessionDraining}

type repoEnv struct {
	*pgCtx
	repo *Repo
	sid  string
}

// One container per top-level test; every subtest starts from truncated tables and one ACTIVE session.
type top struct{ c *pgCtx }

func startTop(t *testing.T) *top { return &top{c: startPgCtx(t)} }

func (p *top) reset(t *testing.T) *repoEnv {
	t.Helper()
	p.c.truncateAll(t)
	return &repoEnv{pgCtx: p.c, repo: NewRepo(p.c.pool), sid: p.c.seedSession(t, "", "")}
}

func (e *repoEnv) issued(t *testing.T) int64 {
	var n int64
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT issued_ceiling FROM waiting_room_session WHERE id=$1`, e.sid).Scan(&n))
	return n
}

func ms(base time.Time, d int64) time.Time { return base.Add(time.Duration(d) * time.Millisecond) }

func TestSession(t *testing.T) {
	top := startTop(t)
	e := top.reset(t)
	t.Run("liveSession returns the non-ended session and maps columns", func(t *testing.T) {
		s, err := e.repo.LiveSession(ctx, "main")
		require.NoError(t, err)
		require.NotNil(t, s)
		require.Equal(t, e.sid, s.ID)
		require.Equal(t, core.SessionActive, s.State)
		require.Equal(t, 70, s.Rate)
		require.Equal(t, int64(0), s.IssuedCeiling)
		require.False(t, s.OpensAt.IsZero())
		require.Equal(t, time.UTC, s.OpensAt.Location())
		other, err := e.repo.LiveSession(ctx, "other")
		require.NoError(t, err)
		require.Nil(t, other)
		ok, err := e.repo.UpdateSessionState(ctx, e.sid, core.SessionEnded, allStates)
		require.NoError(t, err)
		require.True(t, ok)
		s, err = e.repo.LiveSession(ctx, "main")
		require.NoError(t, err)
		require.Nil(t, s)
	})

	t.Run("updateSessionState is a CAS", func(t *testing.T) {
		e := top.reset(t)
		ok, err := e.repo.UpdateSessionState(ctx, e.sid, core.SessionPaused, []core.SessionState{core.SessionDraining})
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("setHardPause writes hard_pause and bumps updated_at", func(t *testing.T) {
		e := top.reset(t)
		s, _ := e.repo.LiveSession(ctx, "main")
		before := s.UpdatedAt
		time.Sleep(5 * time.Millisecond)
		require.NoError(t, e.repo.SetHardPause(ctx, e.sid, true))
		s, _ = e.repo.LiveSession(ctx, "main")
		require.True(t, s.HardPause)
		require.True(t, s.UpdatedAt.After(before))
		require.NoError(t, e.repo.SetHardPause(ctx, e.sid, false))
		s, _ = e.repo.LiveSession(ctx, "main")
		require.False(t, s.HardPause)
	})

	t.Run("persistAutoHardPause honours a newer admin resume", func(t *testing.T) {
		e := top.reset(t)
		now := time.Now().UTC()
		_, err := e.pool.Exec(ctx, `UPDATE waiting_room_session SET hard_pause_cleared_at = $2 WHERE id = $1`, e.sid, now)
		require.NoError(t, err)
		ok, err := e.repo.PersistAutoHardPause(ctx, e.sid, ms(now, -1000), "PG_UNWRITABLE")
		require.NoError(t, err)
		require.False(t, ok)
		ok, err = e.repo.PersistAutoHardPause(ctx, e.sid, ms(now, 1000), "PG_UNWRITABLE")
		require.NoError(t, err)
		require.True(t, ok)
		s, _ := e.repo.LiveSession(ctx, "main")
		require.True(t, s.HardPause)
		require.NotNil(t, s.HardPauseClearedAt)
		// GO-API-136: the row says the controller set it, why and when
		require.True(t, s.HardPauseAuto)
		require.NotNil(t, s.HardPauseReason)
		require.Equal(t, "PG_UNWRITABLE", *s.HardPauseReason)
		require.NotNil(t, s.HardPauseAt)
		require.Equal(t, ms(now, 1000).UnixMilli(), s.HardPauseAt.UnixMilli())
	})

	t.Run("persistAutoHardPause keeps a manual pause manual", func(t *testing.T) {
		e := top.reset(t)
		_, err := e.pool.Exec(ctx, `UPDATE waiting_room_session SET hard_pause = true, hard_pause_reason = 'MANUAL' WHERE id = $1`, e.sid)
		require.NoError(t, err)
		ok, err := e.repo.PersistAutoHardPause(ctx, e.sid, time.Now(), "WRITER_LAG")
		require.NoError(t, err)
		require.True(t, ok)
		s, _ := e.repo.LiveSession(ctx, "main")
		require.False(t, s.HardPauseAuto)
		require.Equal(t, "MANUAL", *s.HardPauseReason)
	})

	t.Run("autoResume clears an automatic pause only (CAS), keeps the state and audits WR_AUTO_RESUME", func(t *testing.T) {
		e := top.reset(t)
		pausedAt := time.Now().Add(-time.Minute).UTC()
		_, err := e.repo.PersistAutoHardPause(ctx, e.sid, pausedAt, "PG_UNWRITABLE")
		require.NoError(t, err)
		at := time.Now().UTC()
		details := func(cur *SessionRow) map[string]any { return map[string]any{"reason": *cur.HardPauseReason} }
		row, err := e.repo.AutoResume(ctx, e.sid, at, false, "00000000-0000-0000-0000-000000000000", details)
		require.NoError(t, err)
		require.NotNil(t, row)
		require.False(t, row.HardPause)
		require.False(t, row.HardPauseAuto)
		require.Nil(t, row.HardPauseReason)
		require.Nil(t, row.HardPauseAt)
		require.NotNil(t, row.HardPauseClearedAt)
		require.Equal(t, at.UnixMilli(), row.HardPauseClearedAt.UnixMilli())
		var n int
		var reason string
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*), max(details->>'reason') FROM audit_log WHERE action = 'WR_AUTO_RESUME' AND target = $1`,
			e.sid).Scan(&n, &reason))
		require.Equal(t, 1, n)
		require.Equal(t, "PG_UNWRITABLE", reason)
		// already resumed: the CAS answers nil, no second audit
		row, err = e.repo.AutoResume(ctx, e.sid, at, false, "00000000-0000-0000-0000-000000000000", details)
		require.NoError(t, err)
		require.Nil(t, row)

		// a manual pause (admin hard-pause) is never cleared, even if an automatic one came first
		_, err = e.repo.PersistAutoHardPause(ctx, e.sid, at.Add(time.Second), "WRITER_LAG")
		require.NoError(t, err)
		on := true
		require.NoError(t, e.repo.Tx(ctx, func(q Querier) error {
			_, err := e.repo.ApplyAdminTransition(ctx, q, AdminTransition{ID: e.sid, To: "PAUSED", HardPause: &on, At: time.Now()})
			return err
		}))
		row, err = e.repo.AutoResume(ctx, e.sid, time.Now(), true, "00000000-0000-0000-0000-000000000000", details)
		require.NoError(t, err)
		require.Nil(t, row)
		s, _ := e.repo.LiveSession(ctx, "main")
		require.True(t, s.HardPause)
		require.False(t, s.HardPauseAuto)
		require.Equal(t, "MANUAL", *s.HardPauseReason)
	})

	t.Run("raiseCeiling never decreases", func(t *testing.T) {
		e := top.reset(t)
		require.NoError(t, e.repo.RaiseCeiling(ctx, e.sid, 100))
		require.NoError(t, e.repo.RaiseCeiling(ctx, e.sid, 40))
		require.Equal(t, int64(100), e.issued(t))
		require.NoError(t, e.repo.RaiseCeiling(ctx, e.sid, 150))
		require.Equal(t, int64(150), e.issued(t))
		s, _ := e.repo.LiveSession(ctx, "main")
		require.Equal(t, int64(150), s.IssuedCeiling)
	})
}

func TestTickets(t *testing.T) {
	top := startTop(t)
	t.Run("upsertTicketsSync is idempotent and keeps latest status", func(t *testing.T) {
		e := top.reset(t)
		t0 := time.Now().UTC()
		a := ticket(func(r *TicketRow) { r.Status = "WAITING"; r.UpdatedAt = t0 })
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{a}))
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{a}))
		newer := a
		newer.Status = "ADMITTED"
		newer.FirstTryAtClock = i64(5000)
		newer.UpdatedAt = ms(t0, 1000)
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{newer}))
		// a late flush of the older state must not overwrite
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{a}))
		got, err := e.repo.Ticket(ctx, e.sid, a.CustomerID)
		require.NoError(t, err)
		require.Equal(t, core.EntryStatus("ADMITTED"), got.Status)
		require.Equal(t, i64(5000), got.FirstTryAtClock)
		require.NotNil(t, got.Seq)
		var n int
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*)::int FROM waiting_room_ticket`).Scan(&n))
		require.Equal(t, 1, n)
	})

	// Gap 9: the controller's Redis→PG reconcile knows no client IP / device hash; its newer row keeps them
	t.Run("a newer row without client_ip / device_hash keeps the stored ones", func(t *testing.T) {
		e := top.reset(t)
		t0 := time.Now().UTC()
		ip, dev := "198.51.100.7", "dev-1"
		a := ticket(func(r *TicketRow) { r.Status = "WAITING"; r.UpdatedAt = t0; r.ClientIP = &ip; r.DeviceHash = &dev })
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{a}))
		rec := a
		rec.Status, rec.ClientIP, rec.DeviceHash, rec.UpdatedAt = "ABANDONED", nil, nil, ms(t0, 1000)
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{rec}))
		got, err := e.repo.Ticket(ctx, e.sid, a.CustomerID)
		require.NoError(t, err)
		require.Equal(t, core.EntryAbandoned, got.Status)
		require.Equal(t, &ip, got.ClientIP)
		require.Equal(t, &dev, got.DeviceHash)
	})

	// I4: the reconcile re-sends rows the writer already wrote (same stamp, same content): no new tuple
	t.Run("an identical row is not rewritten; a missing ip / device is still filled in", func(t *testing.T) {
		e := top.reset(t)
		t0 := time.Now().UTC()
		bare := ticket(func(r *TicketRow) { r.Status = "WAITING"; r.UpdatedAt = t0; r.ClientIP = nil; r.DeviceHash = nil })
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{bare}))
		xmin := func() string {
			var x string
			require.NoError(t, e.pool.QueryRow(ctx, `SELECT xmin::text FROM waiting_room_ticket WHERE customer_id = $1`, bare.CustomerID).Scan(&x))
			return x
		}
		x0 := xmin()
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{bare}))
		require.Equal(t, x0, xmin(), "identical row: no update")
		// the writer's row (same stamp) brings the ip the reconcile did not have
		ip := "198.51.100.9"
		withIP := bare
		withIP.ClientIP = &ip
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{withIP}))
		got, err := e.repo.Ticket(ctx, e.sid, bare.CustomerID)
		require.NoError(t, err)
		require.Equal(t, &ip, got.ClientIP)
		x1 := xmin()
		require.NotEqual(t, x0, x1)
		// a newer stamp with the same content still moves updated_at
		newer := withIP
		newer.UpdatedAt = ms(t0, 1000)
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{newer}))
		got, _ = e.repo.Ticket(ctx, e.sid, bare.CustomerID)
		require.Equal(t, newer.UpdatedAt.UnixMilli(), got.UpdatedAt.UnixMilli())
	})

	// I5: the writer (map order) and the reconcile (feed order) upsert overlapping rows; without one lock
	// order PG aborts one of them with 40P01
	t.Run("concurrent upserts of the same rows in opposite orders never deadlock", func(t *testing.T) {
		e := top.reset(t)
		t0 := time.Now().UTC()
		const n = 300
		rows := make([]TicketRow, n)
		for i := range rows {
			rows[i] = ticket(func(r *TicketRow) { r.Status = "WAITING"; r.UpdatedAt = t0 })
		}
		rev := make([]TicketRow, n)
		for i := range rows {
			rev[n-1-i] = rows[i]
		}
		var wg sync.WaitGroup
		errs := make(chan error, 80)
		for g, order := range [][]TicketRow{rows, rev} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for round := range 40 {
					batch := make([]TicketRow, n)
					for i, r := range order {
						r.UpdatedAt = ms(t0, int64(round*2+g+1))
						batch[i] = r
					}
					if err := e.repo.UpsertTicketsSync(ctx, e.sid, batch); err != nil {
						errs <- err
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
	})

	t.Run("never turns a numbered row back into a PRE/null-seq row, even if newer", func(t *testing.T) {
		e := top.reset(t)
		t0 := time.Now().UTC()
		pre := ticket(func(r *TicketRow) { r.Status = "PRE"; r.Seq = nil; r.UpdatedAt = t0 })
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{pre}))
		got, err := e.repo.AssignOpenSeqs(ctx, e.sid, []SeqAssign{{CID: pre.CustomerID, Seq: 7}}, ms(t0, 1000))
		require.NoError(t, err)
		require.Equal(t, map[string]struct{}{pre.CustomerID: {}}, got)
		late := pre
		late.UpdatedAt = ms(t0, 5000)
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{late}))
		tk, _ := e.repo.Ticket(ctx, e.sid, pre.CustomerID)
		require.Equal(t, core.EntryStatus("WAITING"), tk.Status)
		require.Equal(t, i64(7), tk.Seq)
		ab := pre
		ab.Status, ab.Seq, ab.UpdatedAt = "ABANDONED", i64(7), ms(t0, 6000)
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{ab}))
		tk, _ = e.repo.Ticket(ctx, e.sid, pre.CustomerID)
		require.Equal(t, core.EntryStatus("ABANDONED"), tk.Status)
		require.Equal(t, i64(7), tk.Seq)
	})

	t.Run("accepts a newer non-PRE row without seq over a numbered one", func(t *testing.T) {
		e := top.reset(t)
		t0 := time.Now().UTC()
		pre := ticket(func(r *TicketRow) { r.Status = "PRE"; r.Seq = nil; r.UpdatedAt = t0 })
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{pre}))
		_, err := e.repo.AssignOpenSeqs(ctx, e.sid, []SeqAssign{{CID: pre.CustomerID, Seq: 9}}, ms(t0, 1000))
		require.NoError(t, err)
		ab := pre
		ab.Status, ab.Seq, ab.UpdatedAt = "ABANDONED", nil, ms(t0, 2000)
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{ab}))
		tk, _ := e.repo.Ticket(ctx, e.sid, pre.CustomerID)
		require.Equal(t, core.EntryStatus("ABANDONED"), tk.Status)
		require.Nil(t, tk.Seq)
	})

	t.Run("assignOpenSeqs on a lagging clock still reports a row it already numbered with the same seq", func(t *testing.T) {
		e := top.reset(t)
		t0 := time.Now().UTC()
		pre := ticket(func(r *TicketRow) { r.Status = "PRE"; r.Seq = nil; r.UpdatedAt = t0 })
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{pre}))
		_, err := e.repo.AssignOpenSeqs(ctx, e.sid, []SeqAssign{{CID: pre.CustomerID, Seq: 4}}, ms(t0, 5000))
		require.NoError(t, err)
		got, err := e.repo.AssignOpenSeqs(ctx, e.sid, []SeqAssign{{CID: pre.CustomerID, Seq: 4}}, ms(t0, 1000))
		require.NoError(t, err)
		require.Equal(t, map[string]struct{}{pre.CustomerID: {}}, got)
		got, err = e.repo.AssignOpenSeqs(ctx, e.sid, []SeqAssign{{CID: pre.CustomerID, Seq: 5}}, ms(t0, 1000))
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("S2: revertTickets never overwrites a newer flushed row nor moves updated_at back", func(t *testing.T) {
		e := top.reset(t)
		t0 := time.Now().UTC().Truncate(time.Millisecond)
		pre := ticket(func(r *TicketRow) { r.Status = "PRE"; r.Seq = nil; r.UpdatedAt = t0 })
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{pre}))
		_, err := e.repo.AssignOpenSeqs(ctx, e.sid, []SeqAssign{{CID: pre.CustomerID, Seq: 3}}, ms(t0, 1000))
		require.NoError(t, err)
		adm := pre
		adm.Status, adm.Seq, adm.UpdatedAt = "ADMITTED", i64(3), ms(t0, 5000)
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{adm}))
		rv := []TicketRevert{{CID: pre.CustomerID, Status: "ABANDONED", Seq: i64(3)}}
		require.NoError(t, e.repo.RevertTickets(ctx, e.sid, rv, ms(t0, 2000)))
		got, _ := e.repo.Ticket(ctx, e.sid, pre.CustomerID)
		require.Equal(t, core.EntryStatus("ADMITTED"), got.Status)
		require.Equal(t, i64(3), got.Seq)
		require.Equal(t, ms(t0, 5000).UnixMilli(), got.UpdatedAt.UnixMilli())
		require.NoError(t, e.repo.RevertTickets(ctx, e.sid, rv, ms(t0, 6000)))
		got, _ = e.repo.Ticket(ctx, e.sid, pre.CustomerID)
		require.Equal(t, core.EntryStatus("ABANDONED"), got.Status)
		require.Equal(t, i64(3), got.Seq)
	})

	t.Run("assignOpenSeqs returns only the rows it wrote; revertTickets restores the Redis status", func(t *testing.T) {
		e := top.reset(t)
		t0 := time.Now().UTC()
		left := ticket(func(r *TicketRow) { r.Status = "ABANDONED"; r.Seq = nil; r.UpdatedAt = ms(t0, 10_000) })
		waiting := ticket(func(r *TicketRow) { r.Status = "PRE"; r.Seq = nil; r.UpdatedAt = t0 })
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{left, waiting}))
		fresh := uuid.NewString()
		got, err := e.repo.AssignOpenSeqs(ctx, e.sid,
			[]SeqAssign{{left.CustomerID, 1}, {waiting.CustomerID, 2}, {fresh, 3}}, ms(t0, 1000))
		require.NoError(t, err)
		require.Equal(t, map[string]struct{}{waiting.CustomerID: {}, fresh: {}}, got)
		tk, _ := e.repo.Ticket(ctx, e.sid, left.CustomerID)
		require.Equal(t, core.EntryStatus("ABANDONED"), tk.Status)
		require.Nil(t, tk.Seq)
		in, err := e.repo.SeqsInRange(ctx, e.sid, 1, 3)
		require.NoError(t, err)
		require.Len(t, in, 2)
		require.NoError(t, e.repo.RevertTickets(ctx, e.sid, []TicketRevert{{CID: fresh, Status: "ABANDONED"}}, ms(t0, 2000)))
		tk, _ = e.repo.Ticket(ctx, e.sid, fresh)
		require.Equal(t, core.EntryStatus("ABANDONED"), tk.Status)
		require.Nil(t, tk.Seq)
	})

	t.Run("stores null seq, ip and device hash and reads them back", func(t *testing.T) {
		e := top.reset(t)
		a := ticket(func(r *TicketRow) { r.Seq = nil; r.ClientIP = str("10.1.2.3"); r.DeviceHash = str("dh") })
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{a}))
		got, err := e.repo.Ticket(ctx, e.sid, a.CustomerID)
		require.NoError(t, err)
		require.Nil(t, got.Seq)
		require.Equal(t, str("10.1.2.3"), got.ClientIP)
		require.Equal(t, str("dh"), got.DeviceHash)
		none, err := e.repo.Ticket(ctx, e.sid, uuid.NewString())
		require.NoError(t, err)
		require.Nil(t, none)
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, nil))
	})

	t.Run("ticketsForRestore streams in batches of 5000", func(t *testing.T) {
		e := top.reset(t)
		rows := make([]TicketRow, 5200)
		for i := range rows {
			seq := int64(i + 1)
			rows[i] = ticket(func(r *TicketRow) { r.Seq = &seq })
		}
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, rows))
		var sizes []int
		total := 0
		for b, err := range e.repo.TicketsForRestore(ctx, e.sid) {
			require.NoError(t, err)
			sizes = append(sizes, len(b))
			total += len(b)
		}
		require.Equal(t, []int{5000, 200}, sizes)
		require.Equal(t, 5200, total)
	})
}

func TestOpenBatch(t *testing.T) {
	top := startTop(t)
	rep := func(b byte) []byte {
		out := make([]byte, 16)
		for i := range out {
			out[i] = b
		}
		return out
	}
	t.Run("reserveOpenBatch twice returns the same base/seed", func(t *testing.T) {
		e := top.reset(t)
		r1, err := e.repo.ReserveOpenBatch(ctx, OpenBatchRow{SessionID: e.sid, BatchNo: 1, BaseSeq: 100, Size: 50, Seed: rep(0xaa), Status: "RESERVED"})
		require.NoError(t, err)
		r2, err := e.repo.ReserveOpenBatch(ctx, OpenBatchRow{SessionID: e.sid, BatchNo: 1, BaseSeq: 999, Size: 7, Seed: rep(0xbb), Status: "RESERVED"})
		require.NoError(t, err)
		require.Equal(t, int64(100), r1.BaseSeq)
		require.Equal(t, r1, r2)
		require.Equal(t, rep(0xaa), r2.Seed)
		ob, err := e.repo.OpenBatch(ctx, e.sid)
		require.NoError(t, err)
		require.Equal(t, &r1, ob)
		require.NoError(t, e.repo.MarkOpenBatchAssigned(ctx, e.sid, 1))
		ob, _ = e.repo.OpenBatch(ctx, e.sid)
		require.Equal(t, "ASSIGNED", ob.Status)
	})

	t.Run("openBatch is null when none exist and returns the latest batch_no otherwise", func(t *testing.T) {
		e := top.reset(t)
		ob, err := e.repo.OpenBatch(ctx, e.sid)
		require.NoError(t, err)
		require.Nil(t, ob)
		_, err = e.repo.ReserveOpenBatch(ctx, OpenBatchRow{SessionID: e.sid, BatchNo: 1, BaseSeq: 0, Size: 5, Seed: rep(1), Status: "ASSIGNED"})
		require.NoError(t, err)
		_, err = e.repo.ReserveOpenBatch(ctx, OpenBatchRow{SessionID: e.sid, BatchNo: 2, BaseSeq: 5, Size: 5, Seed: rep(1), Status: "RESERVED"})
		require.NoError(t, err)
		ob, _ = e.repo.OpenBatch(ctx, e.sid)
		require.Equal(t, 2, ob.BatchNo)
	})
}

func TestAdmissionsEtc(t *testing.T) {
	top := startTop(t)
	adm := func(e *repoEnv, mod func(*AdmissionRow)) AdmissionRow {
		a := AdmissionRow{JTI: uuid.NewString(), SessionID: e.sid, CustomerID: uuid.NewString(), Seq: 3, KID: "k1", Token: "jwt",
			RedeemedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Minute)}
		if mod != nil {
			mod(&a)
		}
		return a
	}

	t.Run("insertAdmission, activeAdmissions filters expired/released/revoked, syncHoldsUsed, markReleased", func(t *testing.T) {
		e := top.reset(t)
		live := adm(e, nil)
		expired := adm(e, func(a *AdmissionRow) { a.Seq = 4; a.ExpiresAt = time.Now().UTC().Add(-time.Second) })
		now := time.Now().UTC()
		revoked := adm(e, func(a *AdmissionRow) { a.Seq = 5; a.RevokedAt = &now })
		for _, a := range []AdmissionRow{live, expired, revoked} {
			require.NoError(t, e.repo.InsertAdmission(ctx, a))
		}
		act, err := e.repo.ActiveAdmissions(ctx, e.sid, time.Now())
		require.NoError(t, err)
		require.Len(t, act, 1)
		require.Equal(t, live.JTI, act[0].JTI)
		require.Equal(t, int64(3), act[0].Seq)
		require.Equal(t, "k1", act[0].KID)
		require.Equal(t, 0, act[0].HoldsUsed)
		require.NoError(t, e.repo.SyncHoldsUsed(ctx, []HoldsUsed{{JTI: live.JTI, HoldsUsed: 4}}))
		require.NoError(t, e.repo.SyncHoldsUsed(ctx, nil))
		act, _ = e.repo.ActiveAdmissions(ctx, e.sid, time.Now())
		require.Equal(t, 4, act[0].HoldsUsed)
		require.NoError(t, e.repo.MarkReleased(ctx, live.JTI))
		act, _ = e.repo.ActiveAdmissions(ctx, e.sid, time.Now())
		require.Empty(t, act)
	})

	t.Run("S4: activeAdmissionHolds reads only customer_id, jti and holds_used of the live admissions", func(t *testing.T) {
		e := top.reset(t)
		live := adm(e, func(a *AdmissionRow) { a.HoldsUsed = 2 })
		require.NoError(t, e.repo.InsertAdmission(ctx, live))
		require.NoError(t, e.repo.InsertAdmission(ctx, adm(e, func(a *AdmissionRow) { a.Seq = 4; a.ExpiresAt = time.Now().UTC().Add(-time.Second) })))
		got, err := e.repo.ActiveAdmissionHolds(ctx, e.sid, time.Now())
		require.NoError(t, err)
		require.Equal(t, []AdmissionHold{{CustomerID: live.CustomerID, JTI: live.JTI, HoldsUsed: 2}}, got)
	})

	t.Run("admissionForSeq and activeAdmissionFor", func(t *testing.T) {
		e := top.reset(t)
		a := adm(e, nil)
		require.NoError(t, e.repo.InsertAdmission(ctx, a))
		got, err := e.repo.AdmissionForSeq(ctx, e.sid, a.CustomerID, 3)
		require.NoError(t, err)
		require.Equal(t, a.JTI, got.JTI)
		none, err := e.repo.AdmissionForSeq(ctx, e.sid, a.CustomerID, 99)
		require.NoError(t, err)
		require.Nil(t, none)
		act, err := e.repo.ActiveAdmissionFor(ctx, e.sid, a.CustomerID, time.Now())
		require.NoError(t, err)
		require.Equal(t, a.JTI, act.JTI)
	})

	t.Run("revoke marks admissions and records revocations", func(t *testing.T) {
		e := top.reset(t)
		a := adm(e, nil)
		require.NoError(t, e.repo.InsertAdmission(ctx, a))
		by := uuid.NewString()
		out, err := e.repo.Revoke(ctx, e.sid, []string{a.CustomerID, uuid.NewString()}, "bot", by, &Audit{Action: "wr.revoke", Details: map[string]any{"n": 2}})
		require.NoError(t, err)
		require.Len(t, out, 1)
		require.Equal(t, a.JTI, out[0].JTI)
		_, err = e.repo.Revoke(ctx, e.sid, []string{a.CustomerID}, "again", by, nil) // idempotent
		require.NoError(t, err)
		rc, err := e.repo.RevokedCustomers(ctx, e.sid)
		require.NoError(t, err)
		require.Len(t, rc, 2)
		require.Contains(t, rc, a.CustomerID)
		isr, err := e.repo.IsRevoked(ctx, e.sid, a.CustomerID)
		require.NoError(t, err)
		require.True(t, isr)
		ra, err := e.repo.RevokedAdmissions(ctx, e.sid, time.Now())
		require.NoError(t, err)
		require.Len(t, ra, 1)
		act, _ := e.repo.ActiveAdmissions(ctx, e.sid, time.Now())
		require.Empty(t, act)
		out, err = e.repo.Revoke(ctx, e.sid, nil, "x", by, nil)
		require.NoError(t, err)
		require.Empty(t, out)
		var n int
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*)::int FROM audit_log`).Scan(&n))
		require.Equal(t, 1, n)
	})

	t.Run("markReleasedAndAdvance and outboxCursor", func(t *testing.T) {
		e := top.reset(t)
		a := adm(e, nil)
		require.NoError(t, e.repo.InsertAdmission(ctx, a))
		c, err := e.repo.OutboxCursor(ctx, "c1")
		require.NoError(t, err)
		require.Nil(t, c)
		cur := OutboxCursor{ID: uuid.NewString(), CreatedAt: "2026-11-17 10:00:00.123456+00"}
		require.NoError(t, e.repo.MarkReleasedAndAdvance(ctx, []string{a.JTI}, nil, "c1", &cur))
		c, err = e.repo.OutboxCursor(ctx, "c1")
		require.NoError(t, err)
		require.Equal(t, cur.ID, c.ID)
		require.Contains(t, c.CreatedAt, ".123456") // microseconds kept
		act, _ := e.repo.ActiveAdmissions(ctx, e.sid, time.Now())
		require.Empty(t, act)
		// GO-API-106: a paid admission is ended, not only released: revoked_at keeps its token dead (guard's PG list,
		// recovery's rv:{jti}, the admission.revoked event) — the jti only, no customer revocation
		var released, revoked *time.Time
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT released_at, revoked_at FROM waiting_room_admission WHERE jti = $1`, a.JTI).
			Scan(&released, &revoked))
		require.NotNil(t, released)
		require.NotNil(t, revoked)
		var rvc int
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*)::int FROM waiting_room_revocation`).Scan(&rvc))
		require.Zero(t, rvc)
		require.NoError(t, e.repo.MarkReleasedAndAdvance(ctx, nil, nil, "c1", nil))
		// idempotent: a replay keeps the first stamps
		require.NoError(t, e.repo.MarkReleasedAndAdvance(ctx, []string{a.JTI}, nil, "c1", nil))
		var revoked2 *time.Time
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT revoked_at FROM waiting_room_admission WHERE jti = $1`, a.JTI).Scan(&revoked2))
		require.True(t, revoked.Equal(*revoked2))

		// the no-jti customer match only releases: the token lives on
		b := adm(e, func(x *AdmissionRow) { x.Seq = 4 })
		require.NoError(t, e.repo.InsertAdmission(ctx, b))
		require.NoError(t, e.repo.MarkReleasedAndAdvance(ctx, nil, []string{b.JTI}, "c1", nil))
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT released_at, revoked_at FROM waiting_room_admission WHERE jti = $1`, b.JTI).
			Scan(&released, &revoked))
		require.NotNil(t, released)
		require.Nil(t, revoked)
	})

	t.Run("paidReleases carries the remaining lifetime", func(t *testing.T) {
		e := top.reset(t)
		a := adm(e, func(a *AdmissionRow) {
			a.RedeemedAt = time.Now().Add(-time.Minute)
			a.ExpiresAt = time.Now().Add(5 * time.Minute)
		})
		require.NoError(t, e.repo.InsertAdmission(ctx, a))
		rel, err := e.repo.PaidReleases(ctx, a.CustomerID, a.JTI, time.Now())
		require.NoError(t, err)
		require.Len(t, rel, 1)
		require.Equal(t, a.JTI, rel[0].Jti)
		require.Greater(t, rel[0].TtlMs, int64(290_000))
		require.LessOrEqual(t, rel[0].TtlMs, int64(300_000))
		require.True(t, rel[0].End, "named by the order: ended")
		rel, err = e.repo.PaidReleases(ctx, a.CustomerID, "", time.Now())
		require.NoError(t, err)
		require.Len(t, rel, 1)
		require.False(t, rel[0].End, "the no-jti customer match only frees the slot")
	})

	t.Run("maxIssuedSeq", func(t *testing.T) {
		e := top.reset(t)
		m, err := e.repo.MaxIssuedSeq(ctx, e.sid)
		require.NoError(t, err)
		require.Equal(t, int64(0), m)
		require.NoError(t, e.repo.UpsertTicketsSync(ctx, e.sid, []TicketRow{ticket(func(r *TicketRow) { r.Seq = i64(8) })}))
		require.NoError(t, e.repo.InsertAdmission(ctx, adm(e, func(a *AdmissionRow) { a.Seq = 12 })))
		m, _ = e.repo.MaxIssuedSeq(ctx, e.sid)
		require.Equal(t, int64(12), m)
	})

	t.Run("serving log append/query/latest", func(t *testing.T) {
		e := top.reset(t)
		l, err := e.repo.LatestServing(ctx, e.sid)
		require.NoError(t, err)
		require.Nil(t, l)
		for _, r := range []ServingLogRow{{e.sid, 1000, 10, 20}, {e.sid, 2000, 30, 40}, {e.sid, 2000, 30, 40}} {
			require.NoError(t, e.repo.AppendServingLog(ctx, r))
		}
		got, err := e.repo.ServingLog(ctx, e.sid, 1500)
		require.NoError(t, err)
		require.Equal(t, []ServingPoint{{ActiveClockMs: 2000, Serving: 30}}, got)
		got, _ = e.repo.ServingLog(ctx, e.sid, 0)
		require.Len(t, got, 2)
		l, _ = e.repo.LatestServing(ctx, e.sid)
		require.Equal(t, &LatestServing{Serving: 30, Issued: 40, ActiveClockMs: 2000}, l)
	})

	t.Run("audit inserts a row", func(t *testing.T) {
		e := top.reset(t)
		actor := uuid.NewString()
		require.NoError(t, e.repo.Audit(ctx, actor, "wr.pause", "session:"+e.sid, map[string]any{"why": "test"}, nil))
		var gotActor, action, details string
		require.NoError(t, e.pool.QueryRow(ctx, `SELECT actor::text, action, details::text FROM audit_log`).Scan(&gotActor, &action, &details))
		require.Equal(t, actor, gotActor)
		require.Equal(t, "wr.pause", action)
		require.JSONEq(t, `{"why":"test"}`, details)
	})
}

func TestCreateSession(t *testing.T) {
	top := startTop(t)
	e := top.reset(t)
	prev, _ := e.repo.LiveSession(ctx, "main")
	_, err := e.repo.CreateSession(ctx, NewSession{PrequeueAt: time.Now(), OpensAt: time.Now(), Rate: 70, CreatedBy: uuid.NewString()}, nil)
	require.Error(t, err)
	_, err = e.repo.UpdateSessionState(ctx, e.sid, core.SessionEnded, allStates)
	require.NoError(t, err)
	opensAt := time.Now().UTC().Add(2 * time.Minute).Truncate(time.Millisecond)
	s, err := e.repo.CreateSession(ctx, NewSession{PrequeueAt: time.Now().Add(-time.Minute), OpensAt: opensAt, Rate: 50, CreatedBy: uuid.NewString()}, nil)
	require.NoError(t, err)
	require.Equal(t, core.SessionScheduled, s.State)
	require.Equal(t, "main", s.QueueID)
	require.Equal(t, prev.Epoch+1, s.Epoch)
	require.Equal(t, 50, s.Rate)
	require.True(t, opensAt.Equal(s.OpensAt))
	require.Equal(t, 150, s.HoldRate)
	require.Equal(t, "managed", s.TurnstileMode)
	live, _ := e.repo.LiveSession(ctx, "main")
	require.Equal(t, s.ID, live.ID)

	// inside a caller's transaction
	_, err = e.repo.UpdateSessionState(ctx, s.ID, core.SessionEnded, allStates)
	require.NoError(t, err)
	require.NoError(t, e.repo.Tx(ctx, func(tx Querier) error {
		_, err := e.repo.CreateSession(ctx, NewSession{PrequeueAt: time.Now(), OpensAt: time.Now(), Rate: 9, CreatedBy: uuid.NewString()}, tx)
		return err
	}))
}

func TestResolveQueue(t *testing.T) {
	top := startTop(t)
	e := top.reset(t)
	ev := uuid.NewString()
	seed := func(state, qid, pre string) string {
		id := uuid.NewString()
		_, err := e.pool.Exec(ctx, `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate, created_by)
      VALUES ($1,$2,1,$3,`+pre+`,now(),70,$4)`, id, qid, state, uuid.NewString())
		require.NoError(t, err)
		return id
	}
	reset := func() { e.truncateAll(t) }
	resolve := func(event string) (string, bool) {
		q, live, err := e.repo.ResolveQueue(ctx, event)
		require.NoError(t, err)
		return q, live
	}
	reset()
	q, live := resolve(ev)
	require.Equal(t, "", q)
	require.False(t, live)

	// main live: an event is gated only by its own queue, main is never its answer
	seed("ACTIVE", "main", "now()")
	q, live = resolve(ev)
	require.Equal(t, "", q)
	require.False(t, live)
	q, live = resolve("") // no event: nothing (main is not an event's answer)
	require.Equal(t, "", q)
	require.False(t, live)

	seed("PREQUEUE", ev, "now() - interval '1 minute'")
	q, live = resolve(ev)
	require.Equal(t, ev, q)
	require.True(t, live)
	qs, err := e.repo.LiveQueues(ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"main", ev}, qs)

	reset()
	seed("ACTIVE", "main", "now()")
	seed("SCHEDULED", ev, "now() + interval '1 hour'")
	q, live = resolve(ev)
	require.Equal(t, "", q, "scheduled: not live yet (the guard refuses QUEUE_NOT_OPEN), and never main")
	require.False(t, live)

	reset()
	seed("ENDED", ev, "now() - interval '1 hour'")
	q, live = resolve(ev)
	require.Equal(t, "", q)
	require.False(t, live)
	seed("ACTIVE", "main", "now()")
	q, live = resolve(ev)
	require.Equal(t, "", q)
	require.False(t, live)
}

func TestCreateSessionEventQueue(t *testing.T) {
	top := startTop(t)
	e := top.reset(t)
	a, b := uuid.NewString(), uuid.NewString()
	mk := func(ev string) (*SessionRow, error) {
		return e.repo.CreateSession(ctx, NewSession{PrequeueAt: time.Now(), OpensAt: time.Now().Add(time.Hour), Rate: 5,
			CreatedBy: uuid.NewString(), QueueID: ev, EventID: &ev}, nil)
	}
	sa, err := mk(a)
	require.NoError(t, err)
	sb, err := mk(b)
	require.NoError(t, err)
	require.Equal(t, a, sa.QueueID)
	require.Equal(t, 1, sa.Epoch)
	require.Equal(t, 1, sb.Epoch)
	_, err = mk(a)
	require.Error(t, err)

	all, err := e.repo.ListSessionsFiltered(ctx, SessionFilter{}, 50)
	require.NoError(t, err)
	require.Len(t, all, 3) // seeded main + a + b
	only, err := e.repo.ListSessionsFiltered(ctx, SessionFilter{EventID: &a}, 50)
	require.NoError(t, err)
	require.Len(t, only, 1)
	require.Equal(t, sa.ID, only[0].ID)
}
