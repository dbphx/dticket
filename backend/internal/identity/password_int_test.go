//go:build int

package identity

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPasswordLogin(t *testing.T) {
	e := startEnv(t)

	var verifies atomic.Int32
	orig := argonKey // counts argon2id runs (the real hash work)
	argonKey = func(pw, salt []byte, t, m uint32, p uint8, n uint32) []byte {
		verifies.Add(1)
		return orig(pw, salt, t, m, p, n)
	}
	t.Cleanup(func() { argonKey = orig })

	// customer with a username and a password, set through SetPassword (Task 2 reuses it)
	mk := func(t *testing.T, username, phone, password, status string) string {
		t.Helper()
		var id string
		require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO customer (phone, phone_verified_at, username, full_name, status)
			VALUES ($1, now(), $2, 'Nguyễn Văn A', $3) RETURNING id::text`, phone, username, status).Scan(&id))
		if password != "" {
			m := New(Options{Pool: e.pool, Signer: e.signer, Now: e.clk.Now})
			require.NoError(t, m.SetPassword(bg, id, password))
		}
		return id
	}
	login := func(u, p string, o reqOpt) resp {
		return e.do("POST", "/v1/auth/password/login", map[string]any{"username": u, "password": p}, o)
	}

	t.Run("TestPasswordLoginTooLong", func(t *testing.T) {
		e.reset(t)
		mk(t, "longpw", "+84912345699", "abcdefg1", "active")
		verifies.Store(0)
		r := login("longpw", strings.Repeat("a1", 129), reqOpt{ip: "203.0.113.99"})
		require.Equal(t, 401, r.code, r.raw)
		require.Equal(t, "INVALID_CREDENTIALS", r.errCode())
		require.Zero(t, verifies.Load(), "refused before any argon2id work")
		wrong := login("longpw", "wrongpass1", reqOpt{ip: "203.0.113.98"})
		require.Equal(t, wrong.raw, r.raw, "the same body as any wrong password")
	})

	t.Run("TestPasswordLoginOk", func(t *testing.T) {
		e.reset(t)
		id := mk(t, "alice.99", "+84912345601", "abcdefg1", "active")
		var setAt *time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT password_set_at FROM customer WHERE id = $1`, id).Scan(&setAt))
		require.NotNil(t, setAt)

		r := login("  Alice.99 ", "abcdefg1", reqOpt{ip: "203.0.113.7", ua: "pw-test"})
		require.Equal(t, 200, r.code, r.raw)
		// same answer shape as OTP verify
		require.ElementsMatch(t, []string{"accessToken", "expiresIn", "customer", "isNewCustomer"}, keys(r.body))
		require.Equal(t, false, r.body["isNewCustomer"])
		cust := r.body["customer"].(map[string]any)
		require.ElementsMatch(t, []string{"id", "email", "phone", "fullName"}, keys(cust))
		require.Equal(t, id, cust["id"])
		require.Equal(t, "+84912345601", cust["phone"])
		require.NotEmpty(t, r.body["accessToken"])
		require.NotContains(t, r.raw, "argon2")
		c := rtCookie(t, r)
		require.Equal(t, "/v1/auth", c.Path)
		require.True(t, c.HttpOnly)
		require.Equal(t, http.SameSiteStrictMode, c.SameSite)
		require.Equal(t, int(SessionSliding/time.Second), c.MaxAge)

		var method, ip, ua string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT auth_method, host(ip), user_agent FROM session WHERE refresh_token_hash = $1`,
			RefreshHash(c.Value)).Scan(&method, &ip, &ua))
		require.Equal(t, "password", method)
		require.Equal(t, "203.0.113.7", ip)
		require.Equal(t, "pw-test", ua)

		// the refresh cookie works, and the child session keeps auth_method
		rr := e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: c.Value})
		require.Equal(t, 200, rr.code, rr.raw)
		require.NoError(t, e.pool.QueryRow(bg, `SELECT auth_method FROM session WHERE refresh_token_hash = $1`,
			RefreshHash(rtCookie(t, rr).Value)).Scan(&method))
		require.Equal(t, "password", method)

		require.Contains(t, e.logs.String(), `"password login"`)
		require.NotContains(t, e.logs.String(), "abcdefg1")
	})

	t.Run("TestPasswordLoginFailuresIdentical", func(t *testing.T) {
		e.reset(t)
		mk(t, "bob", "+84912345602", "abcdefg1", "active")
		mk(t, "locked.one", "+84912345603", "abcdefg1", "locked")
		mk(t, "gone.one", "+84912345604", "abcdefg1", "deletion_pending")
		mk(t, "nopass", "+84912345605", "", "active")
		corrupt := mk(t, "corrupt", "+84912345611", "abcdefg1", "active")
		_, err := e.pool.Exec(bg, `UPDATE customer SET password_hash = replace(password_hash, 'm=19456', 'm=65537') WHERE id = $1`, corrupt)
		require.NoError(t, err)
		cases := []struct{ name, u, p string }{
			{"wrong password", "bob", "abcdefg2"},
			{"unknown user", "nobody", "abcdefg1"},
			{"bad-format username", "1bad name!", "abcdefg1"},
			{"empty username", "", "abcdefg1"},
			{"locked", "locked.one", "abcdefg1"},
			{"deletion pending", "gone.one", "abcdefg1"},
			{"no password set", "nopass", "abcdefg1"},
			{"empty password", "bob", ""},
			{"stored hash over the bounds", "corrupt", "abcdefg1"},
		}
		var first resp
		for i, c := range cases {
			verifies.Store(0)
			r := login(c.u, c.p, reqOpt{ip: "198.51.100." + strconv.Itoa(i+1)})
			require.Equal(t, 401, r.code, c.name+": "+r.raw)
			require.Equal(t, int32(1), verifies.Load(), c.name+": exactly one argon2id verify")
			for _, ck := range r.cookies {
				require.NotEqual(t, "dt_rt", ck.Name, c.name)
			}
			if i == 0 {
				first = r
				require.Equal(t, "INVALID_CREDENTIALS", r.errCode())
				continue
			}
			require.Equal(t, first.raw, r.raw, c.name+": same body")
		}
		var n int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM session`).Scan(&n))
		require.Zero(t, n)
		require.Zero(t, len(argonSem), "every slot released")
		logs := e.logs.String()
		require.Contains(t, logs, "stored hash unreadable")
		require.Contains(t, logs, `"username_masked":"b***"`)
		require.Contains(t, logs, `"ip":"198.51.100.1"`)
		require.NotContains(t, logs, "abcdefg")
		require.NotContains(t, logs, `"nobody"`)
	})

	t.Run("TestPasswordLoginUsernameLimit", func(t *testing.T) {
		e.reset(t)
		mk(t, "carol", "+84912345606", "abcdefg1", "active")
		for i := 0; i < PasswordFailsPerUser; i++ {
			// different IPs and spellings: the counter keys on the normalized username
			u := []string{"carol", "CAROL", " Carol "}[i%3]
			r := login(u, "wrong-pass1", reqOpt{ip: "198.51.100." + strconv.Itoa(10+i)})
			require.Equal(t, 401, r.code, r.raw)
		}
		verifies.Store(0)
		r := login("carol", "abcdefg1", reqOpt{ip: "198.51.100.99"}) // even the right password
		require.Equal(t, 429, r.code, r.raw)
		require.Equal(t, "RATE_LIMITED", r.errCode())
		ra := r.body["error"].(map[string]any)["details"].(map[string]any)["retryAfter"].(float64)
		require.InDelta(t, PasswordFailWindow.Seconds(), ra, 1)
		require.Equal(t, strconv.Itoa(int(ra)), r.header.Get("Retry-After"))
		require.Zero(t, verifies.Load(), "no hash work when limited")
		// another username is not affected
		mk(t, "dave", "+84912345607", "abcdefg1", "active")
		require.Equal(t, 200, login("dave", "abcdefg1", reqOpt{ip: "198.51.100.99"}).code)
		// the window slides
		e.clk.Add(PasswordFailWindow + time.Second)
		require.Equal(t, 200, login("carol", "abcdefg1", reqOpt{ip: "198.51.100.99"}).code)
	})

	t.Run("TestPasswordLoginBadFormatUsernameLimited", func(t *testing.T) {
		e.reset(t)
		for i := 0; i < PasswordFailsPerUser; i++ {
			require.Equal(t, 401, login("Bad Name!", "x", reqOpt{ip: "198.51.100." + strconv.Itoa(20+i)}).code)
		}
		r := login("bad name!", "x", reqOpt{ip: "198.51.100.30"})
		require.Equal(t, 429, r.code, r.raw)
	})

	t.Run("TestPasswordLoginIPLimit", func(t *testing.T) {
		e.reset(t)
		mk(t, "erin", "+84912345608", "abcdefg1", "active")
		ip := reqOpt{ip: "203.0.113.50"}
		for i := 0; i < PasswordFailsPerIP; i++ {
			r := login("user"+strconv.Itoa(i), "abcdefg1", ip)
			require.Equal(t, 401, r.code, r.raw)
		}
		verifies.Store(0)
		r := login("erin", "abcdefg1", ip)
		require.Equal(t, 429, r.code, r.raw)
		require.Equal(t, "RATE_LIMITED", r.errCode())
		require.Zero(t, verifies.Load())
		require.Equal(t, 200, login("erin", "abcdefg1", reqOpt{ip: "203.0.113.51"}).code, "another IP")
	})

	t.Run("TestPasswordLoginSuccessClearsUsernameCounter", func(t *testing.T) {
		e.reset(t)
		mk(t, "frank", "+84912345609", "abcdefg1", "active")
		ip := reqOpt{ip: "203.0.113.60"}
		for i := 0; i < PasswordFailsPerUser-1; i++ {
			require.Equal(t, 401, login("frank", "nope12345", ip).code)
		}
		require.Equal(t, 200, login("frank", "abcdefg1", ip).code)
		for i := 0; i < PasswordFailsPerUser; i++ {
			require.Equal(t, 401, login("frank", "nope12345", ip).code, "failure %d after the success", i+1)
		}
		require.Equal(t, 429, login("frank", "abcdefg1", ip).code)
		// successes are not counted against the IP: 4 + 5 failures + 1 success < 20
		var n int64
		n, err := e.rdb.ZCard(bg, passwordIPKeyPrefix+"203.0.113.60").Result()
		require.NoError(t, err)
		require.EqualValues(t, 9, n)
	})

	t.Run("TestPasswordLoginArgonSlotsFull", func(t *testing.T) {
		e.reset(t)
		mk(t, "hank", "+84912345612", "abcdefg1", "active")
		origWait := argonWait
		argonWait = 100 * time.Millisecond
		t.Cleanup(func() { argonWait = origWait })
		fillArgonSlots(t)
		verifies.Store(0)
		start := time.Now()
		r := login("hank", "abcdefg1", reqOpt{ip: "203.0.113.70"})
		require.Equal(t, 503, r.code, r.raw)
		require.Equal(t, "SERVICE_UNAVAILABLE", r.errCode())
		require.NotEmpty(t, r.header.Get("Retry-After"))
		require.Less(t, time.Since(start), time.Second)
		require.Zero(t, verifies.Load())
		for len(argonSem) > 0 {
			<-argonSem
		}
		require.Equal(t, 200, login("hank", "abcdefg1", reqOpt{ip: "203.0.113.70"}).code)
		require.Zero(t, len(argonSem))
	})

	// A busy sign-in (503, no verify) is refunded: filling the pool + requests naming a victim must not
	// lock the victim out.
	t.Run("TestPasswordLoginBusyIsNotAFailure", func(t *testing.T) {
		e.reset(t)
		mk(t, "ivy", "+84912345613", "abcdefg1", "active")
		origWait := argonWait
		argonWait = 20 * time.Millisecond
		t.Cleanup(func() { argonWait = origWait })
		// one real failure first: the refund must not clear it
		require.Equal(t, 401, login("ivy", "wrong-pass1", reqOpt{ip: "203.0.113.80"}).code)
		fillArgonSlots(t)
		for i := 0; i < PasswordFailsPerUser+1; i++ {
			r := login("ivy", "wrong-pass1", reqOpt{ip: "203.0.113.80"})
			require.Equal(t, 503, r.code, r.raw)
		}
		for len(argonSem) > 0 {
			<-argonSem
		}
		n, err := e.rdb.ZCard(bg, passwordIPKeyPrefix+"203.0.113.80").Result()
		require.NoError(t, err)
		require.EqualValues(t, 1, n, "only the real failure counts")
		r := login("ivy", "wrong-pass2", reqOpt{ip: "203.0.113.80"})
		require.Equal(t, 401, r.code, r.raw)
		require.Equal(t, 200, login("ivy", "abcdefg1", reqOpt{ip: "203.0.113.80"}).code)
	})

	t.Run("TestPasswordLoginSameSite", func(t *testing.T) {
		e.reset(t)
		mk(t, "gina", "+84912345610", "abcdefg1", "active")
		do := func(ct string, hdr ...string) *httptest.ResponseRecorder {
			req := httptest.NewRequest("POST", "http://dticket.test/v1/auth/password/login",
				strings.NewReader(`{"username":"gina","password":"abcdefg1"}`))
			req.Header.Set("Content-Type", ct)
			for i := 0; i+1 < len(hdr); i += 2 {
				req.Header.Set(hdr[i], hdr[i+1])
			}
			rec := httptest.NewRecorder()
			e.h.ServeHTTP(rec, req)
			return rec
		}
		require.Equal(t, 403, do("application/json", "Origin", "https://evil.test").Code)
		require.Equal(t, 403, do("application/json", "Sec-Fetch-Site", "cross-site").Code)
		require.Equal(t, 415, do("text/plain").Code)
		ok := do("application/json", "Origin", "https://dticket.test", "Sec-Fetch-Site", "same-origin")
		require.Equal(t, 200, ok.Code, ok.Body.String())
		var n int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM session`).Scan(&n))
		require.Equal(t, 1, n, "refused requests opened no session")
	})
}
