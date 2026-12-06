//go:build int

package payments

// Shared fixture of the payments integration tests: Postgres + Redis containers, the orders and payments
// modules behind a real BuyerAuth (test key server) and a guard in state OFF, the MOCK gateway enabled.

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
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/ratelimit"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/core"
)

var bg = context.Background()

const mockSecret = "test-mock-secret"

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
	pool     *pgxpool.Pool
	rdb      *redis.Client
	identity *keyServer
	queue    *keyServer
	log      *slog.Logger
	mock     *Mock
	vnpay    *VNPay
	svc      *Service
	osvc     *orders.Service
	h        http.Handler
	blocked  sync.Map
	// audit, when set before build, is the audit-log middleware of the router (as cmd/commerce mounts it)
	audit func(http.Handler) http.Handler
	// limiter, when set before build, is the per-customer rate limiter of the order routes
	limiter *ratelimit.Limiter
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
	guard.TuneRedisOptions(opt, 2*time.Second)
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })
	pool, err := platform.NewPGPool(bg, purl, 40, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	e := &env{pool: pool, rdb: rdb,
		identity: startKeyServer(t, "/.well-known/jwks.json", "mid-1"),
		queue:    startKeyServer(t, "/wr/v1/.well-known/jwks.json", "wra-1"),
		log:      slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}
	_, err = pool.Exec(bg, `INSERT INTO payment_method_config (method, provider, enabled, label) VALUES
      ('MOCK', 'MOCK', true, 'Mock'), ('VNPAY', 'VNPAY', true, 'VNPay') ON CONFLICT DO NOTHING`)
	require.NoError(t, err)
	k := core.NewKeys("main")
	require.NoError(t, rdb.Set(bg, k.Boot, "test-boot", 0).Err())
	require.NoError(t, rdb.HSet(bg, k.Cfg, "state", "OFF", "epoch", "7", "sessionId", uuid.NewString(),
		"holdRate", "1000", "holdBudget", "6").Err())
	e.build(t)
	return e
}

// build wires a fresh mock gateway, payments and orders services and the router.
func (e *env) build(t *testing.T) {
	t.Helper()
	tun := guard.DefaultTuning()
	tun.RedisTimeout = 2 * time.Second
	g := guard.New(guard.Deps{Redis: e.rdb, Pool: e.pool, QueueSource: guard.QueueSourceWRPG, // the order path's tests seed the waiting room's tables; the projection source is internal/guard's (both sources)
		JwksURL: e.queue.url, Tuning: &tun, Log: e.log})
	auth := api.NewRemoteBuyerAuth(e.identity.url, "mock-identity", "dticket", e.log)
	auth.SetBlocked(func(_ context.Context, cid string) (bool, error) {
		_, ok := e.blocked.Load(cid)
		return ok, nil
	})
	e.mock = NewMock(mockSecret, "https://shop.example")
	e.vnpay = NewVNPay(VNPayConfig{TmnCode: "DTICKET1", HashSecret: vnpSecret,
		PayURL: "https://sandbox.vnpayment.vn/paymentv2/vpcpay.html", APIURL: "http://127.0.0.1:1/none",
		PublicBaseURL: "https://shop.example"})
	e.svc = NewService(e.pool, e.log, e.mock, e.vnpay)
	e.osvc = orders.NewService(e.pool, e.log)
	e.osvc.Payments = e.svc
	ord := orders.New(e.osvc, auth, g)
	if e.limiter != nil {
		ord = ord.WithAntiBot(orders.AntiBot{Limiter: e.limiter})
	}
	e.h = api.NewServer(api.Deps{Orders: ord, Payments: New(e.svc, auth).WithReturnOrigins([]string{"https://shop.example", "http://localhost:8080"}),
		Audit: e.audit})
}

var showSeq atomic.Int64

type seededShow struct{ EventID, ShowID, TTID string }

// seedShow creates an ON_SALE event, a SCHEDULED show in 30 days and a GA type at 500 000 (max 10 per order).
func seedShow(t *testing.T, pool *pgxpool.Pool, capacity int) seededShow {
	t.Helper()
	var s seededShow
	tx, err := pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(bg) }()
	var cat, venue string
	require.NoError(t, tx.QueryRow(bg, `INSERT INTO category (name) VALUES ('Nhạc') RETURNING id::text`).Scan(&cat))
	require.NoError(t, tx.QueryRow(bg, `INSERT INTO venue (name, province_code) VALUES ('Nhà hát', '79') RETURNING id::text`).Scan(&venue))
	slug := fmt.Sprintf("pay-%d-%d", time.Now().UnixNano()%1_000_000, showSeq.Add(1))
	require.NoError(t, tx.QueryRow(bg, `INSERT INTO event (slug, title, category_id, organizer_name, status)
      VALUES ($1, 'Đêm nhạc', $2, 'BTC', 'ON_SALE') RETURNING id::text`, slug, cat).Scan(&s.EventID))
	require.NoError(t, tx.QueryRow(bg, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      VALUES ($1, $2, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING id::text`,
		s.EventID, venue).Scan(&s.ShowID))
	require.NoError(t, tx.QueryRow(bg, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity,
        max_per_order, sale_starts_at, sale_ends_at)
      VALUES ($1, 1, 'GA', 'Vé thường', 500000, 'GA', $2, 10, now() - interval '1 hour', now() + interval '1 day')
      RETURNING id::text`, s.ShowID, capacity).Scan(&s.TTID))
	require.NoError(t, tx.Commit(bg))
	project(t, pool, s.EventID)
	return s
}

type buyerT struct{ cid, auth string }

func (e *env) buyer(t *testing.T) buyerT {
	t.Helper()
	cid := uuid.NewString()
	_, err := e.pool.Exec(bg, `INSERT INTO identity.customer (id, email, phone, phone_verified_at, full_name)
      VALUES ($1::uuid, $1::text || '@test.local', '+84' || $1::text, now(), 'Khách thử')`, cid)
	require.NoError(t, err)
	now := time.Now().Unix()
	tok := e.identity.sign(t, jwt.MapClaims{
		"phone_verified": true, "blocked": false, "account_created_at": "2024-01-01T00:00:00.000Z",
		"iss": "mock-identity", "aud": "dticket", "sub": cid, "iat": now, "exp": now + 900,
	})
	return buyerT{cid: cid, auth: "Bearer " + tok}
}

func (e *env) do(method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if method == http.MethodPost && body != "" && !strings.Contains(headers["Content-Type"], "form") {
		req.Header.Set("Content-Type", "application/json")
	}
	for h, v := range headers {
		req.Header.Set(h, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

type order struct {
	b               buyerT
	id, hold, total string
}

// newOrder creates a PENDING_PAYMENT order of qty GA tickets on s for a new buyer.
func (e *env) newOrder(t *testing.T, s seededShow, qty int) order {
	t.Helper()
	b := e.buyer(t)
	r := e.do(http.MethodPost, "/v1/me/orders", fmt.Sprintf(`{"showId":%q,"items":[{"ticketTypeId":%q,"qty":%d}]}`, s.ShowID, s.TTID, qty),
		map[string]string{"Authorization": b.auth, "Idempotency-Key": "order-" + uuid.NewString()})
	require.Equal(t, 201, r.Code, r.Body.String())
	var v struct {
		OrderID string                 `json:"orderId"`
		Pricing struct{ Total string } `json:"pricing"`
	}
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &v))
	o := order{b: b, id: v.OrderID, total: v.Pricing.Total}
	require.NoError(t, e.pool.QueryRow(bg, `SELECT hold_id::text FROM orders WHERE id = $1`, o.id).Scan(&o.hold))
	return o
}

type attemptResp struct {
	AttemptID string    `json:"attemptId"`
	PayURL    string    `json:"payUrl"`
	Amount    string    `json:"amount"`
	ExpiresAt time.Time `json:"expiresAt"`
}

func (e *env) pay(o order, key, method string) *httptest.ResponseRecorder {
	return e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/payments", fmt.Sprintf(`{"method":%q}`, method),
		map[string]string{"Authorization": o.b.auth, "Idempotency-Key": key})
}

// attempt creates a MOCK attempt for o and returns it.
func (e *env) attempt(t *testing.T, o order) attemptRow {
	t.Helper()
	r := e.pay(o, "pay-"+uuid.NewString(), "MOCK")
	require.Equal(t, 200, r.Code, r.Body.String())
	var a attemptResp
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &a))
	return e.attemptRow(t, a.AttemptID)
}

type attemptRow struct {
	id, ref, status string
	amount          int64
}

func (e *env) attemptRow(t *testing.T, id string) attemptRow {
	t.Helper()
	a := attemptRow{id: id}
	require.NoError(t, e.pool.QueryRow(bg, `SELECT provider_ref, status::text, amount FROM payment_attempt WHERE id = $1`, id).
		Scan(&a.ref, &a.status, &a.amount))
	return a
}

func success(a attemptRow, source string) VerifiedResult {
	return VerifiedResult{Provider: MethodMock, ProviderRef: a.ref, ProviderTxnID: "TX-" + a.ref, Outcome: OutcomeSuccess,
		Amount: a.amount, ResultCode: "SUCCESS", Source: source, PayerFingerprint: "mock"}
}

func (e *env) ipn(form url.Values) *httptest.ResponseRecorder {
	return e.do(http.MethodPost, "/v1/payments/mock/ipn", form.Encode(),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
}

func (e *env) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.pool.QueryRow(bg, sql, args...).Scan(&n))
	return n
}

func (e *env) str(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var s string
	require.NoError(t, e.pool.QueryRow(bg, sql, args...).Scan(&s))
	return s
}

func (e *env) orderStatus(t *testing.T, id string) string {
	return e.str(t, `SELECT status::text FROM orders WHERE id = $1`, id)
}

// expire runs the hold expiry of o now (07 §6): the order goes EXPIRED and its hold is released.
func (e *env) expire(t *testing.T, o order) {
	t.Helper()
	_, err := e.pool.Exec(bg, `UPDATE hold SET expires_at = now() - interval '10 seconds' WHERE id = $1`, o.hold)
	require.NoError(t, err)
	res, err := e.osvc.OnHoldExpiring(bg, o.hold)
	require.NoError(t, err)
	require.Equal(t, orders.ResultReleased, res)
	require.Equal(t, "EXPIRED", e.orderStatus(t, o.id))
}

// expireWithAttempt expires o with its attempt a past its gateway expiry: a goes EXPIRED with the order.
func (e *env) expireWithAttempt(t *testing.T, o order, a attemptRow) {
	t.Helper()
	_, err := e.pool.Exec(bg, `UPDATE payment_attempt SET expires_at = now() - interval '10 seconds' WHERE id = $1`, a.id)
	require.NoError(t, err)
	e.expire(t, o)
	require.Equal(t, "EXPIRED", e.attemptRow(t, a.id).status)
}

// healthy asserts the inventory invariants (I1–I4, I6) and the money invariants (M1–M3) on one snapshot.
func (e *env) healthy(t *testing.T) {
	t.Helper()
	tx, err := e.pool.BeginTx(bg, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(bg) }()
	v, err := inventory.CheckInvariants(bg, tx)
	require.NoError(t, err)
	require.Empty(t, v)
	m, err := CheckMoneyInvariants(bg, tx)
	require.NoError(t, err)
	require.Empty(t, m)
}
