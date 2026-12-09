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
	"errors"
	"fmt"
	"log/slog"
	"net"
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
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"
	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/identity"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/grpcx"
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
	// k: the keys of the default show's event queue, the queue that gates e.show (set by startEnv: an event
	// is gated only by its own queue)
	k core.Keys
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
	svc      *Service
	show     seededShow // the default show: GA capacity 100 000
	blocked  sync.Map   // customer id → true: BuyerAuth answers ACCOUNT_BLOCKED
	auth     *api.BuyerAuth
	guard    *guard.Guard
	// profiles is a client of identity's ProfileService, served in-process on a loopback port over e.pool
	// (the projection's fallback); profileAddr is its address
	profiles    identityv1.ProfileServiceClient
	profileAddr string
}

// startProfileServer serves identity's ProfileService over pool on a loopback port (dev mode, the grpcx
// chain and allowlist) and returns a client with caller commerce, as cmd/api wires it.
func startProfileServer(t *testing.T, pool *pgxpool.Pool) (identityv1.ProfileServiceClient, string) {
	t.Helper()
	gs := grpcx.NewServer(grpcx.ServerOptions{Name: "identity", Dev: true, Authz: grpcx.Allowlist,
		Log: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))})
	// identity's pool: its own schema (00022), as cmd/identity runs it
	iurl, err := platform.WithSearchPath(pool.Config().ConnString(), identity.Schema)
	require.NoError(t, err)
	ipool, err := platform.NewPGPool(bg, iurl, 4, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(ipool.Close)
	identity.RegisterProfileService(gs, ipool)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = gs.Serve(ln) }()
	t.Cleanup(gs.Stop)
	return dialProfiles(t, ln.Addr().String()), ln.Addr().String()
}

func dialProfiles(t *testing.T, addr string) identityv1.ProfileServiceClient {
	t.Helper()
	cc, err := grpcx.Dial(bg, addr, grpcx.ClientOptions{Caller: "commerce", RetryReads: grpcx.ReadMethods(identityv1.ProfileService_ServiceDesc)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return identityv1.NewProfileServiceClient(cc)
}

// customerSource is the module's customer read in these tests: CUSTOMER_SOURCE=projection runs the suites
// on commerce's projection (every first read of a customer falls back to the in-process ProfileService);
// anything else reads identity's customer row on the combined test database (customerTable), so a fixture's
// UPDATE of identity.customer applies at once.
func (e *env) customerSource() CustomerSource {
	if os.Getenv("CUSTOMER_SOURCE") == "projection" {
		return &ProjectionSource{Pool: e.pool, Profiles: e.profiles}
	}
	return customerTable{pool: e.pool}
}

// customerTable reads identity's customer row directly: test-only (commerce reads its buyer from
// customer_proj; CUSTOMER_SOURCE=table was removed with database-per-service).
type customerTable struct{ pool *pgxpool.Pool }

func (s customerTable) Get(ctx context.Context, customerID string, _ int64) (Buyer, CustomerStatus, error) {
	var b Buyer
	var st CustomerStatus
	if _, err := uuid.Parse(customerID); err != nil {
		return b, st, nil
	}
	err := s.pool.QueryRow(ctx, `SELECT status, phone_verified_at IS NOT NULL, full_name, COALESCE(contact_email, email)::text, phone
              FROM identity.customer WHERE id = $1`, customerID).Scan(&st.Status, &st.PhoneVerified, &b.Name, &b.Email, &b.Phone)
	if errors.Is(err, pgx.ErrNoRows) {
		return Buyer{}, CustomerStatus{}, nil
	}
	return b, st, err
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
	e := &env{
		rdb: rdb, pool: pool,
		identity: startKeyServer(t, "/.well-known/jwks.json", "mid-1"),
		queue:    startKeyServer(t, "/wr/v1/.well-known/jwks.json", "wra-1"),
	}
	e.profiles, e.profileAddr = startProfileServer(t, pool)
	e.show = seedShow(t, pool, showOpts{Capacity: 100_000})
	k = core.NewKeys(e.show.EventID)
	return e
}

// reset is the TS beforeEach: empty Redis and the waiting-room tables, a fresh guard and app.
func (e *env) reset(t *testing.T) {
	t.Helper()
	require.NoError(t, e.rdb.FlushDB(bg).Err())
	_, err := e.pool.Exec(bg, `TRUNCATE waiting_room_admission, waiting_room_revocation, waiting_room_session CASCADE`)
	require.NoError(t, err)
	tun := guard.DefaultTuning()
	tun.RedisTimeout = redisTimeout
	g := guard.New(guard.Deps{Redis: e.rdb, Pool: e.pool, Directory: wrTables{e.pool}, // the order path's tests seed the waiting room's tables (wrtables_int_test.go)
		JwksURL: e.queue.url, Tuning: &tun,
		Log: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))})
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	auth := api.NewRemoteBuyerAuth(e.identity.url, "mock-identity", "dticket", log)
	auth.SetBlocked(func(_ context.Context, cid string) (bool, error) {
		_, ok := e.blocked.Load(cid)
		return ok, nil
	})
	e.svc = NewService(e.pool, log)
	e.auth, e.guard = auth, g
	e.h = api.NewServer(api.Deps{Orders: New(e.svc, auth, g).WithCustomerSource(e.customerSource())})
}

type cfgOpts struct {
	state    string
	holdRate int
}

// seedCfg switches the default show's event gate: state OFF = no session (the gate is off, orders pass
// without an admission); any other state = a live PG session of e.show's event queue (epoch 7) and its
// Redis cfg in that state.
func (e *env) seedCfg(t *testing.T, o cfgOpts) {
	t.Helper()
	if o.state == "" {
		o.state = "ACTIVE"
	}
	if o.holdRate == 0 {
		o.holdRate = 150
	}
	if o.state != "OFF" {
		pre := time.Now().Add(-20 * time.Minute)
		_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate,
			hold_rate, hold_budget, created_by, event_id) VALUES ($1, $2::text, 7, 'ACTIVE', $3, $4, 70, $5, 6, $6, $2::uuid)
			ON CONFLICT DO NOTHING`, uuid.NewString(), e.show.EventID, pre, pre.Add(15*time.Minute), o.holdRate, uuid.NewString())
		require.NoError(t, err)
	}
	require.NoError(t, e.rdb.Set(bg, k.Boot, "test-boot", 0).Err())
	require.NoError(t, e.rdb.HSet(bg, k.Cfg, "state", o.state, "epoch", "7", "sessionId", uuid.NewString(),
		"holdRate", strconv.Itoa(o.holdRate), "holdBudget", "6").Err())
}

type buyerT struct{ cid, auth string }

// buyer inserts a phone-verified customer and mints its buyer token like mock-identity's POST /dev/token.
func (e *env) buyer(t *testing.T) buyerT {
	t.Helper()
	cid := uuid.NewString()
	_, err := e.pool.Exec(bg, `INSERT INTO identity.customer (id, email, phone, phone_verified_at, full_name)
      VALUES ($1::uuid, $1::text || '@test.local', '+84' || $1::text, now(), 'Khách thử')`, cid)
	require.NoError(t, err)
	return e.token(t, cid)
}

// token mints a buyer token for cid (no customer row is created).
func (e *env) token(t *testing.T, cid string) buyerT {
	t.Helper()
	return e.tokenPV(t, cid, true)
}

// tokenPV mints a buyer token with the given phone_verified claim.
func (e *env) tokenPV(t *testing.T, cid string, phoneVerified bool) buyerT {
	t.Helper()
	now := time.Now().Unix()
	tok := e.identity.sign(t, jwt.MapClaims{
		"phone_verified": phoneVerified, "blocked": false, "account_created_at": "2024-01-01T00:00:00.000Z",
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
		"qid": e.show.EventID, "ep": 7, "seq": 1, "iss": "dticket-wr", "aud": "dticket-api", "sub": b.cid, "jti": jti,
		"iat": now, "nbf": now, "exp": now + 900,
	})
	return admittedT{buyerT: b, jti: jti, token: tok}
}

func (e *env) do(method, url string, headers map[string]string) *httptest.ResponseRecorder {
	body := ""
	if method == http.MethodPost {
		body = "{}"
	}
	return e.doBody(method, url, body, headers)
}

func (e *env) doBody(method, url, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, url, strings.NewReader(body))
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

// order posts one GA ticket of the default show with a fresh Idempotency-Key (unless headers has one).
func (e *env) order(headers map[string]string) *httptest.ResponseRecorder {
	h := map[string]string{"Idempotency-Key": uuid.NewString()}
	for k, v := range headers {
		h[k] = v
	}
	return e.doBody(http.MethodPost, "/v1/me/orders", gaBody(e.show, 1), h)
}

func gaBody(s seededShow, qty int) string {
	return fmt.Sprintf(`{"showId":%q,"items":[{"ticketTypeId":%q,"qty":%d}]}`, s.ShowID, s.TTID, qty)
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
		a := e.admitted(t)
		c := e.order(map[string]string{"Authorization": a.auth, "X-Admission-Token": a.token})
		require.Equal(t, 201, c.Code, c.Body.String())
		var created struct{ OrderID string }
		require.NoError(t, json.Unmarshal(c.Body.Bytes(), &created))
		// no admission token: viewing is never gated
		r := e.do(http.MethodGet, "/v1/me/orders/"+created.OrderID, map[string]string{"Authorization": a.auth})
		require.Equal(t, 200, r.Code, r.Body.String())
		require.JSONEq(t, c.Body.String(), r.Body.String())
		// still needs a buyer
		require.Equal(t, 401, e.do(http.MethodGet, "/v1/me/orders/"+created.OrderID, nil).Code)
	})

	run("the buyer e-mail snapshot is the profile's contact e-mail, else the login e-mail", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{})
		snap := func(a admittedT) *string {
			t.Helper()
			r := e.order(map[string]string{"Authorization": a.auth, "X-Admission-Token": a.token})
			require.Equal(t, 201, r.Code, r.Body.String())
			var body struct{ OrderID string }
			require.NoError(t, json.Unmarshal(r.Body.Bytes(), &body))
			var em *string
			require.NoError(t, e.pool.QueryRow(bg, `SELECT buyer_email FROM orders WHERE id = $1`, body.OrderID).Scan(&em))
			return em
		}
		a := e.admitted(t)
		_, err := e.pool.Exec(bg, `UPDATE identity.customer SET contact_email = 'lien.he@example.com' WHERE id = $1`, a.cid)
		require.NoError(t, err)
		require.Equal(t, "lien.he@example.com", *snap(a))
		b := e.admitted(t)
		require.Equal(t, b.cid+"@test.local", *snap(b))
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
		// the order names its show: the queue URL sends the buyer back to that event's checkout (GO-API-51)
		require.Equal(t, map[string]any{"queueUrl": eventQueueURL(e.show)}, body.Error.Details)
	})

	run("POST with an admission (header or dt_wr cookie) → 201 {orderId: uuidv5(customer|key), status: PENDING_PAYMENT}", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{})
		a := e.admitted(t)
		r := e.order(map[string]string{"Authorization": a.auth, "X-Admission-Token": a.token, "Idempotency-Key": "k-1"})
		require.Equal(t, 201, r.Code, r.Body.String())
		var body struct{ OrderID, Status string }
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &body))
		require.Equal(t, "PENDING_PAYMENT", body.Status)
		require.Equal(t, OrderID(a.cid, "k-1"), body.OrderID)
		// the admission's jti is kept on the order (order.paid carries it, 07 §3.3)
		var jti *string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT admission_jti FROM orders WHERE id = $1`, body.OrderID).Scan(&jti))
		require.NotNil(t, jti)
		require.Equal(t, a.jti, *jti)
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
		r := e.order(map[string]string{"Authorization": b.auth})
		require.Equal(t, 201, r.Code, r.Body.String())
		var id string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text FROM orders WHERE customer_id = $1 AND admission_jti IS NULL`, b.cid).Scan(&id))
	})

	run("a replay of a completed key is answered before the guard and costs no hold budget (07 §3.1)", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{})
		a := e.admitted(t)
		h := map[string]string{"Authorization": a.auth, "X-Admission-Token": a.token, "Idempotency-Key": "same"}
		first := e.order(h)
		require.Equal(t, 201, first.Code, first.Body.String())
		again := e.order(h) // within 3 s: a new key would be 429 HOLD_BUDGET_EXCEEDED
		require.Equal(t, 201, again.Code, again.Body.String())
		require.Equal(t, "true", again.Header().Get("Idempotent-Replayed"))
		require.JSONEq(t, first.Body.String(), again.Body.String())
		used, err := e.rdb.HGet(bg, k.Entry(a.cid), "holdsUsed").Result()
		require.NoError(t, err)
		require.Equal(t, "1", used)
	})

	run("token without phone_verified → 403 PHONE_NOT_VERIFIED before the guard: no hold budget spent", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{})
		a := e.admitted(t) // verified in the customer row, but the token says otherwise
		b := e.tokenPV(t, a.cid, false)
		r := e.order(map[string]string{"Authorization": b.auth, "X-Admission-Token": a.token})
		require.Equal(t, 403, r.Code, r.Body.String())
		require.Equal(t, "PHONE_NOT_VERIFIED", errOf(t, r).Error.Code)
		used, err := e.rdb.HGet(bg, k.Entry(a.cid), "holdsUsed").Result()
		require.NoError(t, err)
		require.Equal(t, "0", used)
	})

	run("cancel is not gated", func(t *testing.T) {
		e.seedCfg(t, cfgOpts{})
		a := e.admitted(t)
		c := e.order(map[string]string{"Authorization": a.auth, "X-Admission-Token": a.token})
		require.Equal(t, 201, c.Code, c.Body.String())
		var created struct{ OrderID string }
		require.NoError(t, json.Unmarshal(c.Body.Bytes(), &created))
		r := e.do(http.MethodPost, "/v1/me/orders/"+created.OrderID+"/cancel",
			map[string]string{"Authorization": a.auth, "Idempotency-Key": uuid.NewString()})
		require.Equal(t, 200, r.Code, r.Body.String())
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
