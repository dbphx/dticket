//go:build int

package controller

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
)

// slowRepo answers every call after its latency (or when the call's ctx ends first): a slow but working PG.
type slowRepo struct {
	Repo
	latency atomic.Int64 // ns
}

func (s *slowRepo) wait(ctx context.Context) error {
	d := time.Duration(s.latency.Load())
	if d == 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (s *slowRepo) LiveSession(ctx context.Context, qid string) (*pg.SessionRow, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.Repo.LiveSession(ctx, qid)
}

func (s *slowRepo) SessionByID(ctx context.Context, id string) (*pg.SessionRow, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.Repo.SessionByID(ctx, id)
}

func (s *slowRepo) UpdateSessionState(ctx context.Context, id string, st core.SessionState, from []core.SessionState) (bool, error) {
	if err := s.wait(ctx); err != nil {
		return false, err
	}
	return s.Repo.UpdateSessionState(ctx, id, st, from)
}

func (s *slowRepo) RaiseCeiling(ctx context.Context, sid string, n int64) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	return s.Repo.RaiseCeiling(ctx, sid, n)
}

func (s *slowRepo) AppendServingLog(ctx context.Context, x pg.ServingLogRow) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	return s.Repo.AppendServingLog(ctx, x)
}

func (s *slowRepo) Audit(ctx context.Context, actor, action, target string, details any, c pg.Querier) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	return s.Repo.Audit(ctx, actor, action, target, details, c)
}

func (s *slowRepo) ActiveAdmissionHolds(ctx context.Context, sid string, now time.Time) ([]pg.AdmissionHold, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.Repo.ActiveAdmissionHolds(ctx, sid, now)
}

func (s *slowRepo) SyncHoldsUsed(ctx context.Context, rows []pg.HoldsUsed) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	return s.Repo.SyncHoldsUsed(ctx, rows)
}

func (s *slowRepo) LatestServing(ctx context.Context, sid string) (*pg.LatestServing, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.Repo.LatestServing(ctx, sid)
}

func (s *slowRepo) OpenBatch(ctx context.Context, sid string) (*pg.OpenBatchRow, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.Repo.OpenBatch(ctx, sid)
}

func (s *slowRepo) PersistAutoHardPause(ctx context.Context, id string, at time.Time, reason string) (bool, error) {
	if err := s.wait(ctx); err != nil {
		return false, err
	}
	return s.Repo.PersistAutoHardPause(ctx, id, at, reason)
}

func (s *slowRepo) UpsertTicketsSync(ctx context.Context, sid string, rows []pg.TicketRow) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	return s.Repo.UpsertTicketsSync(ctx, sid, rows)
}

func (s *slowRepo) CarriedOrders(ctx context.Context, qid, sid string) ([]pg.CarriedOrder, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.Repo.CarriedOrders(ctx, qid, sid)
}

// Review round 1, item 4: a slow but working PG (~1.5 s per call) spends the tick's PG budget every tick. Calls
// cut short by the budget are not an outage: no automatic hard pause after 30 s, and the serving log rows the
// budget skipped are written once PG is fast again (no gap).
func TestSlowPGIsNotAnOutage(t *testing.T) {
	e := startEnv(t)
	e.run(t, "1.5 s per PG call for 40 s: no hard pause; the serving log catches up", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		slow := &slowRepo{Repo: e.srp}
		hn := e.makeController(t, t0+10_000, func(d *Deps) { d.Repo = slow })
		hn.tick(t) // fast first tick
		slow.latency.Store(int64(1500 * time.Millisecond))
		ticks := 1
		for range 8 { // 8 × 5 s of the controller's clock: past the 30 s outage pause
			hn.clock.add(5_000)
			r := hn.tick(t)
			require.True(t, r.Leader)
			ticks++
		}
		require.False(t, e.cfg(t).HardPause, "a slow PG is not an outage: no automatic hard pause")
		slow.latency.Store(0)
		hn.clock.add(1_000)
		hn.tick(t)
		ticks++
		var rows, distinct int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*), count(DISTINCT active_clock_ms) FROM waiting_room_serving_log
		  WHERE session_id = $1`, sid).Scan(&rows, &distinct))
		require.Equal(t, ticks, rows, "every advancing tick has its serving log row once PG is fast again")
	})
}
