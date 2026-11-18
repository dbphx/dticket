//go:build int

package orders

// Port of apps/api-stub/test/stub.int.test.ts: POST /v1/me/orders behind identity auth + AdmissionGuard
// (§7.9), GET ungated, W14 over HTTP.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/core"
)

// redisTimeout of the guard in these tests. W14 fires 1000 requests at once: the TS test pipelines them on
// one open ioredis connection, here they queue for go-redis pool connections (and dial them) through the
// docker port forward, which on a busy machine outlives the default 250 ms. A timeout is a "slow" 503 (B1)
// that hold503 does not count, so W14's exact stats checks would flake. The guard's timeout semantics are
// tested in internal/guard; here a generous timeout keeps W14 about the token bucket.
const redisTimeout = 2 * time.Second

var (
	bg = context.Background()
	k  = core.NewKeys("main")
)

// keyServer serves one Ed25519 key as a JWKS at path and signs tokens with it.
type keyServer struct {
	url  string
	kid  string
	priv ed25519.PrivateKey
}

func startKeyServer(t *testing.T, path, kid string) *keyServer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	body, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(pub), "kid": kid, "alg": "EdDSA", "use": "sig",
	}}})
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(body)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &keyServer{url: srv.URL + path, kid: kid, priv: priv}
}

func (s *keyServer) sign(t *testing.T, c jwt.MapClaims) string {
	t.Helper()
	tk := jwt.NewWithClaims(jwt.SigningMethodEdDSA, c)
	tk.Header["kid"] = s.kid
	out, err := tk.SignedString(s.priv)
	require.NoError(t, err)
	return out
}

type env struct {
	rdb      *redis.Client
	pool     *pgxpool.Pool
	identity *keyServer // tools/mock-identity
	queue    *keyServer // the queue's admission JWKS
	h        http.Handler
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
	opt, err := redis.ParseURL(rurl)
	require.NoError(t, err)
	guard.TuneRedisOptions(opt, redisTimeout)
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })
	pool, err := platform.NewPGPool(bg, purl, 20, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return &env{
		rdb: rdb, pool: pool,
		identity: startKeyServer(t, "/.well-known/jwks.json", "mid-1"),
		queue:    startKeyServer(t, "/wr/v1/.well-known/jwks.json", "wra-1"),
	}
}

// reset is the TS beforeEach: empty Redis and the waiting-room tables, a fresh guard and app.
func (e *env) reset(t *testing.T) {
	t.Helper()
	require.NoError(t, e.rdb.FlushDB(bg).Err())
	_, err := e.pool.Exec(bg, `TRUNCATE waiting_room_admission, waiting_room_revocation, waiting_room_session CASCADE`)
	require.NoError(t, err)
	tun := guard.DefaultTuning()
	tun.RedisTimeout = redisTimeout
	g := guard.New(guard.Deps{Redis: e.rdb, Pool: e.pool, JwksURL: e.queue.url, ApiTaskCount: 1, Tuning: &tun,
		Log: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))})
	auth := api.NewRemoteBuyerAuth(e.identity.url, "mock-identity", "dticket", slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
	e.h = api.NewServer(api.Deps{Orders: New(auth, g)})
}

type cfgOpts struct {
	state    string
	holdRate int
}

func (e *env) seedCfg(t *testing.T, o cfgOpts) {
	t.Helper()
	if o.state == "" {
		o.state = "ACTIVE"
	}
	if o.holdRate == 0 {
		o.holdRate = 150
	}
	require.NoError(t, e.rdb.Set(bg, k.Boot, "test-boot", 0).Err())
	require.NoError(t, e.rdb.HSet(bg, k.Cfg, "state", o.state, "epoch", "7", "sessionId", uuid.NewString(),
		"holdRate", strconv.Itoa(o.holdRate), "holdBudget", "6").Err())
}

type buyerT struct{ cid, auth string }

// buyer mints a buyer token like mock-identity's POST /dev/token.
func (e *env) buyer(t *testing.T) buyerT {
	t.Helper()
	cid := uuid.NewString()
	now := time.Now().Unix()
	tok := e.identity.sign(t, jwt.MapClaims{
		"phone_verified": true, "blocked": false, "account_created_at": "2024-01-01T00:00:00.000Z",
		"iss": "mock-identity", "aud": "dticket", "sub": cid, "iat": now, "exp": now + 900,
	})
	return buyerT{cid: cid, auth: "Bearer " + tok}
}

type admittedT struct {
	buyerT
	jti, token string
}

func (e *env) admitted(t *testing.T) admittedT {
	t.Helper()
	b := e.buyer(t)
	jti := uuid.NewString()
	require.NoError(t, e.rdb.HSet(bg, k.Entry(b.cid), "status", "ADMITTED", "jti", jti, "holdsUsed", "0", "seq", "1").Err())
	now := time.Now().Unix()
	tok := e.queue.sign(t, jwt.MapClaims{
		"qid": "main", "ep": 7, "seq": 1, "iss": "dticket-wr", "aud": "dticket-api", "sub": b.cid, "jti": jti,
		"iat": now, "nbf": now, "exp": now + 900,
	})
	return admittedT{buyerT: b, jti: jti, token: tok}
}

func (e *env) do(method, url string, headers map[string]string) *httptest.ResponseRecorder {
	var body *strings.Reader
	if method == http.MethodPost {
		body = strings.NewReader("{}")
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, url, body)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	for h, v := range headers {
		req.Header.Set(h, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *env) order(headers map[string]string) *httptest.ResponseRecorder {
	return e.do(http.MethodPost, "/v1/me/orders", headers)
}

type errBody struct {
	Error struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

func errOf(t *testing.T, rec *httptest.ResponseRecorder) errBody {
	t.Helper()
	var b errBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &b), rec.Body.String())
	return b
}

func TestOrders(t *testing.T) {
	e := startEnv(t)
	run := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) { e.reset(t); f(t) })
	}

	run("GET /v1/me/orders/{id} is not gated", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{})
		b := e.buyer(t)
		id := uuid.NewString()
		r := e.do(http.MethodGet, "/v1/me/orders/"+id, map[string]string{"Authorization": b.auth})
		require.Equal(t, 200, r.Code, r.Body.String())
		require.JSONEq(t, fmt.Sprintf(`{"orderId":%q,"status":"PENDING_PAYMENT"}`, id), r.Body.String())
		// still needs a buyer
		require.Equal(t, 401, e.do(http.MethodGet, "/v1/me/orders/"+id, nil).Code)
	})

	run("POST without a valid bearer → 401 UNAUTHENTICATED", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{})
		for _, h := range []map[string]string{{}, {"Authorization": "Bearer nope"}} {
			r := e.order(h)
			require.Equal(t, 401, r.Code)
			require.Equal(t, "UNAUTHENTICATED", errOf(t, r).Error.Code)
		}
	})

	run("POST without admission while gated → 403 ADMISSION_REQUIRED in the {error:{code,message,details}} format", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{})
		b := e.buyer(t)
		r := e.order(map[string]string{"Authorization": b.auth})
		require.Equal(t, 403, r.Code)
		body := errOf(t, r)
		require.Equal(t, "ADMISSION_REQUIRED", body.Error.Code)
		require.NotEmpty(t, body.Error.Message)
		require.Equal(t, map[string]any{"queueUrl": "/waiting?return=%2Fv1%2Fme%2Forders"}, body.Error.Details)
	})

	run("POST with an admission (header or dt_wr cookie) → 201 {orderId: uuidv7, status: PENDING_PAYMENT}", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{})
		a := e.admitted(t)
		r := e.order(map[string]string{"Authorization": a.auth, "X-Admission-Token": a.token})
		require.Equal(t, 201, r.Code, r.Body.String())
		var body struct{ OrderID, Status string }
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &body))
		require.Equal(t, "PENDING_PAYMENT", body.Status)
		id, err := uuid.Parse(body.OrderID)
		require.NoError(t, err)
		require.Equal(t, uuid.Version(7), id.Version())
		c := e.admitted(t)
		require.Equal(t, 201, e.order(map[string]string{"Authorization": c.auth, "Cookie": "foo=1; dt_wr=" + c.token}).Code)
	})

	run("another buyer's admission → 403 ADMISSION_INVALID", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{})
		a := e.admitted(t)
		other := e.buyer(t)
		r := e.order(map[string]string{"Authorization": other.auth, "X-Admission-Token": a.token})
		require.Equal(t, 403, r.Code)
		require.Equal(t, "ADMISSION_INVALID", errOf(t, r).Error.Code)
	})

	run("second hold within 3 s → 429 HOLD_BUDGET_EXCEEDED with Retry-After", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{})
		a := e.admitted(t)
		h := map[string]string{"Authorization": a.auth, "X-Admission-Token": a.token}
		require.Equal(t, 201, e.order(h).Code)
		r := e.order(h)
		require.Equal(t, 429, r.Code)
		require.Equal(t, "HOLD_BUDGET_EXCEEDED", errOf(t, r).Error.Code)
		ra, err := strconv.Atoi(r.Header().Get("Retry-After"))
		require.NoError(t, err)
		require.GreaterOrEqual(t, ra, 1)
	})

	run("state OFF → 201 without admission", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{state: "OFF"})
		b := e.buyer(t)
		require.Equal(t, 201, e.order(map[string]string{"Authorization": b.auth}).Code)
	})

	run("W14: 1000 admissions concurrently → successes bounded by holdRate; excess 503 INVENTORY_BUSY, Retry-After: 1", func(t *testing.T) {
		const holdRate = 150
		e.seedCfg(t, cfgOpts{holdRate: holdRate})
		buyers := make([]admittedT, 1000)
		for i := range buyers {
			buyers[i] = e.admitted(t)
		}
		res := make([]*httptest.ResponseRecorder, len(buyers))
		var wg sync.WaitGroup
		start := make(chan struct{})
		t0 := time.Now()
		for i, a := range buyers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				res[i] = e.order(map[string]string{"Authorization": a.auth, "X-Admission-Token": a.token})
			}()
		}
		close(start)
		wg.Wait()
		elapsedS := time.Since(t0).Seconds()
		ok, busy := 0, 0
		firstBusy := -1
		for i, r := range res {
			switch r.Code {
			case 201:
				ok++
			case 503:
				busy++
				if firstBusy < 0 {
					firstBusy = i
				}
				require.Equal(t, "1", r.Header().Get("Retry-After"))
				require.Equal(t, "INVENTORY_BUSY", errOf(t, r).Error.Code)
			}
		}
		require.Equal(t, 1000, ok+busy)
		// token bucket: capacity holdRate, refill holdRate/s → at most holdRate + holdRate × elapsed
		require.GreaterOrEqual(t, ok, holdRate)
		require.LessOrEqual(t, float64(ok), holdRate+float64(int(holdRate*elapsedS+0.999999)))
		// every second's stats stay within the bucket bound too; counters feed /live (wr_hold_global_503)
		keys, err := e.rdb.Keys(bg, k.Prefix+"stats:*").Result()
		require.NoError(t, err)
		holds, hold503 := 0, 0
		for _, key := range keys {
			s, err := e.rdb.HGetAll(bg, key).Result()
			require.NoError(t, err)
			h, _ := strconv.Atoi(s["holds"])
			b, _ := strconv.Atoi(s["hold503"])
			require.LessOrEqual(t, h, 2*holdRate)
			holds += h
			hold503 += b
		}
		require.Equal(t, ok, holds)
		require.Equal(t, busy, hold503)
		// a 503 burned nobody's budget
		require.Positive(t, busy)
		used, err := e.rdb.HGet(bg, k.Entry(buyers[firstBusy].cid), "holdsUsed").Result()
		require.NoError(t, err)
		require.Equal(t, "0", used)
	})
}
