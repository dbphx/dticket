package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"sync/atomic"
	"time"
)

// LeaderTTL is LEADER_TTL_MS.
const LeaderTTL = 3 * time.Second

// DefaultLeaderID is `${hostname}-${pid}-${8 hex}`.
func DefaultLeaderID() string {
	host, _ := os.Hostname()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(b))
}

// leaderStore is the Redis surface of LeaderLock (*store.Store).
type leaderStore interface {
	AcquireLeader(ctx context.Context, id string, ttl time.Duration) (bool, error)
	RenewLeader(ctx context.Context, id string, ttlMs int64) (bool, error)
}

// LeaderLock is spec 06 §6.1 step 1 / §9.2. Acquire (SET NX PX) when not held, otherwise renew (Lua compare
// + PEXPIRE). A failed renew means another instance took over: the caller must stop mutating at once.
type LeaderLock struct {
	store leaderStore
	id    string
	ttl   time.Duration
	held  atomic.Bool
}

func NewLeaderLock(s leaderStore, id string, ttl time.Duration) *LeaderLock {
	if ttl <= 0 {
		ttl = LeaderTTL
	}
	return &LeaderLock{store: s, id: id, ttl: ttl}
}

func (l *LeaderLock) ID() string { return l.id }

// IsHeld is safe from any goroutine.
func (l *LeaderLock) IsHeld() bool { return l.held.Load() }

// Ensure: gained is true on the tick that (re)acquires leadership. An error leaves the held flag as it was
// (the TS throw does the same).
func (l *LeaderLock) Ensure(ctx context.Context) (leader, gained bool, err error) {
	if l.held.Load() {
		ok, err := l.store.RenewLeader(ctx, l.id, l.ttl.Milliseconds())
		if err != nil {
			return false, false, err
		}
		if ok {
			return true, false, nil
		}
		l.held.Store(false)
		return false, false, nil
	}
	ok, err := l.store.AcquireLeader(ctx, l.id, l.ttl)
	if err != nil {
		return false, false, err
	}
	if !ok {
		// renew covers a key that already carries our id (e.g. a lost renew reply)
		if ok, err = l.store.RenewLeader(ctx, l.id, l.ttl.Milliseconds()); err != nil {
			return false, false, err
		}
	}
	l.held.Store(ok)
	return ok, ok, nil
}

// GO-API-124 F3: a tick's PG work is bounded below the lease. Each PG call of a tick gets TickPGCallTimeout,
// and every call of the tick ends by TickPGBudget after the tick started; a call past it fails at once (an
// unknown read / failed write: the §9.2 outage path). Calls outside a tick (jobs) keep their own deadlines.
const (
	TickPGCallTimeout = time.Second
	TickPGBudget      = 2 * time.Second
)
