//go:build int

package identity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/proxyaddr"
	"github.com/dticket/backend/internal/testkit"
)

var bg = context.Background()

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

type env struct {
	pool   *pgxpool.Pool
	rdb    *redis.Client
	clk    *clock
	signer *Signer
	logs   *bytes.Buffer
	h      http.Handler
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
	iurl, err := platform.WithSearchPath(purl, Schema) // identity's own schema (00022)
	require.NoError(t, err)
	pool, err := platform.NewPGPool(bg, iurl, 10, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return &env{pool: pool, rdb: rdb}
}

func (e *env) reset(t *testing.T, mods ...func(*Options)) {
	t.Helper()
	require.NoError(t, e.rdb.FlushDB(bg).Err())
	_, err := e.pool.Exec(bg, `TRUNCATE session, otp_challenge, customer CASCADE`)
	require.NoError(t, err)
	e.clk = &clock{t: time.Now().Truncate(time.Second)}
	e.signer, err = GenerateSigner("idk-1", "dticket-identity", "web")
	require.NoError(t, err)
	e.logs = &bytes.Buffer{}
	o := Options{Pool: e.pool, Redis: e.rdb, Signer: e.signer, Pepper: "test-pepper", Dev: true, OtpMode: "log",
		Log: slog.New(slog.NewJSONHandler(&syncWriter{w: e.logs}, nil)), Now: e.clk.Now}
	for _, f := range mods {
		f(&o)
	}
	m := New(o)
	m.WithAuth(api.NewBuyerAuth(api.BuyerAuthOptions{Issuer: "dticket-identity", Audience: "web", Keys: m.Keys, Log: o.Log}).Middleware)
	r := chi.NewRouter()
	m.Mount(r)
	e.h = r
}

type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

type resp struct {
	code    int
	body    map[string]any
	raw     string
	header  http.Header
	cookies []*http.Cookie
}

func (r resp) errCode() string {
	e, _ := r.body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

type reqOpt struct {
	ua     string
	ip     string
	xff    string
	cookie string
	bearer string
}

func (e *env) do(method, path string, body any, o reqOpt) resp {
	var rd *strings.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil || method == "POST" {
		req.Header.Set("Content-Type", "application/json") // the auth POSTs take JSON only (I3)
	}
	req.Header.Set("User-Agent", "identity-test")
	if o.ua != "" {
		req.Header.Set("User-Agent", o.ua)
	}
	if o.ip != "" {
		req.RemoteAddr = net.JoinHostPort(o.ip, "5555")
	}
	if o.xff != "" {
		req.Header.Set("X-Forwarded-For", o.xff)
	}
	if o.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+o.bearer)
	}
	if o.cookie != "" {
		req.AddCookie(&http.Cookie{Name: "dt_rt", Value: o.cookie})
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	out := resp{code: rec.Code, raw: rec.Body.String(), header: rec.Header(), cookies: rec.Result().Cookies()}
	_ = json.Unmarshal(rec.Body.Bytes(), &out.body)
	return out
}

func (e *env) request(dest string, o reqOpt) resp {
	ch := "email"
	if !strings.Contains(dest, "@") {
		ch = "sms"
	}
	return e.do("POST", "/v1/auth/otp/request", map[string]any{"channel": ch, "destination": dest, "purpose": "login"}, o)
}

func (e *env) lastCode(t *testing.T, dest string) (challengeID, code string) {
	t.Helper()
	r := e.do("GET", "/dev/otp/last?destination="+urlq(dest), nil, reqOpt{})
	require.Equal(t, 200, r.code, r.raw)
	return r.body["challengeId"].(string), r.body["code"].(string)
}

func urlq(s string) string { return strings.ReplaceAll(s, "+", "%2B") }

func (e *env) verify(challengeID, code string) resp {
	return e.do("POST", "/v1/auth/otp/verify", map[string]any{"challengeId": challengeID, "code": code}, reqOpt{})
}

func wrong(code string) string {
	n, _ := strconv.Atoi(code)
	return fmt.Sprintf("%06d", (n+1)%1000000)
}

func rtCookie(t *testing.T, r resp) *http.Cookie {
	t.Helper()
	for _, c := range r.cookies {
		if c.Name == "dt_rt" {
			return c
		}
	}
	t.Fatalf("no dt_rt cookie in %v", r.header)
	return nil
}

func (e *env) login(t *testing.T, dest string) (resp, string) {
	t.Helper()
	r := e.request(dest, reqOpt{})
	require.Equal(t, 200, r.code, r.raw)
	id, code := e.lastCode(t, dest)
	v := e.verify(id, code)
	require.Equal(t, 200, v.code, v.raw)
	return v, rtCookie(t, v).Value
}

func TestIdentity(t *testing.T) {
	e := startEnv(t)

	t.Run("TestDevTokenUpsertsCustomer", func(t *testing.T) {
		e.reset(t)
		verified, unverified := uuid.NewString(), uuid.NewString()
		for _, c := range []struct {
			id string
			pv bool
		}{{verified, true}, {unverified, false}} {
			r := e.do("POST", "/dev/token", map[string]any{"customerId": c.id, "phoneVerified": c.pv}, reqOpt{})
			require.Equal(t, 200, r.code, r.raw)
		}
		var phone string
		var pv bool
		require.NoError(t, e.pool.QueryRow(bg, `SELECT phone, phone_verified_at IS NOT NULL FROM customer WHERE id = $1`, verified).Scan(&phone, &pv))
		require.Equal(t, DevPhone(verified), phone)
		require.Regexp(t, `^\+849[0-9]{8}$`, phone)
		require.True(t, pv)
		require.NoError(t, e.pool.QueryRow(bg, `SELECT phone_verified_at IS NOT NULL FROM customer WHERE id = $1`, unverified).Scan(&pv))
		require.False(t, pv)
		// an existing customer is never changed
		_, err := e.pool.Exec(bg, `UPDATE customer SET full_name = 'Real' WHERE id = $1`, unverified)
		require.NoError(t, err)
		r := e.do("POST", "/dev/token", map[string]any{"customerId": unverified, "phoneVerified": true}, reqOpt{})
		require.Equal(t, 200, r.code, r.raw)
		var name string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT full_name, phone_verified_at IS NOT NULL FROM customer WHERE id = $1`, unverified).Scan(&name, &pv))
		require.Equal(t, "Real", name)
		require.False(t, pv)
		// a fresh id gets a row too; a non-uuid id gets none (and still a token)
		r = e.do("POST", "/dev/token", map[string]any{}, reqOpt{})
		require.Equal(t, 200, r.code, r.raw)
		var n int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM customer WHERE id = $1`, r.body["customerId"]).Scan(&n))
		require.Equal(t, 1, n)
		require.Equal(t, 200, e.do("POST", "/dev/token", map[string]any{"customerId": "cust-1"}, reqOpt{}).code)
	})

	t.Run("TestOtpHappyPath", func(t *testing.T) {
		e.reset(t)
		r := e.request("  Alice@Example.com", reqOpt{})
		require.Equal(t, 200, r.code, r.raw)
		require.ElementsMatch(t, []string{"challengeId", "expiresAt", "resendAfter", "devCode"}, keys(r.body))
		_, err := uuid.Parse(r.body["challengeId"].(string))
		require.NoError(t, err)
		exp, err := time.Parse(time.RFC3339, r.body["expiresAt"].(string))
		require.NoError(t, err)
		require.Equal(t, e.clk.Now().Add(5*time.Minute).Unix(), exp.Unix())
		require.EqualValues(t, 60, r.body["resendAfter"])
		// OTP_MODE=log: the code is printed at info with the masked destination
		id, code := e.lastCode(t, "alice@example.com")
		require.Equal(t, r.body["challengeId"], id)
		require.Regexp(t, `^[0-9]{6}$`, code)
		require.Equal(t, code, r.body["devCode"]) // dev + OTP_MODE=log: the answer carries the code
		require.Contains(t, e.logs.String(), `"msg":"otp issued","destination_masked":"a***@example.com","code":"`+code+`"`)
		// the stored hash is HMAC(pepper, challengeId‖code), destination only as a hash + mask
		var hash []byte
		var masked string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT code_hash, destination_masked FROM otp_challenge WHERE id=$1`, id).Scan(&hash, &masked))
		require.Equal(t, CodeHash([]byte("test-pepper"), id, code), hash)
		require.Equal(t, "a***@example.com", masked)

		v := e.verify(id, code)
		require.Equal(t, 200, v.code, v.raw)
		require.Equal(t, true, v.body["isNewCustomer"])
		require.EqualValues(t, 900, v.body["expiresIn"])
		cust := v.body["customer"].(map[string]any)
		require.Equal(t, "alice@example.com", cust["email"])
		require.Nil(t, cust["phone"])
		require.Nil(t, cust["fullName"])
		require.Contains(t, cust, "phone")
		require.Contains(t, cust, "fullName")
		c := rtCookie(t, v)
		require.Equal(t, "/v1/auth", c.Path)
		require.True(t, c.HttpOnly)
		require.True(t, c.Secure)
		require.Equal(t, http.SameSiteStrictMode, c.SameSite)
		require.Equal(t, 30*24*3600, c.MaxAge)
		require.Len(t, c.Value, 43, "256-bit random, base64url")

		// the token verifies against the JWKS route
		j := e.do("GET", "/v1/auth/.well-known/jwks.json", nil, reqOpt{})
		require.Equal(t, 200, j.code)
		require.Equal(t, "public, max-age=60", j.header.Get("Cache-Control"))
		claims := parseWithJWKS(t, []byte(j.raw), v.body["accessToken"].(string), "dticket-identity", "web")
		require.Equal(t, cust["id"], claims["sub"])
		require.Equal(t, false, claims["phone_verified"])
		require.Equal(t, false, claims["blocked"])
		require.EqualValues(t, e.clk.Now().Unix(), claims["account_created_at"])
		require.EqualValues(t, e.clk.Now().Unix(), claims["iat"])
		require.EqualValues(t, e.clk.Now().Unix()+900, claims["exp"])
		var sid string
		var stored []byte
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text, refresh_token_hash FROM session WHERE subject_id=$1`, cust["id"]).Scan(&sid, &stored))
		require.Equal(t, sid, claims["sid"])
		require.Equal(t, RefreshHash(c.Value), stored, "only the SHA-256 of the refresh token is stored")

		// single use
		require.Equal(t, "OTP_EXPIRED", e.verify(id, code).errCode())

		// second login: same customer, not new
		e.clk.Add(61 * time.Second)
		v2, _ := e.login(t, "alice@example.com")
		require.Equal(t, false, v2.body["isNewCustomer"])
		require.Equal(t, cust["id"], v2.body["customer"].(map[string]any)["id"])

		// sms: phone_verified true
		vs, _ := e.login(t, "0912345678")
		cs := vs.body["customer"].(map[string]any)
		require.Equal(t, "+84912345678", cs["phone"])
		claims = parseWithJWKS(t, []byte(j.raw), vs.body["accessToken"].(string), "dticket-identity", "web")
		require.Equal(t, true, claims["phone_verified"])
	})

	// round 4 / I3: a long multi-byte User-Agent was cut mid-rune at 512 bytes → invalid UTF-8 → 22021 → 500
	t.Run("TestOtpLongMultibyteUserAgent", func(t *testing.T) {
		e.reset(t)
		ua := strings.Repeat("a", 511) + strings.Repeat("é", 50)
		dest := "ua-" + strconv.Itoa(int(time.Now().UnixNano()%1e6)) + "@x.vn"
		r := e.request(dest, reqOpt{ua: ua})
		require.Equal(t, 200, r.code, r.raw)
		id, code := e.lastCode(t, dest)
		v := e.do("POST", "/v1/auth/otp/verify", map[string]any{"challengeId": id, "code": code}, reqOpt{ua: ua})
		require.Equal(t, 200, v.code, v.raw)
	})

	// round 4 / I2: a locked customer gets no token from an OTP login (the code is right): 403 ACCOUNT_LOCKED
	t.Run("TestOtpVerifyLockedCustomer", func(t *testing.T) {
		e.reset(t)
		dest := "locked-" + strconv.Itoa(int(time.Now().UnixNano()%1e6)) + "@x.vn"
		v, _ := e.login(t, dest)
		cid := v.body["customer"].(map[string]any)["id"].(string)
		_, err := e.pool.Exec(bg, `UPDATE customer SET status = 'locked' WHERE id = $1`, cid)
		require.NoError(t, err)
		e.clk.Add(2 * time.Minute) // past the resend interval
		r := e.request(dest, reqOpt{})
		require.Equal(t, 200, r.code, r.raw)
		id, code := e.lastCode(t, dest)
		lv := e.verify(id, code)
		require.Equal(t, 403, lv.code, lv.raw)
		require.Equal(t, "ACCOUNT_LOCKED", lv.errCode())
		require.Nil(t, lv.body["accessToken"])
		for _, c := range lv.cookies {
			require.NotEqual(t, "dt_rt", c.Name)
		}
	})

	t.Run("TestOtpRequestNoEnumeration", func(t *testing.T) {
		e.reset(t)
		e.login(t, "known@example.com")
		e.clk.Add(61 * time.Second)
		known := e.request("known@example.com", reqOpt{})
		unknown := e.request("unknown@example.com", reqOpt{})
		require.Equal(t, known.code, unknown.code)
		require.Equal(t, 200, unknown.code)
		require.ElementsMatch(t, keys(known.body), keys(unknown.body))
		require.Equal(t, known.body["resendAfter"], unknown.body["resendAfter"])
		require.Equal(t, known.body["expiresAt"], unknown.body["expiresAt"])
		require.Equal(t, known.header.Get("Content-Type"), unknown.header.Get("Content-Type"))
		require.Len(t, unknown.raw, len(known.raw))
	})

	t.Run("TestOtpMaxAttempts", func(t *testing.T) {
		e.reset(t)
		require.Equal(t, 200, e.request("max@example.com", reqOpt{}).code)
		id, code := e.lastCode(t, "max@example.com")
		for left := 4; left >= 1; left-- {
			r := e.verify(id, wrong(code))
			require.Equal(t, 400, r.code, r.raw)
			require.Equal(t, "OTP_INVALID", r.errCode())
			require.EqualValues(t, left, r.body["error"].(map[string]any)["details"].(map[string]any)["attemptsLeft"])
		}
		r := e.verify(id, wrong(code))
		require.Equal(t, 429, r.code, r.raw)
		require.Equal(t, "OTP_LOCKED", r.errCode())
		// even the right code no longer works
		r = e.verify(id, code)
		require.Equal(t, 429, r.code, r.raw)
		require.Equal(t, "OTP_LOCKED", r.errCode())
		var attempts int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT attempts FROM otp_challenge WHERE id=$1`, id).Scan(&attempts))
		require.Equal(t, 5, attempts)
		// unknown challenge
		r = e.verify(uuid.NewString(), code)
		require.Equal(t, 400, r.code)
		require.Equal(t, "OTP_INVALID", r.errCode())
	})

	t.Run("TestOtpExpired", func(t *testing.T) {
		e.reset(t)
		require.Equal(t, 200, e.request("late@example.com", reqOpt{}).code)
		id, code := e.lastCode(t, "late@example.com")
		e.clk.Add(5*time.Minute + time.Second)
		r := e.verify(id, code)
		require.Equal(t, 400, r.code, r.raw)
		require.Equal(t, "OTP_EXPIRED", r.errCode())
	})

	t.Run("TestOtpDestinationLock", func(t *testing.T) {
		e.reset(t)
		dest := "lock@example.com"
		for i := 0; i < 3; i++ {
			require.Equal(t, 200, e.request(dest, reqOpt{}).code, i)
			id, code := e.lastCode(t, dest)
			for a := 0; a < 5; a++ {
				e.verify(id, wrong(code))
			}
			e.clk.Add(61 * time.Second)
		}
		r := e.request(dest, reqOpt{})
		require.Equal(t, 429, r.code, r.raw)
		require.Equal(t, "OTP_LOCKED", r.errCode())
		ra, err := strconv.Atoi(r.header.Get("Retry-After"))
		require.NoError(t, err)
		require.InDelta(t, 15*60-61, ra, 2)
		// other destinations are not affected
		require.Equal(t, 200, e.request("other@example.com", reqOpt{}).code)

		e.clk.Add(15 * time.Minute)
		r = e.request(dest, reqOpt{})
		require.Equal(t, 200, r.code, r.raw)
		// a success resets the consecutive-failure count
		id, code := e.lastCode(t, dest)
		require.Equal(t, 200, e.verify(id, code).code)
	})

	t.Run("TestOtpDestinationLockAtVerify", func(t *testing.T) {
		e.reset(t)
		dest := "lock2@example.com"
		require.Equal(t, 200, e.request(dest, reqOpt{}).code)
		pendingID, pendingCode := e.lastCode(t, dest)
		for i := 0; i < 3; i++ {
			e.clk.Add(61 * time.Second)
			require.Equal(t, 200, e.request(dest, reqOpt{}).code, i)
			id, code := e.lastCode(t, dest)
			for a := 0; a < 5; a++ {
				e.verify(id, wrong(code))
			}
		}
		r := e.verify(pendingID, pendingCode)
		require.Equal(t, 429, r.code, r.raw)
		require.Equal(t, "OTP_LOCKED", r.errCode())
		require.NotEmpty(t, r.header.Get("Retry-After"))
	})

	// review I1: the code reaches the log only in OTP_MODE=log
	t.Run("TestOtpCodeNotLoggedOutsideLogMode", func(t *testing.T) {
		for _, mode := range []string{"", "real"} {
			e.reset(t, func(o *Options) { o.OtpMode = mode })
			rq := e.request("quiet@example.com", reqOpt{})
			require.Equal(t, 200, rq.code)
			require.NotContains(t, rq.body, "devCode", mode) // the answer carries the code only in log mode
			_, code := e.lastCode(t, "quiet@example.com")
			require.Contains(t, e.logs.String(), `"msg":"otp issued"`, mode)
			require.Contains(t, e.logs.String(), `"destination_masked":"q***@example.com"`, mode)
			require.NotContains(t, e.logs.String(), code, mode)
			require.NotContains(t, e.logs.String(), `"code"`, mode)
		}
	})

	// review Minor 3: a challenge left (expired or superseded, never consumed) after 1+ wrong codes counts
	// as a failed challenge when the next one for the destination is requested
	t.Run("TestOtpAbandonedChallengesLock", func(t *testing.T) {
		e.reset(t)
		dest := "aband@example.com"
		for i := 0; i < 3; i++ {
			require.Equal(t, 200, e.request(dest, reqOpt{}).code, i)
			id, code := e.lastCode(t, dest)
			require.Equal(t, "OTP_INVALID", e.verify(id, wrong(code)).errCode())
			e.clk.Add(5*time.Minute + time.Second) // expires unused
		}
		r := e.request(dest, reqOpt{})
		require.Equal(t, 429, r.code, r.raw)
		require.Equal(t, "OTP_LOCKED", r.errCode())

		// a challenge with no wrong code, or one consumed after a wrong code, does not count
		e.reset(t)
		dest = "fine@example.com"
		for i := 0; i < 4; i++ {
			require.Equal(t, 200, e.request(dest, reqOpt{}).code, i)
			id, code := e.lastCode(t, dest)
			if i%2 == 0 {
				require.Equal(t, "OTP_INVALID", e.verify(id, wrong(code)).errCode())
				require.Equal(t, 200, e.verify(id, code).code)
			}
			e.clk.Add(61 * time.Second)
		}
		require.Equal(t, 200, e.request(dest, reqOpt{}).code)
	})

	// review Minor 1: per-IP limits use the trusted X-Forwarded-For hop (TRUST_PROXY_HOPS), IPv6 by /64
	t.Run("TestOtpPerIPBehindProxy", func(t *testing.T) {
		e.reset(t, func(o *Options) { o.TrustProxy = proxyaddr.Hops(1) })
		for i := 0; i < 20; i++ {
			require.Equal(t, 200, e.request(fmt.Sprintf("px%d@example.com", i), reqOpt{ip: "127.0.0.1", xff: "203.0.113.5"}).code, i)
		}
		r := e.request("px20@example.com", reqOpt{ip: "127.0.0.1", xff: "6.6.6.6, 203.0.113.5"})
		require.Equal(t, 429, r.code, "a spoofed left entry does not escape the limit")
		require.Equal(t, 200, e.request("px20@example.com", reqOpt{ip: "127.0.0.1", xff: "203.0.113.6"}).code, "another client behind the same proxy")

		for i := 0; i < 20; i++ {
			xff := fmt.Sprintf("2001:db8:5:6::%x", i+1)
			require.Equal(t, 200, e.request(fmt.Sprintf("v6-%d@example.com", i), reqOpt{ip: "127.0.0.1", xff: xff}).code, i)
		}
		r = e.request("v6-20@example.com", reqOpt{ip: "127.0.0.1", xff: "2001:db8:5:6:ffff::1"})
		require.Equal(t, 429, r.code, "same /64")
		require.Equal(t, 200, e.request("v6-20@example.com", reqOpt{ip: "127.0.0.1", xff: "2001:db8:5:7::1"}).code)

		// without trusted hops the socket address is the client (XFF ignored)
		e.reset(t)
		for i := 0; i < 20; i++ {
			require.Equal(t, 200, e.request(fmt.Sprintf("s%d@example.com", i), reqOpt{ip: "127.0.0.1", xff: fmt.Sprintf("203.0.113.%d", i)}).code, i)
		}
		require.Equal(t, 429, e.request("s20@example.com", reqOpt{ip: "127.0.0.1", xff: "198.51.100.1"}).code)
	})

	t.Run("TestOtpRateLimits", func(t *testing.T) {
		e.reset(t)
		dest := "rl@example.com"
		require.Equal(t, 200, e.request(dest, reqOpt{}).code)
		r := e.request(dest, reqOpt{})
		require.Equal(t, 429, r.code, r.raw)
		require.Equal(t, "RATE_LIMITED", r.errCode())
		require.Equal(t, "60", r.header.Get("Retry-After"))
		e.clk.Add(30 * time.Second)
		r = e.request(dest, reqOpt{})
		require.Equal(t, 429, r.code)
		require.Equal(t, "30", r.header.Get("Retry-After"))
		e.clk.Add(31 * time.Second)
		// 5 per hour: 4 more, 61 s apart
		for i := 0; i < 4; i++ {
			require.Equal(t, 200, e.request(dest, reqOpt{}).code, i)
			e.clk.Add(61 * time.Second)
		}
		r = e.request(dest, reqOpt{})
		require.Equal(t, 429, r.code, "6th in the hour")
		require.Equal(t, "RATE_LIMITED", r.errCode())
		ra, _ := strconv.Atoi(r.header.Get("Retry-After"))
		require.InDelta(t, 3600-5*61, ra, 2)
		// 10 per day
		e.clk.Add(time.Hour)
		for i := 0; i < 5; i++ {
			require.Equal(t, 200, e.request(dest, reqOpt{}).code, i)
			e.clk.Add(61 * time.Second)
		}
		e.clk.Add(time.Hour)
		r = e.request(dest, reqOpt{})
		require.Equal(t, 429, r.code, "11th in the day")
		ra, _ = strconv.Atoi(r.header.Get("Retry-After"))
		require.Greater(t, ra, 3600*20)

		// 20 per IP per hour, across destinations
		e.reset(t)
		for i := 0; i < 20; i++ {
			require.Equal(t, 200, e.request(fmt.Sprintf("ip%d@example.com", i), reqOpt{ip: "198.51.100.7"}).code, i)
		}
		r = e.request("ip20@example.com", reqOpt{ip: "198.51.100.7"})
		require.Equal(t, 429, r.code)
		require.Equal(t, "RATE_LIMITED", r.errCode())
		require.Equal(t, 200, e.request("ip20@example.com", reqOpt{ip: "198.51.100.8"}).code)
	})

	t.Run("TestSmsOnlyVN", func(t *testing.T) {
		e.reset(t)
		for _, d := range []string{"+14155550100", "+447946000000", "+8491234"} {
			r := e.request(d, reqOpt{})
			require.Equal(t, 400, r.code, d)
			require.Equal(t, "VALIDATION_FAILED", r.errCode(), d)
		}
		require.Equal(t, 200, e.request("+84912345678", reqOpt{}).code)
		// only purpose=login, only email|sms
		for _, b := range []map[string]any{
			{"channel": "email", "destination": "p@example.com", "purpose": "verify_phone"},
			{"channel": "email", "destination": "p@example.com"},
			{"channel": "fax", "destination": "p@example.com", "purpose": "login"},
			{"channel": "email", "destination": "nope", "purpose": "login"},
		} {
			r := e.do("POST", "/v1/auth/otp/request", b, reqOpt{})
			require.Equal(t, 400, r.code, b)
			require.Equal(t, "VALIDATION_FAILED", r.errCode(), b)
		}
	})

	// round 5 / m1: a refresh racing with a block (its session not revoked yet) still gets no token
	t.Run("TestRefreshRefusesLockedCustomer", func(t *testing.T) {
		e.reset(t)
		v, rt := e.login(t, "locked-refresh@example.com")
		cid := v.body["customer"].(map[string]any)["id"].(string)
		_, err := e.pool.Exec(bg, `UPDATE customer SET status = 'locked' WHERE id = $1`, cid)
		require.NoError(t, err)
		e.clk.Add(time.Minute)
		r := e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: rt})
		require.Equal(t, 403, r.code, r.raw)
		require.Equal(t, "ACCOUNT_LOCKED", r.errCode())
		require.Nil(t, r.body["accessToken"])
	})

	t.Run("TestRefreshRotates", func(t *testing.T) {
		e.reset(t)
		v, rt1 := e.login(t, "rot@example.com")
		cid := v.body["customer"].(map[string]any)["id"]
		e.clk.Add(time.Minute)
		r := e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: rt1})
		require.Equal(t, 200, r.code, r.raw)
		require.ElementsMatch(t, []string{"accessToken", "expiresIn", "customer"}, keys(r.body))
		require.Equal(t, cid, r.body["customer"].(map[string]any)["id"])
		rt2 := rtCookie(t, r).Value
		require.NotEqual(t, rt1, rt2)
		claims := parseWithJWKS(t, e.signer.JWKS(), r.body["accessToken"].(string), "dticket-identity", "web")
		require.Equal(t, cid, claims["sub"])

		// the old token is rotated, the new one belongs to the same family
		var fam1, fam2 string
		var rotated *time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT family_id::text, rotated_at FROM session WHERE refresh_token_hash=$1`, RefreshHash(rt1)).Scan(&fam1, &rotated))
		require.NotNil(t, rotated)
		require.NoError(t, e.pool.QueryRow(bg, `SELECT family_id::text FROM session WHERE refresh_token_hash=$1`, RefreshHash(rt2)).Scan(&fam2))
		require.Equal(t, fam1, fam2)

		// a parallel request with rt1 inside the 10 s grace still gets an access token, no new cookie
		e.clk.Add(5 * time.Second)
		g := e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: rt1})
		require.Equal(t, 200, g.code, g.raw)
		require.Empty(t, g.cookies)

		e.clk.Add(time.Minute)
		r = e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: rt2})
		require.Equal(t, 200, r.code, r.raw)

		// no cookie / garbage
		r = e.do("POST", "/v1/auth/refresh", nil, reqOpt{})
		require.Equal(t, 401, r.code)
		require.Equal(t, "REFRESH_INVALID", r.errCode())
		r = e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: "garbage"})
		require.Equal(t, 401, r.code)

		// sliding 30 days
		_, rt := e.login(t, "slide@example.com")
		e.clk.Add(31 * 24 * time.Hour)
		r = e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: rt})
		require.Equal(t, 401, r.code)
		require.Equal(t, "REFRESH_INVALID", r.errCode())

		// absolute 90 days, even when used every 20 days
		e.clk.Add(time.Hour)
		_, rt = e.login(t, "abs@example.com")
		for i := 0; i < 4; i++ {
			e.clk.Add(20 * 24 * time.Hour)
			r = e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: rt})
			require.Equal(t, 200, r.code, i)
			rt = rtCookie(t, r).Value
		}
		e.clk.Add(11 * 24 * time.Hour) // day 91
		r = e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: rt})
		require.Equal(t, 401, r.code)
	})

	t.Run("TestRefreshReuseRevokesFamily", func(t *testing.T) {
		e.reset(t)
		_, rt1 := e.login(t, "reuse@example.com")
		r := e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: rt1})
		require.Equal(t, 200, r.code)
		rt2 := rtCookie(t, r).Value
		e.clk.Add(11 * time.Second)
		r = e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: rt1})
		require.Equal(t, 401, r.code, r.raw)
		require.Equal(t, "REFRESH_INVALID", r.errCode())
		r = e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: rt2})
		require.Equal(t, 401, r.code, "the whole family is revoked")
		var n int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM session WHERE revoke_reason='reuse_detected'`).Scan(&n))
		require.Equal(t, 2, n)
		require.Contains(t, e.logs.String(), "refresh token reuse")
	})

	t.Run("TestLogoutRevokes", func(t *testing.T) {
		e.reset(t)
		_, rt := e.login(t, "out@example.com")
		r := e.do("POST", "/v1/auth/logout", nil, reqOpt{cookie: rt})
		require.Equal(t, 204, r.code, r.raw)
		c := rtCookie(t, r)
		require.Empty(t, c.Value)
		require.Less(t, c.MaxAge, 0)
		require.Equal(t, "/v1/auth", c.Path)
		r = e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: rt})
		require.Equal(t, 401, r.code)
		var reason string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT revoke_reason FROM session WHERE refresh_token_hash=$1`, RefreshHash(rt)).Scan(&reason))
		require.Equal(t, "logout", reason)
		// without a cookie: still 204
		require.Equal(t, 204, e.do("POST", "/v1/auth/logout", nil, reqOpt{}).code)

		// all: every session of the customer
		e.clk.Add(61 * time.Second)
		_, a := e.login(t, "out@example.com")
		e.clk.Add(61 * time.Second)
		_, b := e.login(t, "out@example.com")
		require.Equal(t, 204, e.do("POST", "/v1/auth/logout", map[string]any{"all": true}, reqOpt{cookie: a}).code)
		require.Equal(t, 401, e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: b}).code)
	})
	t.Run("TestMeProfile", func(t *testing.T) {
		e.reset(t)
		require.Equal(t, 401, e.do("GET", "/v1/me", nil, reqOpt{}).code)
		require.Equal(t, 401, e.do("PATCH", "/v1/me", map[string]any{"fullName": "An"}, reqOpt{}).code)
		v, _ := e.login(t, "+84912345678")
		require.Equal(t, true, v.body["isNewCustomer"])
		tok := v.body["accessToken"].(string)
		me := e.do("GET", "/v1/me", nil, reqOpt{bearer: tok})
		require.Equal(t, 200, me.code, me.raw)
		require.Equal(t, "+84912345678", me.body["phone"])
		require.Equal(t, true, me.body["phoneVerified"])
		require.Nil(t, me.body["fullName"])
		require.Equal(t, "no-store", me.header.Get("Cache-Control"))
		// names are trimmed and whitespace runs folded
		p := e.do("PATCH", "/v1/me", map[string]any{"fullName": "  Nguyễn \t Văn   An "}, reqOpt{bearer: tok})
		require.Equal(t, 200, p.code, p.raw)
		require.Equal(t, "Nguyễn Văn An", p.body["fullName"])
		require.Equal(t, "Nguyễn Văn An", e.do("GET", "/v1/me", nil, reqOpt{bearer: tok}).body["fullName"])
		for _, bad := range []any{"A", "  ", strings.Repeat("a", 101), "An\u0000h", nil} {
			r := e.do("PATCH", "/v1/me", map[string]any{"fullName": bad}, reqOpt{bearer: tok})
			require.Equal(t, 400, r.code, "%v: %s", bad, r.raw)
			require.Equal(t, "VALIDATION_FAILED", r.errCode())
		}
		require.Equal(t, 400, e.do("PATCH", "/v1/me", map[string]any{}, reqOpt{bearer: tok}).code)
		// the next login of the same phone is the same account, with the name
		e.clk.Add(61 * time.Second) // 1 code / 60 s per destination
		v2, _ := e.login(t, "+84912345678")
		require.Equal(t, false, v2.body["isNewCustomer"])
		require.Equal(t, "Nguyễn Văn An", v2.body["customer"].(map[string]any)["fullName"])
		// a deleted account reads as not found
		_, err := e.pool.Exec(bg, `UPDATE customer SET status = 'deleted' WHERE phone = '+84912345678'`)
		require.NoError(t, err)
		require.Equal(t, 404, e.do("GET", "/v1/me", nil, reqOpt{bearer: tok}).code)
		require.Equal(t, 404, e.do("PATCH", "/v1/me", map[string]any{"fullName": "Bình"}, reqOpt{bearer: tok}).code)
	})
}
