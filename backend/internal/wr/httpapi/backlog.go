package httpapi

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

const backlogCacheMs = 1_000

// Backlog is one estimate: the spec 06 §6.3 backlog and the effective rate it was computed for.
type Backlog struct{ Backlog, EffRate float64 }

type backlogStats interface {
	StatsWindow(ctx context.Context, fromSec, toSec int64) (map[store.StatsField]int64, error)
}

// BacklogEstimator approximates the §6.3 backlog from `stats:{sec}` for the WR_BUSY retry hint (§7.3).
// Precision is not critical, so one estimate is shared by every 429 of the same second.
type BacklogEstimator struct {
	store backlogStats
	clock func() int64

	mu    sync.Mutex
	at    int64
	key   string
	val   Backlog
	valid bool
}

// NewBacklogEstimator: clock nil = wall clock (ms).
func NewBacklogEstimator(s backlogStats, clock func() int64) *BacklogEstimator {
	if clock == nil {
		clock = func() int64 { return time.Now().UnixMilli() }
	}
	return &BacklogEstimator{store: s, clock: clock}
}

func (b *BacklogEstimator) Estimate(ctx context.Context, cfg *store.WrCfg) (Backlog, error) {
	now := b.clock()
	effRate := cfg.Rate * cfg.BrakeFactor
	key := fmt.Sprintf("%s:%v", cfg.SessionID, effRate)
	b.mu.Lock()
	if b.valid && b.key == key && now-b.at < backlogCacheMs {
		v := b.val
		b.mu.Unlock()
		return v, nil
	}
	b.mu.Unlock()
	sec := now / 1000
	last60, err := b.store.StatsWindow(ctx, sec-59, sec)
	if err != nil {
		return Backlog{}, err
	}
	ratioWin, err := b.store.StatsWindow(ctx, sec-120, sec-20)
	if err != nil {
		return Backlog{}, err
	}
	ratio := core.ComputeRedeemRatio(float64(ratioWin["redeems"]), float64(ratioWin["called"]), float64(now-cfg.OpensAt)/1000)
	v := Backlog{Backlog: core.ComputeBacklog(float64(last60["called"]), float64(last60["redeems"]), ratio), EffRate: effRate}
	b.mu.Lock()
	b.at, b.key, b.val, b.valid = now, key, v, true
	b.mu.Unlock()
	return v, nil
}
