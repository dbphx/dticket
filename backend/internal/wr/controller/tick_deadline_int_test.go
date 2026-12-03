//go:build int

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/pg"
)

// hangRepo: LiveSession blocks until its ctx is done (or 5 s): PG stuck behind the pooler's queue.
type hangRepo struct{ *spyRepo }

func (h hangRepo) LiveSession(ctx context.Context, qid string) (*pg.SessionRow, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Second):
		return h.spyRepo.LiveSession(ctx, qid)
	}
}

// GO-API-124 F3 (stress R8): the tick's PG calls had no deadline while the leader lease is 3 s and renewed only
// at the start of a tick: a slow PG made a tick outlive the lease ("caller is not the leader" mid-tick). Each PG
// call of a tick ends by the tick's PG budget (TickPGBudget < LeaderTTL);
// a PG that does not answer in time is an unknown read (the §9.2 outage path), the tick goes on and keeps the lease.
func TestTickPGDeadline(t *testing.T) {
	e := startEnv(t)
	e.run(t, "a hung PG read ends at its deadline; the tick finishes well inside the lease and stays leader", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 1_000)
		hn := e.makeController(t, t0+10_000, func(d *Deps) { d.Repo = hangRepo{e.srp} })
		start := time.Now()
		r := hn.tick(t)
		took := time.Since(start)
		require.True(t, r.Leader)
		// review round 1: no per-call cap any more, the hung call gets the whole budget; the tick still ends well
		// inside the lease
		require.Less(t, took, TickPGBudget+500*time.Millisecond, "tick took %s", took)
		require.Less(t, took, LeaderTTL)
		require.Less(t, TickPGBudget, LeaderTTL)
		ttl := e.rdb.PTTL(bg, e.k.Leader).Val()
		require.Greater(t, ttl, LeaderTTL/2, "the lease is still ours and fresh")
	})
}
