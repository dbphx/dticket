//go:build int

package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/config"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

// mockJWKS stands in for tools/mock-identity: a JWKS endpoint and buyer tokens signed with its key.
func mockJWKS(t *testing.T) (url string, token func(cid string) string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	jwks, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(pub), "kid": "mock-1", "alg": "EdDSA", "use": "sig",
	}}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(jwks)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func(cid string) string {
		now := time.Now().Unix()
		tk := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
			"phone_verified": true, "blocked": false, "iss": "mock-identity", "aud": "dticket", "sub": cid,
			"iat": now, "exp": now + 900,
		})
		tk.Header["kid"] = "mock-1"
		s, err := tk.SignedString(priv)
		require.NoError(t, err)
		return s
	}
}

func signingEnv(t *testing.T) map[string]string {
	t.Helper()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	tk, _ := json.Marshal(map[string]string{"t1": base64.StdEncoding.EncodeToString(b)})
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	ak, _ := json.Marshal([]map[string]any{{"kid": "a1", "privateJwk": map[string]string{
		"kty": "OKP", "crv": "Ed25519",
		"x": base64.RawURLEncoding.EncodeToString(pub), "d": base64.RawURLEncoding.EncodeToString(priv.Seed()),
	}}})
	return map[string]string{
		"WR_TICKET_KEYS": string(tk), "WR_TICKET_ACTIVE_KID": "t1",
		"WR_ADMISSION_KEYS": string(ak), "WR_ADMISSION_ACTIVE_KID": "a1",
	}
}

// TestShutdownFlushesWriter: the http role, cancelled (SIGTERM) right after 50 joins, returns within the
// 15 s budget and the TicketWriter's final flush has put every ticket in PG.
func TestShutdownFlushesWriter(t *testing.T) {
	ctx := context.Background()
	pgURL, redisURL := testkit.StartPG(t), testkit.StartRedis(t)
	jwksURL, token := mockJWKS(t)

	env := signingEnv(t)
	env["WR_ROLE"] = "http"
	env["WAITINGROOM_DATABASE_URL"] = testkit.ServiceURL(t, pgURL, "waitingroom") // the queue's own role and schema
	env["REDIS_URL"] = redisURL
	env["IDENTITY_JWKS_URL"] = jwksURL
	env["NODE_ENV"] = "test"
	env["APP_ENV"] = "test"
	cfg, err := config.Load(env)
	require.NoError(t, err)

	// seed: PG session + Redis cfg (ACTIVE), boot key (no recovery), ceiling
	pool, err := platform.NewPGPool(ctx, pgURL, 2, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	rdb, err := platform.NewRedis(redisURL, platform.RedisTuning{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rdb.Close() })
	sid := uuid.NewString()
	now := time.Now()
	_, err = pool.Exec(ctx, `INSERT INTO waiting_room_session
       (id, queue_id, epoch, state, prequeue_at, opens_at, closes_at, rate, burst, max_active,
        auto_brake, hard_pause, message_vi, message_en, created_by)
     VALUES ($1,'main',7,'ACTIVE',$2,$3,NULL,70,NULL,NULL,true,false,NULL,NULL,$4)`,
		sid, now.Add(-30*time.Minute), now.Add(-15*time.Minute), uuid.NewString())
	require.NoError(t, err)
	k := core.NewKeys("main")
	require.NoError(t, rdb.HSet(ctx, k.Cfg, store.CfgToHash(store.WrCfg{
		State: core.StateActive, SessionID: sid, Epoch: 7, Gen: 1, Version: 1,
		Rate: 70, Burst: 140, MaxActive: 21000, HoldRate: 150, HoldBudget: 6,
		AdmissionTtlS: 900, RedeemWindowS: 600, BrakeFactor: 1, AutoBrake: true,
		RequirePhoneVerified: true, TurnstileMode: "managed",
		OpensAt: now.Add(-15 * time.Minute).UnixMilli(), PrequeueAt: now.Add(-30 * time.Minute).UnixMilli(),
	})).Err())
	require.NoError(t, rdb.Set(ctx, k.Boot, "test-boot", 0).Err())
	require.NoError(t, rdb.Set(ctx, k.Ceiling, 1_000_000, 0).Err())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		// no background flush during the test: only the shutdown's final flush can put the rows in PG
		done <- run(runCtx, cfg, runOptions{Log: slog.New(slog.DiscardHandler), Listener: ln, WriterInterval: time.Hour})
	}()

	base := "http://" + ln.Addr().String()
	for i := 0; i < 50; i++ {
		body, _ := json.Marshal(map[string]string{"turnstileToken": "pass"})
		req, _ := http.NewRequest("POST", base+"/wr/v1/join", bytes.NewReader(body))
		req.Header.Set("content-type", "application/json")
		req.Header.Set("authorization", "Bearer "+token(uuid.NewString()))
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		require.Equal(t, 200, res.StatusCode, string(b))
	}

	// longer than the default 1 s writer interval: a background flush would have written the rows by now
	time.Sleep(1500 * time.Millisecond)
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM waiting_room_ticket WHERE session_id = $1`, sid).Scan(&n))
	require.Equal(t, 0, n, "the 50 tickets are still buffered when SIGTERM arrives")

	start := time.Now()
	cancel() // SIGTERM
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(ShutdownTimeout):
		t.Fatal("run did not return within the shutdown budget")
	}
	require.Less(t, time.Since(start), ShutdownTimeout)

	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM waiting_room_ticket WHERE session_id = $1`, sid).Scan(&n))
	require.Equal(t, 50, n)

	// the listener is closed: no new connections
	_, err = net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	require.Error(t, err)
}

// TestControllerShutdown: the controller role starts, ticks, and stops within ControllerStopTimeout.
func TestControllerShutdown(t *testing.T) {
	cfg, err := config.Load(map[string]string{
		"WR_ROLE": "controller", "WAITINGROOM_DATABASE_URL": testkit.ServiceURL(t, testkit.StartPG(t), "waitingroom"), "REDIS_URL": testkit.StartRedis(t), "NODE_ENV": "test", "APP_ENV": "test",
	})
	require.NoError(t, err)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	var opts atomic.Pointer[redis.Options]
	onRedis := func(c *redis.Client) { opts.Store(c.Options()) }
	go func() { done <- run(runCtx, cfg, runOptions{Log: slog.New(slog.DiscardHandler), OnRedis: onRedis}) }()
	time.Sleep(1500 * time.Millisecond) // a tick or two
	// I2: the controller's client (advance.lua) never re-sends a command whose reply timed out
	require.NotNil(t, opts.Load())
	require.Equal(t, 0, opts.Load().MaxRetries)
	require.Equal(t, QueueRedisReadTimeout, opts.Load().ReadTimeout)
	select {
	case err := <-done:
		t.Fatalf("controller returned early: %v", err)
	default:
	}
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(ShutdownTimeout):
		t.Fatal("controller did not stop within the shutdown budget")
	}
	require.Less(t, time.Since(start), ControllerStopTimeout)
}
