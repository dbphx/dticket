package controller

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeRole struct {
	qid     string
	running atomic.Bool
	stopped atomic.Bool
}

func (f *fakeRole) Start(context.Context) error { f.running.Store(true); return nil }
func (f *fakeRole) Stop(context.Context) error {
	f.running.Store(false)
	f.stopped.Store(true)
	return nil
}
func (f *fakeRole) ID() string    { return "fake-" + f.qid }
func (f *fakeRole) Running() bool { return f.running.Load() }

// a role that fails to build (or panics) is logged and retried on the next poll; the others keep running;
// a PG error on LiveQueues stops nothing.
func TestSupervisorIsolatesRoleFailures(t *testing.T) {
	const a, b = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	var mu sync.Mutex
	roles := map[string][]*fakeRole{}
	var failsLeft atomic.Int32
	failsLeft.Store(2)
	var live atomic.Pointer[[]string]
	var pgDown atomic.Bool
	set := func(qs ...string) { live.Store(&qs) }
	set(a, b)

	s := NewSupervisor(SupervisorOptions{Poll: 20 * time.Millisecond, Linger: 50 * time.Millisecond, Logger: slog.New(slog.DiscardHandler)})
	s.newRole = func(qid string) (role, error) {
		if qid == b {
			switch failsLeft.Add(-1) {
			case 1:
				return nil, errors.New("boom")
			case 0:
				panic("kaboom")
			}
		}
		r := &fakeRole{qid: qid}
		mu.Lock()
		roles[qid] = append(roles[qid], r)
		mu.Unlock()
		return r, nil
	}
	s.live = func(context.Context) ([]string, error) {
		if pgDown.Load() {
			return nil, errors.New("pg down")
		}
		return *live.Load(), nil
	}
	s.isOff = func(context.Context, string) (bool, error) { return true, nil }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	require.Eventually(t, func() bool { return len(s.Queues()) == 3 }, 2*time.Second, 5*time.Millisecond)
	require.Equal(t, []string{a, b, "main"}, s.Queues())
	mu.Lock()
	require.Len(t, roles[a], 1, "a kept its one role while b failed")
	mu.Unlock()

	pgDown.Store(true)
	time.Sleep(200 * time.Millisecond)
	require.Len(t, s.Queues(), 3, "a PG error stops nothing")
	pgDown.Store(false)

	set(b) // a ended
	require.Eventually(t, func() bool { return len(s.Queues()) == 2 }, 2*time.Second, 5*time.Millisecond)
	mu.Lock()
	require.True(t, roles[a][0].stopped.Load())
	mu.Unlock()

	cancel()
	require.NoError(t, <-done)
	require.Empty(t, s.Queues())
	mu.Lock()
	defer mu.Unlock()
	for _, q := range []string{"main", b} {
		require.True(t, roles[q][len(roles[q])-1].stopped.Load(), q)
	}
}

// a lingering role is kept until its queue's status says OFF.
func TestSupervisorStopsOnlyAfterOff(t *testing.T) {
	const a = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	s := NewSupervisor(SupervisorOptions{Poll: 10 * time.Millisecond, Linger: 30 * time.Millisecond, Logger: slog.New(slog.DiscardHandler)})
	s.newRole = func(qid string) (role, error) { return &fakeRole{qid: qid}, nil }
	var liveA, off atomic.Bool
	liveA.Store(true)
	s.live = func(context.Context) ([]string, error) {
		if liveA.Load() {
			return []string{a}, nil
		}
		return nil, nil
	}
	s.isOff = func(context.Context, string) (bool, error) { return off.Load(), nil }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Run(ctx) }()
	require.Eventually(t, func() bool { return len(s.Queues()) == 2 }, time.Second, 5*time.Millisecond)
	liveA.Store(false)
	time.Sleep(200 * time.Millisecond)
	require.Len(t, s.Queues(), 2, "not OFF yet: kept")
	off.Store(true)
	require.Eventually(t, func() bool { return len(s.Queues()) == 1 }, time.Second, 5*time.Millisecond)
}
