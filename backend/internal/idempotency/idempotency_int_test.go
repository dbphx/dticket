//go:build int

package idempotency

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/testkit"
)

func setup(t *testing.T) (context.Context, *pgxpool.Pool, *Store) {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testkit.StartPG(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return ctx, pool, NewStore(pool)
}

func entry(key string) Entry {
	return Entry{Scope: "customer:c1", Key: key, Route: "POST /v1/me/orders", Hash: HashBody([]byte(`{"a":1}`))}
}

// stack mounts the order of 07 §3.1: Lookup → guard (counted) → Begin → handler.
func stack(s *Store, guard *atomic.Int32, h http.Handler) http.Handler {
	g := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if guard != nil {
				guard.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	}
	return LookupMiddleware(s, scopeFn)(g(BeginMiddleware(s)(h)))
}

// okHandler completes the key inside its "business" tx and answers 201, like the orders handler will.
func okHandler(pool *pgxpool.Pool, s *Store, runs *atomic.Int32, sleep time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		e, ok := FromContext(r.Context())
		if !ok {
			api.RenderError(w, 500, "INTERNAL", "no entry", nil)
			return
		}
		body := []byte(`{"order":{"id":"o1"}}`)
		time.Sleep(sleep)
		tx, err := pool.Begin(r.Context())
		if err != nil {
			api.RenderError(w, 500, "INTERNAL", err.Error(), nil)
			return
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if err := s.CompleteTx(r.Context(), tx, e, http.StatusCreated, body); err != nil {
			api.RenderError(w, 500, "INTERNAL", err.Error(), nil)
			return
		}
		if err := tx.Commit(r.Context()); err != nil {
			api.RenderError(w, 500, "INTERNAL", err.Error(), nil)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set(CompletedHeader, "1")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(body)
	})
}

func do(h http.Handler, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(body))
	req.Header.Set("Idempotency-Key", key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func row(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key string) (status string, respStatus *int, found bool) {
	t.Helper()
	err := pool.QueryRow(ctx, `SELECT status, response_status FROM idempotency_key WHERE scope='customer:c1' AND key=$1`, key).
		Scan(&status, &respStatus)
	if err != nil {
		return "", nil, false
	}
	return status, respStatus, true
}

func TestBeginReplay(t *testing.T) {
	ctx, pool, s := setup(t)
	e := entry("k1")

	r, err := s.Begin(ctx, &e)
	require.NoError(t, err)
	require.Nil(t, r, "first Begin proceeds")
	_, _, done, err := s.Lookup(ctx, e)
	require.NoError(t, err)
	require.False(t, done, "IN_PROGRESS is not done")

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }() // a failed require must not leave the pool waiting on Close
	require.NoError(t, s.CompleteTx(ctx, tx, e, 201, []byte(`{"id":"o1"}`)))
	require.NoError(t, tx.Commit(ctx))

	r, err = s.Begin(ctx, &e)
	require.NoError(t, err)
	require.Equal(t, 201, r.Status)
	require.JSONEq(t, `{"id":"o1"}`, string(r.Body))
	st, body, done, err := s.Lookup(ctx, e)
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, 201, st)
	require.JSONEq(t, `{"id":"o1"}`, string(body))

	// through the middleware: the handler runs once; a retry is replayed by Lookup before the guard
	var runs, guard atomic.Int32
	h := stack(s, &guard, okHandler(pool, s, &runs, 0))
	rec := do(h, "k2", `{"showId":"s1","items":[{"t":1}]}`)
	require.Equal(t, 201, rec.Code, rec.Body.String())
	require.Empty(t, rec.Header().Get(CompletedHeader))
	require.Empty(t, rec.Header().Get(ReplayedHeader))
	rec = do(h, "k2", `{"items":[{"t":1}], "showId":"s1"}`) // same JSON, other key order
	require.Equal(t, 201, rec.Code)
	require.Equal(t, "true", rec.Header().Get(ReplayedHeader))
	require.Equal(t, "application/json; charset=utf-8", rec.Header().Get("Content-Type"))
	require.JSONEq(t, `{"order":{"id":"o1"}}`, rec.Body.String())
	require.EqualValues(t, 1, runs.Load())
	require.EqualValues(t, 1, guard.Load(), "a replay does not reach the guard (07 §3.1)")
}

func TestKeyReused(t *testing.T) {
	ctx, pool, s := setup(t)
	e := entry("k1")
	_, err := s.Begin(ctx, &e)
	require.NoError(t, err)

	other := e
	other.Hash = HashBody([]byte(`{"a":2}`))
	_, err = s.Begin(ctx, &other)
	require.ErrorIs(t, err, ErrKeyReused, "in progress, other body")
	otherRoute := e
	otherRoute.Route = "POST /v1/me/orders/o1/cancel"
	_, err = s.Begin(ctx, &otherRoute)
	require.ErrorIs(t, err, ErrKeyReused, "other route")

	require.NoError(t, s.Complete(ctx, e, 201, []byte(`{}`)))
	_, err = s.Begin(ctx, &other)
	require.ErrorIs(t, err, ErrKeyReused, "completed, other body")
	_, _, done, err := s.Lookup(ctx, other)
	require.NoError(t, err)
	require.False(t, done, "Lookup never replays another request's response")

	// middleware: 422 IDEMPOTENCY_KEY_REUSED
	var runs atomic.Int32
	h := stack(s, nil, okHandler(pool, s, &runs, 0))
	require.Equal(t, 201, do(h, "k3", `{"a":1}`).Code)
	rec := do(h, "k3", `{"a":2}`)
	require.Equal(t, 422, rec.Code)
	require.Equal(t, "IDEMPOTENCY_KEY_REUSED", errCode(t, rec))
	require.EqualValues(t, 1, runs.Load())
}

func TestInProgress(t *testing.T) {
	ctx, pool, s := setup(t)
	e := entry("k1")
	_, err := s.Begin(ctx, &e)
	require.NoError(t, err)
	_, err = s.Begin(ctx, &e)
	require.ErrorIs(t, err, ErrInProgress)

	// middleware answer
	h := stack(s, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("must not run") }))
	rec := do(h, "k1", `{"a":1}`)
	require.Equal(t, 409, rec.Code)
	require.Equal(t, "IDEMPOTENCY_IN_PROGRESS", errCode(t, rec))
	require.Equal(t, "1", rec.Header().Get("Retry-After"))

	// lease expiry: the next Begin takes the key over, once
	_, err = pool.Exec(ctx, `UPDATE idempotency_key SET locked_until = now() - interval '1 second' WHERE key='k1'`)
	require.NoError(t, err)
	r, err := s.Begin(ctx, &e)
	require.NoError(t, err)
	require.Nil(t, r, "takeover proceeds")
	_, err = s.Begin(ctx, &e)
	require.ErrorIs(t, err, ErrInProgress, "the new lease holds")
	var fresh bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT locked_until > now() + interval '20 seconds' FROM idempotency_key WHERE key='k1'`).Scan(&fresh))
	require.True(t, fresh)

	// a key past expires_at is a fresh key (the daily job may not have run yet)
	_, err = pool.Exec(ctx, `UPDATE idempotency_key SET expires_at = now() - interval '1 second' WHERE key='k1'`)
	require.NoError(t, err)
	other := e
	other.Hash = HashBody([]byte(`{"new":true}`))
	r, err = s.Begin(ctx, &other)
	require.NoError(t, err)
	require.Nil(t, r)
}

func TestReleaseOn5xx(t *testing.T) {
	ctx, pool, s := setup(t)
	var runs atomic.Int32
	fail := true
	h := stack(s, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		if fail {
			api.RenderError(w, 503, "INVENTORY_BUSY", "busy", nil)
			return
		}
		okHandler(pool, s, &atomic.Int32{}, 0).ServeHTTP(w, r)
	}))
	rec := do(h, "k1", `{"a":1}`)
	require.Equal(t, 503, rec.Code)
	require.Equal(t, "INVENTORY_BUSY", errCode(t, rec))
	_, _, found := row(t, ctx, pool, "k1")
	require.False(t, found, "5xx releases the key")
	fail = false
	require.Equal(t, 201, do(h, "k1", `{"a":1}`).Code, "the retry runs again")
	require.EqualValues(t, 2, runs.Load())

	// panic: released, then re-panicked for the server's recoverer
	hp := stack(s, nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	require.PanicsWithValue(t, "boom", func() { do(hp, "k2", `{"a":1}`) })
	_, _, found = row(t, ctx, pool, "k2")
	require.False(t, found, "panic releases the key")

	// 2xx without the completion marker is a handler bug: released (logged ERROR), response still sent
	hb := stack(s, nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{}`))
	}))
	require.Equal(t, 201, do(hb, "k3", `{"a":1}`).Code)
	_, _, found = row(t, ctx, pool, "k3")
	require.False(t, found)
}

func TestComplete4xxOwnTx(t *testing.T) {
	ctx, pool, s := setup(t)
	var runs atomic.Int32
	h := stack(s, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		runs.Add(1)
		// the business tx fails and rolls back; the 4xx is recorded by the middleware in its own tx
		tx, err := pool.Begin(r.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		_, err = tx.Exec(r.Context(), `SELECT 1`)
		require.NoError(t, err)
		require.NoError(t, tx.Rollback(r.Context()))
		api.RenderError(w, 409, "SOLD_OUT", "Sold out.", map[string]any{"ticketTypeId": "t1"})
	}))
	rec := do(h, "k1", `{"a":1}`)
	require.Equal(t, 409, rec.Code)
	require.Equal(t, "SOLD_OUT", errCode(t, rec))
	st, rs, found := row(t, ctx, pool, "k1")
	require.True(t, found)
	require.Equal(t, "COMPLETED", st)
	require.Equal(t, 409, *rs)

	rec2 := do(h, "k1", `{"a":1}`)
	require.Equal(t, 409, rec2.Code)
	require.Equal(t, "true", rec2.Header().Get(ReplayedHeader))
	require.JSONEq(t, rec.Body.String(), rec2.Body.String())
	require.EqualValues(t, 1, runs.Load())

	// a non-JSON 4xx body cannot be stored (jsonb): released instead
	hn := stack(s, nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(400)
		_, _ = w.Write([]byte("plain"))
	}))
	require.Equal(t, 400, do(hn, "k2", `{"a":1}`).Code)
	_, _, found = row(t, ctx, pool, "k2")
	require.False(t, found)
}

func TestCompleteNotOwned(t *testing.T) {
	ctx, pool, s := setup(t)
	e := entry("k1")
	_, err := s.Begin(ctx, &e)
	require.NoError(t, err)
	require.NoError(t, s.Complete(ctx, e, 201, []byte(`{"first":true}`)))

	// a second run (after a lease takeover) must not overwrite the result: its business tx rolls back
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	require.ErrorIs(t, s.CompleteTx(ctx, tx, e, 201, []byte(`{"second":true}`)), ErrNotOwned)
	require.NoError(t, tx.Rollback(ctx))
	require.ErrorIs(t, s.Complete(ctx, e, 409, []byte(`{}`)), ErrNotOwned)
	require.NoError(t, s.Release(ctx, e), "Release never deletes a COMPLETED key")
	r, err := s.Begin(ctx, &e)
	require.NoError(t, err)
	require.JSONEq(t, `{"first":true}`, string(r.Body))
}

func TestHandlerSeesBody(t *testing.T) {
	_, _, s := setup(t)
	var got string
	var ent Entry
	h := stack(s, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		ent, _ = FromContext(r.Context())
		api.RenderError(w, 422, "X", "x", nil)
	}))
	do(h, "k1", `{"b":1, "a":2}`)
	require.Equal(t, `{"b":1, "a":2}`, got, "the handler reads the body as sent")
	require.NotEmpty(t, ent.lease, "the handler's Entry carries Begin's lease")
	ent.lease = ""
	require.Equal(t, Entry{Scope: "customer:c1", Key: "k1", Route: "POST /v1/me/orders", Hash: HashBody([]byte(`{"a":2,"b":1}`))}, ent)
}

func TestDeleteExpired(t *testing.T) {
	ctx, pool, s := setup(t)
	for _, k := range []string{"k1", "k2", "k3"} {
		e := entry(k)
		_, err := s.Begin(ctx, &e)
		require.NoError(t, err)
	}
	_, err := pool.Exec(ctx, `UPDATE idempotency_key SET expires_at = now() - interval '1 minute' WHERE key IN ('k1','k2')`)
	require.NoError(t, err)
	n, err := s.DeleteExpired(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, n)
	_, _, found := row(t, ctx, pool, "k3")
	require.True(t, found)
}

func TestParallelSameKey(t *testing.T) {
	ctx, pool, s := setup(t)
	var runs atomic.Int32
	h := stack(s, nil, okHandler(pool, s, &runs, 50*time.Millisecond))
	const n = 50
	codes := make([]int, n)
	replayed := make([]bool, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			rec := do(h, "same", `{"showId":"s1"}`)
			codes[i] = rec.Code
			replayed[i] = rec.Header().Get(ReplayedHeader) == "true"
			if rec.Code == 201 {
				var b map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil || b["order"] == nil {
					codes[i] = -1
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	require.EqualValues(t, 1, runs.Load(), "the handler ran once")
	fresh := 0
	for i, c := range codes {
		require.Contains(t, []int{201, 409}, c, "request %d", i)
		if c == 201 && !replayed[i] {
			fresh++
		}
	}
	require.Equal(t, 1, fresh, "exactly one fresh 201; the others replayed 201 or got 409")
	st, rs, _ := row(t, ctx, pool, "same")
	require.Equal(t, "COMPLETED", st)
	require.Equal(t, 201, *rs)
}

func expireLease(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key string) {
	t.Helper()
	_, err := pool.Exec(ctx, `UPDATE idempotency_key SET locked_until = now() - interval '1 second' WHERE key = $1`, key)
	require.NoError(t, err)
}

func leaseOf(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key string) string {
	t.Helper()
	var l string
	require.NoError(t, pool.QueryRow(ctx, `SELECT lease::text FROM idempotency_key WHERE key = $1`, key).Scan(&l))
	return l
}

func TestStaleOwnerFenced(t *testing.T) {
	ctx, pool, s := setup(t)

	// takeover after lease expiry: the stale run can neither complete nor release the new owner's row
	stale := entry("k1")
	_, err := s.Begin(ctx, &stale)
	require.NoError(t, err)
	expireLease(t, ctx, pool, "k1")
	owner := entry("k1")
	r, err := s.Begin(ctx, &owner)
	require.NoError(t, err)
	require.Nil(t, r)
	require.NotEqual(t, stale.lease, owner.lease)
	require.Equal(t, owner.lease, leaseOf(t, ctx, pool, "k1"))

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	require.ErrorIs(t, s.CompleteTx(ctx, tx, stale, 201, []byte(`{"stale":true}`)), ErrNotOwned)
	require.NoError(t, tx.Rollback(ctx))
	require.ErrorIs(t, s.Complete(ctx, stale, 409, []byte(`{"stale":true}`)), ErrNotOwned)
	require.NoError(t, s.Release(ctx, stale))
	st, rs, found := row(t, ctx, pool, "k1")
	require.True(t, found, "stale Release left the new owner's row")
	require.Equal(t, "IN_PROGRESS", st)
	require.Nil(t, rs)
	require.Equal(t, owner.lease, leaseOf(t, ctx, pool, "k1"))
	require.NoError(t, s.Complete(ctx, owner, 201, []byte(`{"owner":true}`)))
	r, err = s.Begin(ctx, &owner)
	require.NoError(t, err)
	require.JSONEq(t, `{"owner":true}`, string(r.Body))

	// expired and re-inserted with another body: the old run's writes miss the new row
	old := entry("k2")
	_, err = s.Begin(ctx, &old)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE idempotency_key SET expires_at = now() - interval '1 second' WHERE key = 'k2'`)
	require.NoError(t, err)
	fresh := entry("k2")
	fresh.Hash = HashBody([]byte(`{"other":1}`))
	_, err = s.Begin(ctx, &fresh)
	require.NoError(t, err)
	require.ErrorIs(t, s.Complete(ctx, old, 201, []byte(`{}`)), ErrNotOwned)
	require.NoError(t, s.Release(ctx, old))
	st, _, found = row(t, ctx, pool, "k2")
	require.True(t, found)
	require.Equal(t, "IN_PROGRESS", st)
	require.Equal(t, fresh.lease, leaseOf(t, ctx, pool, "k2"))

	// an Entry that Begin never granted owns nothing
	require.ErrorIs(t, s.Complete(ctx, entry("k2"), 201, []byte(`{}`)), ErrNotOwned)
	require.ErrorIs(t, s.Release(ctx, entry("k2")), ErrNotOwned)
}

func TestConcurrentTakeover(t *testing.T) {
	ctx, pool, s := setup(t)
	for i := range 20 {
		key := "k" + string(rune('a'+i))
		e := entry(key)
		_, err := s.Begin(ctx, &e)
		require.NoError(t, err)
		expireLease(t, ctx, pool, key)

		var wg sync.WaitGroup
		var won, busy atomic.Int32
		leases := make([]string, 2)
		start := make(chan struct{})
		for g := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				c := entry(key)
				_, err := s.Begin(ctx, &c)
				switch {
				case err == nil:
					won.Add(1)
					leases[g] = c.lease
				case errors.Is(err, ErrInProgress):
					busy.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		require.EqualValues(t, 1, won.Load(), "exactly one takeover wins (%s)", key)
		require.EqualValues(t, 1, busy.Load())
		require.Contains(t, leases, leaseOf(t, ctx, pool, key))
	}
}

func TestSkipAfterNotOwned(t *testing.T) {
	ctx, pool, s := setup(t)
	var logs bytes.Buffer
	s.Log = slog.New(slog.NewTextHandler(&logs, nil))
	h := stack(s, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e, _ := FromContext(r.Context())
		// another run takes the key over while this one works
		_, err := pool.Exec(r.Context(), `UPDATE idempotency_key SET lease = gen_random_uuid() WHERE key = $1`, e.Key)
		require.NoError(t, err)
		tx, err := pool.Begin(r.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		err = s.CompleteTx(r.Context(), tx, e, 201, []byte(`{"order":{}}`))
		require.ErrorIs(t, err, ErrNotOwned)
		require.NoError(t, tx.Rollback(r.Context()))
		Skip(w)
		w.Header().Set("Retry-After", "1")
		api.RenderError(w, http.StatusConflict, "IDEMPOTENCY_IN_PROGRESS", "In progress.", nil)
	}))
	rec := do(h, "k1", `{"a":1}`)
	require.Equal(t, 409, rec.Code)
	require.Equal(t, "IDEMPOTENCY_IN_PROGRESS", errCode(t, rec))
	require.Equal(t, "1", rec.Header().Get("Retry-After"))
	require.Empty(t, rec.Header().Get(skipHeader), "skip marker is stripped")
	st, rs, found := row(t, ctx, pool, "k1")
	require.True(t, found, "not released")
	require.Equal(t, "IN_PROGRESS", st, "not recorded")
	require.Nil(t, rs)
	require.Empty(t, logs.String(), "a skipped response is neither completed nor released (no warnings)")
}

func TestPanicPropagatesOriginalStack(t *testing.T) {
	ctx, pool, s := setup(t)
	var stack0 string
	var hdr http.Header
	inner := stack(s, nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(CompletedHeader, "1")
		w.Header().Set(skipHeader, "1")
		panic("boom") // marker: panicking handler frame
	}))
	rec := httptest.NewRecorder()
	func() {
		defer func() {
			v := recover()
			require.Equal(t, "boom", v)
			stack0 = string(debug.Stack())
			hdr = rec.Header().Clone()
		}()
		req := httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(`{"a":1}`))
		req.Header.Set(HeaderKey, "k1")
		inner.ServeHTTP(rec, req)
	}()
	require.Contains(t, stack0, "TestPanicPropagatesOriginalStack.func", "the handler frame is still on the stack (no re-panic)")
	require.Empty(t, hdr.Get(CompletedHeader))
	require.Empty(t, hdr.Get(skipHeader))
	_, _, found := row(t, ctx, pool, "k1")
	require.False(t, found, "released")
}

func TestKeyLengthInCharacters(t *testing.T) {
	_, pool, s := setup(t)
	var runs atomic.Int32
	h := stack(s, nil, okHandler(pool, s, &runs, 0))
	require.Equal(t, 201, do(h, strings.Repeat("é", 64), `{}`).Code, "64 two-byte characters are a valid key")
	require.Equal(t, 400, do(h, strings.Repeat("é", 65), `{}`).Code)
}
