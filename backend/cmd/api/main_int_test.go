//go:build int

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"github.com/dticket/backend/internal/blocklist"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/core"
)

type signer struct {
	url  string
	kid  string
	priv ed25519.PrivateKey
}

func keyServer(t *testing.T, path, kid string) *signer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	body, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(pub), "kid": kid, "alg": "EdDSA", "use": "sig",
	}}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return &signer{url: srv.URL + path, kid: kid, priv: priv}
}

func (s *signer) sign(t *testing.T, c jwt.MapClaims) string {
	t.Helper()
	tk := jwt.NewWithClaims(jwt.SigningMethodEdDSA, c)
	tk.Header["kid"] = s.kid
	out, err := tk.SignedString(s.priv)
	require.NoError(t, err)
	return out
}

// TestRunGuardRedisDown: cmd/api wires the orders route behind buyer auth and the guard, and the guard's
// Redis client is tuned (guard.TuneRedisOptions): once Redis is gone (container stopped, connection
// refused) an admitted buyer is served by the in-process fallbacks (201), not answered 503 because the
// refused connection was retried past the 250 ms Redis timeout and classed "slow" (Task 2 finding 3).
func TestRunGuardRedisDown(t *testing.T) {
	ctx := context.Background()
	var purl, rurl string
	var stopRedis func()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); purl = testkit.StartPG(t) }()
	go func() { defer wg.Done(); rurl, stopRedis = testkit.StartRedisStoppable(t) }()
	wg.Wait()
	if purl == "" || rurl == "" {
		t.FailNow()
	}
	queue := keyServer(t, "/wr/v1/.well-known/jwks.json", "wra-1")

	// seed: a live PG session, the Redis cfg, two admitted buyers (entry in Redis, admission row in PG)
	pool, err := platform.NewPGPool(ctx, purl, 2, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	rdb, err := platform.NewRedis(rurl)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rdb.Close() })
	k := core.NewKeys("main")
	sid := uuid.NewString()
	pre := time.Now().Add(-20 * time.Minute)
	_, err = pool.Exec(ctx, `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate, hold_rate, hold_budget, created_by)
		VALUES ($1, 'main', 7, 'ACTIVE', $2, $3, 70, 150, 6, $4)`, sid, pre, pre.Add(15*time.Minute), uuid.NewString())
	require.NoError(t, err)
	require.NoError(t, rdb.Set(ctx, k.Boot, "test-boot", 0).Err())
	require.NoError(t, rdb.HSet(ctx, k.Cfg, "state", "ACTIVE", "epoch", "7", "sessionId", sid, "holdRate", "150", "holdBudget", "6").Err())

	cfg, err := api.LoadConfig(map[string]string{
		"DATABASE_URL": purl, "REDIS_URL": rurl, "WR_JWKS_URL": queue.url, "APP_ENV": "test", "IDENTITY_DEV": "1",
		// the rollback wiring (plan services-split Task 8): identity in the api, on its own schema; the
		// customer_proj fallback and a block reach it over this api's own gRPC
		"IDENTITY_MODE": "inprocess",
	})
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- run(rctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), ln) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	base := "http://" + ln.Addr().String()

	// buyer tokens come from the api's own identity module (POST /dev/token, IDENTITY_DEV=1) and are
	// verified in process
	devToken := func(cid string) string {
		res, err := http.Post(base+"/dev/token", "application/json", strings.NewReader(`{"customerId":"`+cid+`"}`))
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, 200, res.StatusCode)
		var out struct{ AccessToken, CustomerID string }
		require.NoError(t, json.NewDecoder(res.Body).Decode(&out))
		require.Equal(t, cid, out.CustomerID)
		return out.AccessToken
	}
	jw, err := http.Get(base + "/v1/auth/.well-known/jwks.json")
	require.NoError(t, err)
	_ = jw.Body.Close()
	require.Equal(t, 200, jw.StatusCode)

	// a show on sale (orders hold real tickets now)
	var showID, ttID string
	require.NoError(t, pool.QueryRow(ctx, `WITH c AS (INSERT INTO category (name) VALUES ('Nhạc') RETURNING id),
        v AS (INSERT INTO venue (name, province_code) VALUES ('Nhà hát', '79') RETURNING id),
        e AS (INSERT INTO event (slug, title, category_id, organizer_name, status)
              SELECT 'dem-nhac', 'Đêm nhạc', c.id, 'BTC', 'ON_SALE' FROM c RETURNING id),
        s AS (INSERT INTO show (event_id, venue_id, starts_at, ends_at)
              SELECT e.id, v.id, now() + interval '30 days', now() + interval '30 days 3 hours' FROM e, v RETURNING id)
      INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity, sale_starts_at, sale_ends_at)
      SELECT s.id, 1, 'GA', 'Vé thường', 500000, 'GA', 100, now() - interval '1 hour', now() + interval '1 day' FROM s
      RETURNING show_id::text, id::text`).Scan(&showID, &ttID))
	// commerce's sale projection of the event (SALE_STATE_SOURCE=projection): what the admin route's push or
	// the deploy backfill writes
	require.NoError(t, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var eventID string
		if err := tx.QueryRow(ctx, `SELECT event_id::text FROM show WHERE id = $1`, showID).Scan(&eventID); err != nil {
			return err
		}
		// the definition catalog's admin API would have written (catalog_ticket_type_def, Task 11)
		if _, err := tx.Exec(ctx, `INSERT INTO catalog_ticket_type_def (id, show_id, seq_no, code, name, price, mode, initial_capacity,
            sale_starts_at, sale_ends_at) SELECT id, show_id, seq_no, code, name, price, mode, capacity, sale_starts_at, sale_ends_at
            FROM ticket_type WHERE id = $1`, ttID); err != nil {
			return err
		}
		st, err := catalog.BuildEventState(ctx, tx, eventID)
		if err != nil {
			return err
		}
		_, err = saleproj.ApplyEventState(ctx, pool, st)
		return err
	}))
	orderBody := `{"showId":"` + showID + `","items":[{"ticketTypeId":"` + ttID + `","qty":1}]}`

	type buyer struct{ auth, token string }
	admit := func(seq int) buyer {
		cid, jti := uuid.NewString(), uuid.NewString()
		_, err := pool.Exec(ctx, `INSERT INTO identity.customer (id, phone, phone_verified_at) VALUES ($1::uuid, '+84' || $1::text, now())`, cid)
		require.NoError(t, err)
		now := time.Now().Unix()
		require.NoError(t, rdb.HSet(ctx, k.Entry(cid), "status", "ADMITTED", "jti", jti, "holdsUsed", "0", "seq", "1").Err())
		tok := queue.sign(t, jwt.MapClaims{"qid": "main", "ep": 7, "seq": 1, "iss": "dticket-wr", "aud": "dticket-api",
			"sub": cid, "jti": jti, "iat": now, "nbf": now, "exp": now + 900})
		_, err = pool.Exec(ctx, `INSERT INTO waiting_room_admission (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at)
			VALUES ($1, $2, $3, $4, 'wra-1', $5, now(), to_timestamp($6))`, jti, sid, cid, seq, tok, now+900)
		require.NoError(t, err)
		return buyer{auth: "Bearer " + devToken(cid), token: tok}
	}
	a, b := admit(1), admit(2)
	blockedBuyer := admit(3)

	order := func(by buyer) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, base+"/v1/me/orders", strings.NewReader(orderBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", uuid.NewString())
		req.Header.Set("Authorization", by.auth)
		req.Header.Set("X-Admission-Token", by.token)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}

	// unauthenticated → 401 (auth runs before the guard)
	res, err := http.Post(base+"/v1/me/orders", "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	_ = res.Body.Close()
	require.Equal(t, 401, res.StatusCode)

	code, body := order(a)
	require.Equal(t, 201, code, body)
	var created struct{ OrderID string }
	require.NoError(t, json.Unmarshal([]byte(body), &created))

	// the job runner runs in this process (worker pool): a due hold.expire job expires the order
	_, err = pool.Exec(ctx, `UPDATE hold SET expires_at = now() - interval '3 seconds' WHERE order_id = $1`, created.OrderID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE job SET run_at = now() WHERE payload->>'orderId' = $1`, created.OrderID)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var st string
		return pool.QueryRow(ctx, `SELECT status::text FROM orders WHERE id = $1`, created.OrderID).Scan(&st) == nil && st == "EXPIRED"
	}, 10*time.Second, 100*time.Millisecond)

	// B2 (chaos CH-09): the api publishes its order-route health for the brake every second
	require.Eventually(t, func() bool {
		f, err := rdb.HGetAll(ctx, k.ApiHealth).Result()
		if err != nil || len(f) != 1 {
			return false
		}
		for _, v := range f {
			var r struct{ Ts, Total, Err5xx int64 }
			return json.Unmarshal([]byte(v), &r) == nil && r.Total == 1 && r.Err5xx == 0 && time.Now().UnixMilli()-r.Ts < 3_000
		}
		return false
	}, 5*time.Second, 100*time.Millisecond)

	// round 4 I2: an admin block holds at the api at once: the buyer's valid (blocked=false) token is refused
	var blockedCid string
	require.NoError(t, pool.QueryRow(ctx, `SELECT customer_id::text FROM waiting_room_admission WHERE token = $1`, blockedBuyer.token).Scan(&blockedCid))
	require.NoError(t, blocklist.Mark(ctx, rdb, blockedCid))
	code, body = order(blockedBuyer)
	require.Equal(t, 403, code, body)
	require.Contains(t, body, "ACCOUNT_BLOCKED")

	stopRedis()
	start := time.Now()
	code, body = order(b)
	require.Equal(t, 201, code, "Redis down must use the in-process fallback, not 503: %s", body)
	require.Less(t, time.Since(start), 2*time.Second)

	// I4: identity on Redis down answers 503 with Retry-After, fast (own client: no retry, one dial)
	start = time.Now()
	res, err = http.Post(base+"/v1/auth/otp/request", "application/json",
		strings.NewReader(`{"channel":"email","destination":"down@redis.test","purpose":"login"}`))
	require.NoError(t, err)
	body2, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	require.Equal(t, 503, res.StatusCode, string(body2))
	require.NotEmpty(t, res.Header.Get("Retry-After"))
	require.Less(t, time.Since(start), 2*time.Second)
}
