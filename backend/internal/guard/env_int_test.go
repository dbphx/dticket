//go:build int

package guard

// Shared setup for the guard int tests (port of packages/admission-guard/test/env.ts): real Redis + PG
// (testkit), and an in-process "queue" JWKS server whose key signs admission tokens like the queue's
// AdmissionSigner (§5.2).

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/core"
)

var (
	bg  = context.Background()
	k   = core.NewKeys("main")
	MIN = time.Minute
)

// ---------- issuer ----------

type claims struct {
	Sub, Jti, Iss, Aud, Qid string
	Ep                      int64
	Seq, Iat, Nbf, Exp      *int64
}

type issuer struct {
	srv     *httptest.Server
	jwksURL string
	pub     ed25519.PublicKey
	priv    ed25519.PrivateKey
	rogue   ed25519.PrivateKey
}

func i64(v int64) *int64 { return &v }

func startIssuer(t *testing.T) *issuer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	_, rogue, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	body, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(pub), "kid": "wra-1", "alg": "EdDSA", "use": "sig",
	}}})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /wr/v1/.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &issuer{srv: srv, jwksURL: srv.URL + "/wr/v1/.well-known/jwks.json", pub: pub, priv: priv, rogue: rogue}
}

type signOpts struct {
	rogue bool
	kid   string
}

func (is *issuer) sign(t *testing.T, c claims, o ...signOpts) string {
	t.Helper()
	var so signOpts
	if len(o) > 0 {
		so = o[0]
	}
	now := time.Now().Unix()
	or := func(p *int64, d int64) int64 {
		if p != nil {
			return *p
		}
		return d
	}
	str := func(v, d string) string {
		if v != "" {
			return v
		}
		return d
	}
	mc := jwt.MapClaims{
		"qid": str(c.Qid, "main"), "ep": c.Ep, "seq": or(c.Seq, 1),
		"iss": str(c.Iss, "dticket-wr"), "aud": str(c.Aud, "dticket-api"), "sub": c.Sub, "jti": str(c.Jti, uuid.NewString()),
		"iat": or(c.Iat, now), "nbf": or(c.Nbf, now), "exp": or(c.Exp, now+900),
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, mc)
	tok.Header["kid"] = str(so.kid, "wra-1")
	key := is.priv
	if so.rogue {
		key = is.rogue
	}
	s, err := tok.SignedString(key)
	require.NoError(t, err)
	return s
}

// ---------- env ----------

type env struct {
	redisURL string
	rdb      *redis.Client
	pool     *pgxpool.Pool
	issuer   *issuer
	// source is the GUARD_QUEUE_SOURCE the tests run (testQueueSource); projMu serializes instantProjection
	source string
	projMu sync.Mutex
}

func startEnv(t *testing.T) *env {
	t.Helper()
	var rurl, purl string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); rurl = testkit.StartRedis(t) }()
	go func() { defer wg.Done(); purl = testkit.StartPG(t) }()
	wg.Wait()
	if rurl == "" || purl == "" {
		t.FailNow()
	}
	rdb, err := platform.NewRedis(rurl, platform.RedisTuning{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rdb.Close() })
	pool, err := platform.NewPGPool(bg, purl, 10, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return &env{redisURL: rurl, rdb: rdb, pool: pool, issuer: startIssuer(t), source: testQueueSource()}
}

// clientOf builds a guard-style client (TuneRedisOptions): fails fast once the connection is gone.
func clientOf(t *testing.T, url string) *redis.Client {
	t.Helper()
	opt, err := redis.ParseURL(url)
	require.NoError(t, err)
	TuneRedisOptions(opt, 250*time.Millisecond)
	c := redis.NewClient(opt)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// killableRedis: a connected client that the test closes ("Redis is down": every call fails with
// redis.ErrClosed, TS status 'end').
func (e *env) killableRedis(t *testing.T) *redis.Client {
	t.Helper()
	c := clientOf(t, e.redisURL)
	require.NoError(t, c.Ping(bg).Err())
	return c
}

// deadRedis: a client pointed at a closed port; Redis was never reachable for this process.
func deadRedis(t *testing.T) *redis.Client {
	t.Helper()
	return clientOf(t, "redis://127.0.0.1:1")
}

// deadPG: a pool pointed at a closed port.
func deadPG(t *testing.T) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(bg, "postgres://x:y@127.0.0.1:1/none?connect_timeout=1")
	require.NoError(t, err)
	t.Cleanup(p.Close)
	return p
}

func (e *env) reset(t *testing.T) {
	t.Helper()
	require.NoError(t, e.rdb.FlushDB(bg).Err())
	_, err := e.pool.Exec(bg, `TRUNCATE waiting_room_ticket, waiting_room_admission, waiting_room_revocation,
		waiting_room_session, waitingroom.outbox, commerce.wr_queue, commerce.wr_revocation CASCADE`)
	require.NoError(t, err)
}

type liveOpts struct {
	epoch                *int64
	state                string
	holdBudget, holdRate *int
	noRedisCfg           bool
	pgState              string
	prequeueAt           *time.Time
}

// seedLive: PG session (+ Redis cfg unless noRedisCfg). Returns the session id.
func (e *env) seedLive(t *testing.T, o liveOpts) string {
	t.Helper()
	id := uuid.NewString()
	epoch := int64(7)
	if o.epoch != nil {
		epoch = *o.epoch
	}
	pre := time.Now().Add(-20 * MIN)
	if o.prequeueAt != nil {
		pre = *o.prequeueAt
	}
	hb, hr := 6, 150
	if o.holdBudget != nil {
		hb = *o.holdBudget
	}
	if o.holdRate != nil {
		hr = *o.holdRate
	}
	pgState := o.pgState
	if pgState == "" {
		pgState = "ACTIVE"
	}
	_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate, hold_rate, hold_budget, created_by)
		VALUES ($1, 'main', $2, $3, $4, $5, 70, $6, $7, $8)`,
		id, epoch, pgState, pre, pre.Add(15*MIN), hr, hb, uuid.NewString())
	require.NoError(t, err)
	if !o.noRedisCfg {
		state := o.state
		if state == "" {
			state = "ACTIVE"
		}
		require.NoError(t, e.rdb.Set(bg, k.Boot, "test-boot", 0).Err())
		require.NoError(t, e.rdb.HSet(bg, k.Cfg, "state", state, "epoch", strconv.FormatInt(epoch, 10), "sessionId", id,
			"gen", "1", "version", "1", "holdRate", strconv.Itoa(hr), "holdBudget", strconv.Itoa(hb)).Err())
	}
	return id
}

type admitOpts struct {
	sessionID string
	epoch     *int64
	cid, jti  string
	holdsUsed int
	entry     map[string]string
}

type admission struct{ cid, jti, token string }

// admit: e:{cid} ADMITTED with jti (+ a waiting_room_admission row), and a matching admission token.
func (e *env) admit(t *testing.T, o admitOpts) admission {
	t.Helper()
	cid, jti := o.cid, o.jti
	if cid == "" {
		cid = uuid.NewString()
	}
	if jti == "" {
		jti = uuid.NewString()
	}
	ep := int64(7)
	if o.epoch != nil {
		ep = *o.epoch
	}
	exp := time.Now().Unix() + 900
	fields := map[string]any{
		"seq": "1", "status": "ADMITTED", "firstTryAt": "", "jti": jti, "admExp": strconv.FormatInt(exp*1000, 10),
		"admJwt": "", "holdsUsed": strconv.Itoa(o.holdsUsed),
	}
	for f, v := range o.entry {
		fields[f] = v
	}
	require.NoError(t, e.rdb.HSet(bg, k.Entry(cid), fields).Err())
	require.NoError(t, e.rdb.Expire(bg, k.Entry(cid), 86_400*time.Second).Err())
	token := e.issuer.sign(t, claims{Sub: cid, Ep: ep, Jti: jti, Exp: i64(exp)})
	seq, _ := rand.Int(rand.Reader, big.NewInt(1e9))
	_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_admission (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at)
		VALUES ($1, $2, $3, $4, 'wra-1', $5, now(), to_timestamp($6))`, jti, o.sessionID, cid, seq.Int64(), token, exp)
	require.NoError(t, err)
	return admission{cid: cid, jti: jti, token: token}
}

// rejects expects a *core.WrError with code; returns it.
func rejects(t *testing.T, err error, code core.ErrorCode) *core.WrError {
	t.Helper()
	require.Error(t, err, "expected %s, but it passed", code)
	var we *core.WrError
	require.True(t, errors.As(err, &we), "expected %s, got %v", code, err)
	require.Equal(t, code, we.Code, "got %v", err)
	return we
}

func (e *env) statsSum(t *testing.T, field string) int {
	t.Helper()
	keys, err := e.rdb.Keys(bg, k.Prefix+"stats:*").Result()
	require.NoError(t, err)
	n := 0
	for _, key := range keys {
		v, _ := e.rdb.HGet(bg, key, field).Int()
		n += v
	}
	return n
}

func (e *env) entry(t *testing.T, cid string) map[string]string {
	t.Helper()
	m, err := e.rdb.HGetAll(bg, k.Entry(cid)).Result()
	require.NoError(t, err)
	return m
}

func intp(v int) *int { return &v }

// ---------- slow client (TS slowRedis): a connected client whose commands answer only after a delay ----------

type slowHook struct {
	mu    sync.Mutex
	slow  bool
	delay time.Duration
	names map[string]bool
}

func (h *slowHook) set(slow bool) { h.mu.Lock(); h.slow = slow; h.mu.Unlock() }

func (h *slowHook) wait(name string) {
	h.mu.Lock()
	s := h.slow && h.names[name]
	h.mu.Unlock()
	if s {
		time.Sleep(h.delay)
	}
}

func (h *slowHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *slowHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.wait(cmd.Name())
		return next(ctx, cmd)
	}
}
func (h *slowHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// slowRedis delays the hold Lua (evalsha / eval) and MGET by delay while hook.slow is set.
func (e *env) slowRedis(t *testing.T, delay time.Duration) (*redis.Client, *slowHook) {
	t.Helper()
	c := clientOf(t, e.redisURL)
	require.NoError(t, c.Ping(bg).Err())
	h := &slowHook{slow: true, delay: delay, names: map[string]bool{"evalsha": true, "eval": true, "mget": true}}
	c.AddHook(h)
	return c, h
}
