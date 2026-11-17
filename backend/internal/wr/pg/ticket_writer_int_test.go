//go:build int

package pg

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func count(t *testing.T, e *repoEnv) int {
	var n int
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*)::int FROM waiting_room_ticket`).Scan(&n))
	return n
}

// proxy is a TCP proxy in front of PG; close() severs every connection and refuses new ones (a real outage).
type proxy struct {
	target string
	addr   string
	mu     sync.Mutex
	ln     net.Listener
	conns  map[net.Conn]struct{}
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	a := l.Addr().String()
	require.NoError(t, l.Close())
	return a
}

func (p *proxy) open(t *testing.T) {
	ln, err := net.Listen("tcp", p.addr)
	require.NoError(t, err)
	p.mu.Lock()
	p.ln, p.conns = ln, map[net.Conn]struct{}{}
	p.mu.Unlock()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u, err := net.Dial("tcp", p.target)
			if err != nil {
				_ = c.Close()
				continue
			}
			p.mu.Lock()
			p.conns[c], p.conns[u] = struct{}{}, struct{}{}
			p.mu.Unlock()
			go func() { _, _ = io.Copy(u, c); _ = u.Close(); _ = c.Close() }()
			go func() { _, _ = io.Copy(c, u); _ = u.Close(); _ = c.Close() }()
		}
	}()
}

func (p *proxy) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ln != nil {
		_ = p.ln.Close()
		p.ln = nil
	}
	for c := range p.conns {
		_ = c.Close()
	}
	p.conns = nil
}

func TestTicketWriter(t *testing.T) {
	top := startTop(t)

	t.Run("coalesces multiple updates for same cid to the latest", func(t *testing.T) {
		e := top.reset(t)
		w := NewTicketWriter(e.repo, quiet)
		t0 := time.Now().UTC()
		a := ticket(func(r *TicketRow) { r.UpdatedAt = t0 })
		require.NoError(t, w.Enqueue(e.sid, a))
		adm := a
		adm.Status, adm.UpdatedAt = "ADMITTED", ms(t0, 10)
		require.NoError(t, w.Enqueue(e.sid, adm))
		old := a
		old.Status, old.UpdatedAt = "ABANDONED", ms(t0, 5) // older: ignored
		require.NoError(t, w.Enqueue(e.sid, old))
		require.NoError(t, w.Flush(ctx))
		require.Equal(t, 1, count(t, e))
		got, _ := e.repo.Ticket(ctx, e.sid, a.CustomerID)
		require.EqualValues(t, "ADMITTED", got.Status)
		require.Equal(t, int64(0), w.LagMs())
	})

	t.Run("flushes rows of several sessions", func(t *testing.T) {
		e := top.reset(t)
		sid2 := e.seedSession(t, "ENDED", "")
		w := NewTicketWriter(e.repo, quiet)
		require.NoError(t, w.Enqueue(e.sid, ticket(nil)))
		require.NoError(t, w.Enqueue(sid2, ticket(nil)))
		require.NoError(t, w.Flush(ctx))
		require.Equal(t, 2, count(t, e))
	})

	t.Run("background interval flushes and Stop flushes once more", func(t *testing.T) {
		e := top.reset(t)
		w := NewTicketWriter(e.repo, quiet, WithInterval(50*time.Millisecond))
		w.Start()
		require.NoError(t, w.Enqueue(e.sid, ticket(nil)))
		require.Eventually(t, func() bool { return count(t, e) == 1 }, 5*time.Second, 20*time.Millisecond)
		require.NoError(t, w.Enqueue(e.sid, ticket(nil)))
		require.NoError(t, w.Stop(ctx))
		require.Equal(t, 2, count(t, e))
	})

	t.Run("errors when maxBuffer is exceeded", func(t *testing.T) {
		e := top.reset(t)
		w := NewTicketWriter(e.repo, quiet, WithMaxBuffer(2))
		require.NoError(t, w.Enqueue(e.sid, ticket(nil)))
		require.NoError(t, w.Enqueue(e.sid, ticket(nil)))
		err := w.Enqueue(e.sid, ticket(nil))
		require.ErrorIs(t, err, ErrBufferFull)
		require.Contains(t, err.Error(), "buffer full")
	})

	t.Run("reports flush errors and keeps rows", func(t *testing.T) {
		w := newTicketWriter(failingUpserter{}, quiet)
		require.NoError(t, w.Enqueue(uuid.NewString(), ticket(nil)))
		require.Error(t, w.Flush(ctx))
		require.GreaterOrEqual(t, w.LagMs(), int64(0))
		require.Equal(t, 1, w.Size())
	})

	t.Run("restore tie-break: on equal updatedAt the row enqueued during the failed flush stays", func(t *testing.T) {
		u := &blockingUpserter{started: make(chan struct{}), fail: make(chan error)}
		w := newTicketWriter(u, quiet)
		sid := uuid.NewString()
		tm := time.Now().UTC()
		a := ticket(func(r *TicketRow) { r.UpdatedAt = tm })
		require.NoError(t, w.Enqueue(sid, a))
		done := make(chan error, 1)
		go func() { done <- w.Flush(ctx) }()
		<-u.started
		adm := a
		adm.Status = "ADMITTED" // same updatedAt, enqueued meanwhile
		require.NoError(t, w.Enqueue(sid, adm))
		u.fail <- errors.New("down")
		require.Error(t, <-done)
		rec := &recordingUpserter{}
		w.up = rec
		require.NoError(t, w.Flush(ctx))
		require.Len(t, rec.rows, 1)
		require.EqualValues(t, "ADMITTED", rec.rows[0].Status)
	})

	t.Run("a hung upsert is bounded by the flush timeout, rows are restored and a later flush succeeds", func(t *testing.T) {
		u := &hangUpserter{release: make(chan struct{})}
		w := newTicketWriter(u, quiet, WithFlushTimeout(100*time.Millisecond))
		sid := uuid.NewString()
		require.NoError(t, w.Enqueue(sid, ticket(nil)))
		start := time.Now()
		err := w.Flush(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Less(t, time.Since(start), 2*time.Second)
		require.Equal(t, 1, w.Size())
		close(u.release)
		require.NoError(t, w.Flush(ctx))
		require.Equal(t, 0, w.Size())
		require.Len(t, u.rows, 1)
	})

	t.Run("concurrent Enqueue with background flush is race free", func(t *testing.T) {
		e := top.reset(t)
		w := NewTicketWriter(e.repo, quiet, WithInterval(5*time.Millisecond))
		w.Start()
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 50; i++ {
					_ = w.Enqueue(e.sid, ticket(nil))
					_ = w.LagMs()
					_ = w.Size()
				}
			}()
		}
		wg.Wait()
		require.NoError(t, w.Stop(ctx))
		require.Equal(t, 400, count(t, e))
	})

	t.Run("keeps rows while PG is down and flushes them after it returns", func(t *testing.T) {
		e := top.reset(t)
		real, err := url.Parse(e.url)
		require.NoError(t, err)
		px := &proxy{target: real.Host, addr: freeAddr(t)}
		px.open(t)
		defer px.close()
		via := *real
		via.Host = px.addr
		pool, err := platform.NewPGPool(ctx, via.String(), 10, 500*time.Millisecond)
		require.NoError(t, err)
		defer pool.Close()
		w := NewTicketWriter(NewRepo(pool), quiet)

		require.NoError(t, w.Enqueue(e.sid, ticket(nil)))
		require.NoError(t, w.Flush(ctx))
		require.Equal(t, 1, count(t, e))

		px.close() // outage
		for i := 0; i < 100; i++ {
			require.NoError(t, w.Enqueue(e.sid, ticket(nil)))
		}
		fctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		require.Error(t, w.Flush(fctx))
		cancel()
		require.Equal(t, 1, count(t, e))
		time.Sleep(60 * time.Millisecond)
		lag := w.LagMs()
		require.GreaterOrEqual(t, lag, int64(50))
		fctx, cancel = context.WithTimeout(ctx, 3*time.Second)
		require.Error(t, w.Flush(fctx)) // still down
		cancel()
		require.GreaterOrEqual(t, w.LagMs(), lag)

		require.NoError(t, w.Enqueue(e.sid, ticket(nil))) // enqueued while down, merges
		px.open(t)                                        // PG back
		require.NoError(t, w.Flush(ctx))
		require.Equal(t, 102, count(t, e))
		require.Equal(t, int64(0), w.LagMs())
	})
}

type failingUpserter struct{}

func (failingUpserter) UpsertTicketsSync(context.Context, string, []TicketRow) error {
	return errors.New("boom")
}

type blockingUpserter struct {
	started chan struct{}
	fail    chan error
}

func (b *blockingUpserter) UpsertTicketsSync(context.Context, string, []TicketRow) error {
	close(b.started)
	return <-b.fail
}

type recordingUpserter struct{ rows []TicketRow }

func (r *recordingUpserter) UpsertTicketsSync(_ context.Context, _ string, rows []TicketRow) error {
	r.rows = append(r.rows, rows...)
	return nil
}

// hangUpserter blocks until its ctx ends (a black-holed connection) unless released.
type hangUpserter struct {
	release chan struct{}
	rows    []TicketRow
}

func (h *hangUpserter) UpsertTicketsSync(ctx context.Context, _ string, rows []TicketRow) error {
	select {
	case <-h.release:
		h.rows = append(h.rows, rows...)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
