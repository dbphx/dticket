//go:build int

package httpapi

// Review Focus #1 (client disconnect mid-redeem) and the http-role PG deadline (TS pool query_timeout 3 s).

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

// settledOrRolledBack: the admission row exists and the entry holds its JWT, or nothing was admitted
// (no row, entry WAITING, `active` empty). Never a reservation without a row.
func settledOrRolledBack(t *testing.T, e *env, c caller) (settled bool, ok bool) {
	rows := e.admissionRows(t, c.cid)
	en := e.entry(t, c.cid)
	if len(rows) == 1 && en.Status == core.EntryAdmitted && en.AdmJwt != nil && *en.AdmJwt == rows[0].token &&
		len(e.activeMembers(t)) == 1 {
		return true, true
	}
	if len(rows) == 0 && en.Status == core.EntryWaiting && en.Jti == nil && len(e.activeMembers(t)) == 0 {
		return false, true
	}
	return false, false
}

func TestRedeemSurvivesClientCancel(t *testing.T) {
	e := startEnv(t)

	t.Run("request context cancelled right after the reservation (in process)", func(t *testing.T) {
		e.seed(t, "")
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		a := e.makeApp(t, func(d *Deps) { d.AfterReserve = func(string, string) { cancel() } })
		c := e.joinCalled(t, a)
		r := a.inject(ctx, "POST", "/wr/v1/redeem", map[string]any{"ticket": c.ticket}, authH(c.auth))
		require.Error(t, ctx.Err(), "the hook cancelled the request")
		settled, ok := settledOrRolledBack(t, e, c)
		require.True(t, ok, "reservation without an admission row (status %d: %s)", r.code, r.body)
		// the post-reservation work ran to completion on a detached context
		require.True(t, settled)
		require.Equal(t, 200, r.code, string(r.body))
	})

	t.Run("client disconnects over a real connection right after the reservation", func(t *testing.T) {
		e.seed(t, "")
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		reserved := make(chan struct{})
		a := e.makeApp(t, func(d *Deps) {
			d.AfterReserve = func(string, string) {
				cancel()
				<-reserved // let the client see the disconnect before the handler goes on
			}
		})
		c := e.joinCalled(t, a)
		srv := httptest.NewServer(a.srv)
		defer srv.Close()
		req, err := http.NewRequestWithContext(ctx, "POST", srv.URL+"/wr/v1/redeem", strings.NewReader(`{"ticket":"`+c.ticket+`"}`))
		require.NoError(t, err)
		req.Header.Set("content-type", "application/json")
		req.Header.Set("authorization", c.auth)
		_, err = srv.Client().Do(req)
		require.Error(t, err)
		close(reserved)
		deadline := time.Now().Add(5 * time.Second)
		for {
			settled, ok := settledOrRolledBack(t, e, c)
			if ok {
				require.True(t, settled, "the admission was rolled back although nothing failed")
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("after 5 s: a reservation without an admission row")
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}

func TestHTTPPGDeadline(t *testing.T) {
	e := startEnv(t)
	require.Equal(t, 3*time.Second, HTTPPGQueryTimeout)

	t.Run("a hung admission INSERT fails after 3 s like the TS query_timeout: 503 WR_RECOVERING, reservation rolled back", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		tx, err := e.pool.Begin(bg)
		require.NoError(t, err)
		_, err = tx.Exec(bg, `LOCK TABLE waiting_room_admission IN ACCESS EXCLUSIVE MODE`)
		require.NoError(t, err)
		unlock := releaseAfter(tx, 12*time.Second) // without a deadline the request would hang on the lock
		start := time.Now()
		r := a.redeem(c.auth, map[string]any{"ticket": c.ticket})
		took := time.Since(start)
		unlock()
		require.Equal(t, 503, r.code, string(r.body))
		require.Equal(t, "WR_RECOVERING", r.errCode(t))
		require.Equal(t, "5", r.header.Get("Retry-After"))
		// INSERT (3 s) then the settle lookup (3 s), as TS: two query timeouts
		require.GreaterOrEqual(t, took, 3*time.Second)
		require.Less(t, took, 9*time.Second)
		settled, ok := settledOrRolledBack(t, e, c)
		require.True(t, ok)
		require.False(t, settled)
		r = a.redeem(c.auth, map[string]any{"ticket": c.ticket})
		require.Equal(t, 200, r.code, string(r.body))
	})

	t.Run("a hung session lookup on /status is bounded too (served from Redis)", func(t *testing.T) {
		e.seed(t, "")
		require.NoError(t, e.rdb.Set(bg, e.k.Status, `{"state":"ACTIVE"}`, 0).Err())
		a := e.makeApp(t, nil)
		tx, err := e.pool.Begin(bg)
		require.NoError(t, err)
		_, err = tx.Exec(bg, `LOCK TABLE waiting_room_session IN ACCESS EXCLUSIVE MODE`)
		require.NoError(t, err)
		unlock := releaseAfter(tx, 12*time.Second)
		start := time.Now()
		r := a.do("GET", "/wr/v1/status", nil, nil)
		took := time.Since(start)
		unlock()
		require.Equal(t, 200, r.code, string(r.body))
		require.JSONEq(t, `{"state":"ACTIVE"}`, string(r.body))
		require.Less(t, took, 5*time.Second)
	})

	t.Run("admin PG calls get the same 3 s deadline: a read and a write transaction answer 503, not hang", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		tx, err := e.pool.Begin(bg)
		require.NoError(t, err)
		_, err = tx.Exec(bg, `LOCK TABLE waiting_room_session IN ACCESS EXCLUSIVE MODE`)
		require.NoError(t, err)
		unlock := releaseAfter(tx, 20*time.Second)
		defer unlock()
		h := map[string]string{"x-dev-staff": uuid.NewString()}
		for _, req := range []struct {
			method, url string
			body        any
		}{
			{"GET", adminBase + "/" + sid, nil},
			{"PATCH", adminBase + "/" + sid, map[string]any{"messageVi": "x"}},
		} {
			start := time.Now()
			r := a.do(req.method, req.url, req.body, h)
			took := time.Since(start)
			require.Equal(t, 503, r.code, string(r.body))
			require.Equal(t, "WR_RECOVERING", r.errCode(t))
			require.GreaterOrEqual(t, took, 3*time.Second, req.method)
			require.Less(t, took, 5*time.Second, req.method)
		}
	})
}

// releaseAfter rolls tx back after d (a safety net so a missing deadline fails the test instead of hanging
// it); the returned func rolls back now. Either way only once.
func releaseAfter(tx pgx.Tx, d time.Duration) func() {
	var once sync.Once
	release := func() { once.Do(func() { _ = tx.Rollback(bg) }) }
	timer := time.AfterFunc(d, release)
	return func() { timer.Stop(); release() }
}

// G1 (benchmark): a Redis that stalls past go-redis's 3 s read timeout is an outage → 503 WR_RECOVERING with
// Retry-After 5, never 500 INTERNAL (§7 preamble; TS/ioredis never times out a command).
func TestRedisStallIs503(t *testing.T) {
	e := startEnv(t)
	require503 := func(t *testing.T, a *app, rs ...*resp) {
		t.Helper()
		for _, r := range rs {
			require.Equal(t, 503, r.code, string(r.body))
			require.Equal(t, "WR_RECOVERING", r.errCode(t))
			require.Equal(t, "5", r.header.Get("Retry-After"))
		}
		require.False(t, a.logs.has(slog.LevelError, "unhandled error"))
	}

	t.Run("bare i/o timeout as go-redis surfaced it in the failover run (wrRedeem: i/o timeout)", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		a.st.redeem = func(context.Context, string, int64, string) (store.RedeemOutcome, error) {
			return store.RedeemOutcome{}, fmt.Errorf("wrRedeem: %w", os.ErrDeadlineExceeded)
		}
		red := a.redeem(c.auth, map[string]any{"ticket": c.ticket})
		a.st.readCfg = func(context.Context) (*store.WrCfg, error) { return nil, os.ErrDeadlineExceeded }
		me := a.me(c.auth)
		require503(t, a, red, me)
	})

	t.Run("a real Redis stall (CLIENT PAUSE) longer than the read timeout and its retries", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		pauser := redis.NewClient(&redis.Options{Addr: e.rdb.Options().Addr})
		defer pauser.Close()
		const pause = 15 * time.Second
		require.NoError(t, pauser.Do(bg, "CLIENT", "PAUSE", pause.Milliseconds(), "ALL").Err())
		pausedAt := time.Now()
		defer func() { // let the pause run out so the cleanup (FLUSHDB, app close) works
			if d := pause - time.Since(pausedAt); d > 0 {
				time.Sleep(d + 100*time.Millisecond)
			}
		}()
		var wg sync.WaitGroup
		var me, red *resp
		wg.Add(2)
		go func() { defer wg.Done(); me = a.me(c.auth) }()
		go func() { defer wg.Done(); red = a.redeem(c.auth, map[string]any{"ticket": c.ticket}) }()
		wg.Wait()
		require503(t, a, red, me)
	})
}

// TestRedisOOMIs503 (B1, chaos CH-13): Redis at maxmemory with noeviction refuses writes ("OOM command not
// allowed", "EXECABORT" for a MULTI): join and redeem answer 503 WR_RECOVERING with Retry-After, not 500.
func TestRedisOOMIs503(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	a := e.makeApp(t, nil)
	c := e.joinCalled(t, a)
	_, auth := e.token(t)
	admin := redis.NewClient(&redis.Options{Addr: e.rdb.Options().Addr})
	defer admin.Close()
	require.NoError(t, admin.ConfigSet(bg, "maxmemory-policy", "noeviction").Err())
	require.NoError(t, admin.ConfigSet(bg, "maxmemory", "1").Err())
	defer func() { require.NoError(t, admin.ConfigSet(bg, "maxmemory", "0").Err()) }()
	for _, r := range []*resp{
		a.join(auth, map[string]any{"turnstileToken": "pass"}),
		a.redeem(c.auth, map[string]any{"ticket": c.ticket}),
	} {
		require.Equal(t, 503, r.code, string(r.body))
		require.Equal(t, "WR_RECOVERING", r.errCode(t))
		require.Equal(t, "5", r.header.Get("Retry-After"))
	}
	require.False(t, a.logs.has(slog.LevelError, "unhandled error"))
}

// Shutdown ordering: the TicketWriter's final flush (tickets = durable queue positions) runs before the
// best-effort flag settle/flush, so a flag evaluation that never settles cannot keep it from running. Close's
// ctx (5 s) is the budget of the whole shutdown: the final flush (a PG upsert, slow on a loaded CI host) must
// not race a 1 s deadline here; that the stuck evaluation does not hold Close past its ctx is
// TestCloseNotHeldByStuckFlags.
func TestCloseFlushesWriterBeforeFlags(t *testing.T) {
	e := startEnv(t)
	sid := e.seed(t, "")
	a := e.makeApp(t, nil)
	c := e.joinCalled(t, a) // buffered: writer interval 1 h
	require.Nil(t, e.ticketRow(t, sid, c.cid))

	a.srv.Flags().inflight.Add(1) // an evaluation stuck until released
	defer a.srv.Flags().inflight.Done()
	ctx, cancel := context.WithTimeout(bg, 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.srv.Close(ctx) }()
	select {
	case err := <-done:
		require.NoError(t, err, "the writer's final flush")
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return within its ctx")
	}
	require.NotNil(t, e.ticketRow(t, sid, c.cid), "the writer's final flush ran")
}

// A flag evaluation that never settles cannot hold Close past its ctx (nothing buffered in the writer: the
// final flush has nothing to do, the whole budget goes to the flags).
func TestCloseNotHeldByStuckFlags(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	a := e.makeApp(t, nil)

	a.srv.Flags().inflight.Add(1) // an evaluation stuck until released
	defer a.srv.Flags().inflight.Done()
	ctx, cancel := context.WithTimeout(bg, time.Second)
	defer cancel()
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- a.srv.Close(ctx) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return within its ctx: a stuck flag evaluation holds shutdown")
	}
	require.Less(t, time.Since(start), 2*time.Second)
}

// A client that drops /wr/v1/status mid-request must not make the server cache "PG unknown" for 1 s: the
// PG lookup runs on the detached context like every other route.
func TestStatusClientCancelDoesNotPoisonSessionCache(t *testing.T) {
	e := startEnv(t)
	e.reset(t) // no live session in PG → OFF
	a := e.makeApp(t, nil)
	ctx, cancel := context.WithCancel(bg)
	cancel()
	_ = a.inject(ctx, "GET", "/wr/v1/status", nil, nil)
	r := a.do("GET", "/wr/v1/status", nil, nil)
	require.Equal(t, 200, r.code, string(r.body))
	require.Equal(t, "OFF", r.json(t)["state"])
}
