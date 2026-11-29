//go:build int

package identity

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAccountAndProfile(t *testing.T) {
	e := startEnv(t)

	bearer := func(v resp) reqOpt { return reqOpt{bearer: v.body["accessToken"].(string)} }
	fields := func(t *testing.T, r resp) map[string]any {
		t.Helper()
		require.Equal(t, 400, r.code, r.raw)
		require.Equal(t, "VALIDATION_FAILED", r.errCode())
		return r.body["error"].(map[string]any)["details"].(map[string]any)["fields"].(map[string]any)
	}
	account := func(o reqOpt, body map[string]any) resp { return e.do("PUT", "/v1/me/account", body, o) }
	full := func(username string) map[string]any {
		return map[string]any{"username": username, "password": "matkhau123", "fullName": "Lê Minh"}
	}
	pwLogin := func(u, p string) resp {
		return e.do("POST", "/v1/auth/password/login", map[string]any{"username": u, "password": p}, reqOpt{})
	}
	refresh := func(cookie string) resp { return e.do("POST", "/v1/auth/refresh", nil, reqOpt{cookie: cookie}) }
	changePw := func(o reqOpt, body map[string]any) resp { return e.do("PUT", "/v1/me/password", body, o) }

	t.Run("TestMeFields", func(t *testing.T) {
		e.reset(t)
		v, _ := e.login(t, "+84912340001")
		me := e.do("GET", "/v1/me", nil, bearer(v))
		require.Equal(t, 200, me.code, me.raw)
		require.ElementsMatch(t, []string{"id", "email", "emailVerified", "phone", "phoneVerified", "fullName", "locale", "status",
			"loginEmail", "username", "hasPassword", "dateOfBirth", "gender", "profileComplete"}, keys(me.body))
		for _, k := range []string{"email", "loginEmail", "fullName", "username", "dateOfBirth", "gender"} {
			require.Nil(t, me.body[k], k)
		}
		require.Equal(t, false, me.body["hasPassword"])
		require.Equal(t, false, me.body["profileComplete"])
		require.Equal(t, "+84912340001", me.body["phone"])
	})

	t.Run("TestAccountCompleteOnce", func(t *testing.T) {
		e.reset(t)
		v, _ := e.login(t, "+84912340002")
		body := full("  Minh.Le ")
		body["email"] = " Minh@Example.com "
		body["dateOfBirth"] = "1990-05-01"
		body["gender"] = "male"
		r := account(bearer(v), body)
		require.Equal(t, 200, r.code, r.raw)
		require.Equal(t, "minh.le", r.body["username"])
		require.Equal(t, true, r.body["hasPassword"])
		require.Equal(t, true, r.body["profileComplete"])
		require.Equal(t, "Lê Minh", r.body["fullName"])
		require.Equal(t, "Minh@Example.com", r.body["email"])
		require.Equal(t, false, r.body["emailVerified"])
		require.Nil(t, r.body["loginEmail"], "the profile e-mail is never a sign-in")
		require.Equal(t, "1990-05-01", r.body["dateOfBirth"])
		require.Equal(t, "male", r.body["gender"])
		require.NotContains(t, r.raw, "argon2")
		require.NotContains(t, r.raw, "matkhau123")
		require.Equal(t, "no-store", r.header.Get("Cache-Control"))
		var completed, setAt *time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT profile_completed_at, password_set_at FROM customer WHERE phone = '+84912340002'`).
			Scan(&completed, &setAt))
		require.NotNil(t, completed)
		require.NotNil(t, setAt)
		me := e.do("GET", "/v1/me", nil, bearer(v))
		require.Equal(t, true, me.body["profileComplete"])
		// the password signs in
		require.Equal(t, 200, pwLogin("MINH.LE", "matkhau123").code)
		// once only
		again := account(bearer(v), full("other.name"))
		require.Equal(t, 409, again.code, again.raw)
		require.Equal(t, "ACCOUNT_ALREADY_SET", again.errCode())
		require.Equal(t, "minh.le", e.do("GET", "/v1/me", nil, bearer(v)).body["username"])
		// PATCH does not change profile_completed_at
		require.Equal(t, 200, e.do("PATCH", "/v1/me", map[string]any{"fullName": "Lê Văn Minh"}, bearer(v)).code)
		var completed2 *time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT profile_completed_at FROM customer WHERE phone = '+84912340002'`).Scan(&completed2))
		require.True(t, completed.Equal(*completed2))
	})

	t.Run("TestAccountTaken", func(t *testing.T) {
		e.reset(t)
		a, _ := e.login(t, "+84912340003")
		body := full("Minh.Le")
		body["email"] = "minh@example.com"
		require.Equal(t, 200, account(bearer(a), body).code)
		b, _ := e.login(t, "+84912340004")
		for _, u := range []string{"minh.le", "MINH.LE", "Minh.Le"} {
			r := account(bearer(b), full(u))
			require.Equal(t, 409, r.code, u+": "+r.raw)
			require.Equal(t, "USERNAME_TAKEN", r.errCode())
		}
		// nothing half-written
		var user, hash, name *string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT username::text, password_hash, full_name FROM customer WHERE phone = '+84912340004'`).
			Scan(&user, &hash, &name))
		require.Nil(t, user)
		require.Nil(t, hash)
		require.Nil(t, name)
		// a contact e-mail is not unique: two buyers may give the same one
		body = full("minh.le2")
		body["email"] = "MINH@example.com"
		r := account(bearer(b), body)
		require.Equal(t, 200, r.code, r.raw)
		require.Equal(t, "MINH@example.com", r.body["email"])
	})

	// Final review M1: USERNAME_TAKEN answers are limited per customer (30 per hour), before the lookup.
	t.Run("TestUsernameTakenLimit", func(t *testing.T) {
		e.reset(t)
		a, _ := e.login(t, "+84912340031")
		require.Equal(t, 200, account(bearer(a), full("da.co.ten")).code)
		b, _ := e.login(t, "+84912340032")
		for i := 0; i < UsernameTakenPerCustomer; i++ {
			r := account(bearer(b), full("da.co.ten"))
			require.Equal(t, "USERNAME_TAKEN", r.errCode(), "%d: %s", i, r.raw)
		}
		r := account(bearer(b), full("da.co.ten"))
		require.Equal(t, 429, r.code, r.raw)
		require.Equal(t, "RATE_LIMITED", r.errCode())
		require.NotEmpty(t, r.header.Get("Retry-After"))
		// the lookup is refused before it is made: a free name answers 429 too; another customer is unaffected
		require.Equal(t, 429, account(bearer(b), full("ten.trong")).code)
		c, _ := e.login(t, "+84912340033")
		require.Equal(t, "USERNAME_TAKEN", account(bearer(c), full("da.co.ten")).errCode())
		// the window slides
		e.clk.Add(UsernameTakenWindow + time.Minute)
		b2, _ := e.login(t, "+84912340032")
		require.Equal(t, 200, account(bearer(b2), full("ten.trong")).code)
	})

	// Final review M2: a revoked session's access token cannot edit the account.
	t.Run("TestRevokedSessionCannotEdit", func(t *testing.T) {
		e.reset(t)
		s1, _ := e.login(t, "+84912340034")
		require.Equal(t, 200, account(bearer(s1), full("thu.hoi")).code)
		s2 := pwLogin("thu.hoi", "matkhau123")
		require.Equal(t, 200, s2.code, s2.raw)
		require.Equal(t, 200, e.do("PATCH", "/v1/me", map[string]any{"email": "a@example.com"}, bearer(s1)).code)
		require.Equal(t, 204, changePw(bearer(s2), map[string]any{"currentPassword": "matkhau123", "newPassword": "moi12345"}).code)
		r := e.do("PATCH", "/v1/me", map[string]any{"email": "ke.xau@example.com"}, bearer(s1))
		require.Equal(t, 401, r.code, r.raw)
		require.Equal(t, 401, account(bearer(s1), full("khac.ten")).code)
		var contact *string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT contact_email::text FROM customer WHERE username = 'thu.hoi'`).Scan(&contact))
		require.Equal(t, "a@example.com", *contact)
		require.Equal(t, 200, e.do("PATCH", "/v1/me", map[string]any{"email": "b@example.com"}, bearer(s2)).code, "the current session still edits")
	})

	// A token with no session row (POST /dev/token only) is not a revoked one; real tokens always have a row.
	t.Run("TestSessionRowsBehindRealTokens", func(t *testing.T) {
		e.reset(t)
		real, rc := e.login(t, "+84912340035")
		rr := refresh(rc)
		require.Equal(t, 200, rr.code, rr.raw)
		require.Equal(t, 200, account(bearer(real), full("co.session")).code)
		pw := pwLogin("co.session", "matkhau123")
		for _, v := range []resp{real, rr, pw} {
			claims := parseWithJWKS(t, e.signer.JWKS(), v.body["accessToken"].(string), "dticket-identity", "web")
			sid, _ := claims["sid"].(string)
			require.NotEmpty(t, sid)
			var n int
			require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM session WHERE id::text = $1`, sid).Scan(&n))
			require.Equal(t, 1, n, "every real token's sid has a session row")
		}
		dev := e.do("POST", "/dev/token", map[string]any{}, reqOpt{})
		require.Equal(t, 200, dev.code, dev.raw)
		r := e.do("PATCH", "/v1/me", map[string]any{"email": "dev@example.com"}, bearer(dev))
		require.Equal(t, 200, r.code, r.raw)
	})

	t.Run("TestMissingSessionOnlyForgivenInDev", func(t *testing.T) {
		e.reset(t, func(o *Options) { o.Dev = false })
		var id string
		require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO customer (phone, phone_verified_at) VALUES ('+84912340036', now()) RETURNING id::text`).Scan(&id))
		sid, err := uuid.NewV7()
		require.NoError(t, err)
		tok, err := e.signer.Mint(AccessClaims{Sub: id, Sid: sid.String(), PhoneVerified: true}, e.clk.Now(), AccessTokenTTL)
		require.NoError(t, err)
		r := e.do("PATCH", "/v1/me", map[string]any{"email": "x@example.com"}, reqOpt{bearer: tok})
		require.Equal(t, 401, r.code, r.raw)
		require.Equal(t, 401, e.do("PUT", "/v1/me/account", full("khong.dev"), reqOpt{bearer: tok}).code)
	})

	t.Run("TestAccountValidation", func(t *testing.T) {
		e.reset(t)
		// today in Vietnam: 2027-06-15 01:00 ICT (still 2027-06-14 in UTC); later than the wall clock, so tokens stay valid
		e.clk.Add(time.Date(2027, 6, 14, 18, 0, 0, 0, time.UTC).Sub(e.clk.Now()))
		v, _ := e.login(t, "+84912340005")
		o := bearer(v)
		with := func(k string, val any) map[string]any {
			b := full("valid.user")
			if val == nil {
				delete(b, k)
			} else {
				b[k] = val
			}
			return b
		}
		cases := []struct {
			name, field string
			body        map[string]any
		}{
			{"username too short", "username", with("username", "ab")},
			{"username starts with a digit", "username", with("username", "1abc")},
			{"username with a space", "username", with("username", "minh le")},
			{"username too long", "username", with("username", "a"+strings.Repeat("b", 30))},
			{"username missing", "username", with("username", nil)},
			{"username not a string", "username", with("username", 12)},
			{"password missing", "password", with("password", nil)},
			{"password too short", "password", with("password", "abc123")},
			{"password no digit", "password", with("password", "abcdefgh")},
			{"password no letter", "password", with("password", "12345678")},
			{"password equals phone", "password", with("password", "+84912340005")},
			{"password equals national phone", "password", with("password", "0912340005")},
			{"password equals username", "password", with("password", "VALID.USER")},
			{"password too long", "password", with("password", "a1"+strings.Repeat("x", 71))},
			{"fullName missing", "fullName", with("fullName", nil)},
			{"fullName too short", "fullName", with("fullName", "A")},
			{"email no dot", "email", with("email", "a@b")},
			{"email with space", "email", with("email", "bad email@example.com")},
			{"email non-ascii", "email", with("email", "ä@example.com")},
			{"email two @", "email", with("email", "a@b@example.com")},
			{"dob under 13", "dateOfBirth", with("dateOfBirth", "2014-06-16")},
			{"dob over 120", "dateOfBirth", with("dateOfBirth", "1906-06-14")},
			{"dob in the future", "dateOfBirth", with("dateOfBirth", "2031-01-01")},
			{"dob bad month", "dateOfBirth", with("dateOfBirth", "1990-13-01")},
			{"dob other format", "dateOfBirth", with("dateOfBirth", "01/05/1990")},
			{"dob with time", "dateOfBirth", with("dateOfBirth", "1990-05-01T00:00:00Z")},
			{"gender not in enum", "gender", with("gender", "robot")},
			{"gender capitalised", "gender", with("gender", "Male")},
			{"unknown field", "foo", with("foo", "bar")},
		}
		for _, c := range cases {
			r := account(o, c.body)
			f := fields(t, r)
			require.Contains(t, f, c.field, c.name+": "+r.raw)
		}
		// every issue at once
		f := fields(t, account(o, map[string]any{"username": "1x", "password": "short", "gender": "robot", "dateOfBirth": "x"}))
		require.ElementsMatch(t, []string{"username", "password", "fullName", "gender", "dateOfBirth"}, keys(f))
		var user *string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT username::text FROM customer WHERE phone = '+84912340005'`).Scan(&user))
		require.Nil(t, user)
		// the age bounds themselves are accepted (13 today, 120 today)
		b := with("dateOfBirth", "2014-06-15")
		b["gender"] = "undisclosed"
		r := account(o, b)
		require.Equal(t, 200, r.code, r.raw)
		w, _ := e.login(t, "+84912340006")
		b = full("old.timer")
		b["dateOfBirth"] = "1907-06-15"
		require.Equal(t, 200, account(bearer(w), b).code)
	})

	// Review Focus 3: two tabs of one buyer → one 200, the other ACCOUNT_ALREADY_SET; two buyers racing for
	// one username → one 200, the other USERNAME_TAKEN; nothing half-written.
	t.Run("TestAccountRaces", func(t *testing.T) {
		e.reset(t)
		race := func(reqs ...func() resp) []resp {
			out := make([]resp, len(reqs))
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i, f := range reqs {
				wg.Add(1)
				go func() { defer wg.Done(); <-start; out[i] = f() }()
			}
			close(start)
			wg.Wait()
			return out
		}
		codes := func(rs []resp) []string {
			var c []string
			for _, r := range rs {
				c = append(c, strconv.Itoa(r.code)+" "+r.errCode())
			}
			return c
		}
		for i := 0; i < 3; i++ {
			phone := "+8491234010" + strconv.Itoa(i)
			v, _ := e.login(t, phone)
			o := bearer(v)
			rs := race(func() resp { return account(o, full("tab.one"+strconv.Itoa(i))) },
				func() resp { return account(o, full("tab.two"+strconv.Itoa(i))) })
			require.ElementsMatch(t, []string{"200 ", "409 ACCOUNT_ALREADY_SET"}, codes(rs))
			var user, hash string
			require.NoError(t, e.pool.QueryRow(bg, `SELECT username::text, password_hash FROM customer WHERE phone = $1`, phone).Scan(&user, &hash))
			winner := rs[0]
			if rs[0].code != 200 {
				winner = rs[1]
			}
			require.Equal(t, winner.body["username"], user)
		}
		for i := 0; i < 3; i++ {
			a, _ := e.login(t, "+8491234020"+strconv.Itoa(i))
			b, _ := e.login(t, "+8491234030"+strconv.Itoa(i))
			name := "same.name" + strconv.Itoa(i)
			rs := race(func() resp { return account(bearer(a), full(name)) },
				func() resp { return account(bearer(b), full("Same.Name"+strconv.Itoa(i))) })
			require.ElementsMatch(t, []string{"200 ", "409 USERNAME_TAKEN"}, codes(rs))
			var n, half int
			require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FILTER (WHERE username IS NOT NULL),
				count(*) FILTER (WHERE username IS NULL AND (password_hash IS NOT NULL OR full_name IS NOT NULL OR profile_completed_at IS NOT NULL))
				FROM customer WHERE phone IN ($1, $2)`, "+8491234020"+strconv.Itoa(i), "+8491234030"+strconv.Itoa(i)).Scan(&n, &half))
			require.Equal(t, 1, n)
			require.Zero(t, half)
		}
	})

	t.Run("TestPatchEmailIfUnset", func(t *testing.T) {
		e.reset(t)
		v, _ := e.login(t, "+84912340017")
		o := bearer(v)
		r := e.do("PATCH", "/v1/me", map[string]any{"emailIfUnset": "First@Example.com"}, o)
		require.Equal(t, 200, r.code, r.raw)
		require.Equal(t, "First@Example.com", r.body["email"], "set while there is none")
		// an existing contact e-mail stays, and the answer is still the profile
		r = e.do("PATCH", "/v1/me", map[string]any{"emailIfUnset": "second@example.com"}, o)
		require.Equal(t, 200, r.code, r.raw)
		require.Equal(t, "First@Example.com", r.body["email"])
		var contact *string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT contact_email::text FROM customer WHERE phone = '+84912340017'`).Scan(&contact))
		require.Equal(t, "First@Example.com", *contact)
		// a login e-mail alone does not count as set: the typed contact e-mail is stored
		lg, _ := e.login(t, "ifunset@example.com")
		r = e.do("PATCH", "/v1/me", map[string]any{"emailIfUnset": "tickets@example.com"}, bearer(lg))
		require.Equal(t, 200, r.code, r.raw)
		require.Equal(t, "tickets@example.com", r.body["email"])
		require.Equal(t, "ifunset@example.com", r.body["loginEmail"])
		// both fields, or a bad / null value → 400
		for _, b := range []map[string]any{
			{"email": "a@example.com", "emailIfUnset": "b@example.com"},
			{"email": nil, "emailIfUnset": "b@example.com"},
			{"emailIfUnset": "nope"}, {"emailIfUnset": nil}, {"emailIfUnset": 5},
		} {
			r = e.do("PATCH", "/v1/me", b, o)
			require.Equal(t, 400, r.code, b)
			require.Contains(t, fields(t, r), "emailIfUnset", b)
		}
		require.Equal(t, "First@Example.com", e.do("GET", "/v1/me", nil, o).body["email"])
	})

	t.Run("TestPatchProfile", func(t *testing.T) {
		e.reset(t)
		v, _ := e.login(t, "+84912340007")
		o := bearer(v)
		r := e.do("PATCH", "/v1/me", map[string]any{"email": "an@example.com", "dateOfBirth": "1995-02-28", "gender": "female"}, o)
		require.Equal(t, 200, r.code, r.raw)
		require.Equal(t, "an@example.com", r.body["email"])
		require.Equal(t, "1995-02-28", r.body["dateOfBirth"])
		require.Equal(t, "female", r.body["gender"])
		require.Nil(t, r.body["fullName"], "untouched")
		// clears
		r = e.do("PATCH", "/v1/me", map[string]any{"email": "", "dateOfBirth": nil, "gender": nil}, o)
		require.Equal(t, 200, r.code, r.raw)
		require.Nil(t, r.body["email"])
		require.Nil(t, r.body["dateOfBirth"])
		require.Nil(t, r.body["gender"])
		r = e.do("PATCH", "/v1/me", map[string]any{"email": "an2@example.com"}, o)
		require.Equal(t, 200, r.code)
		r = e.do("PATCH", "/v1/me", map[string]any{"email": nil}, o)
		require.Nil(t, r.body["email"])
		var login, contact *string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT email::text, contact_email::text FROM customer WHERE phone = '+84912340007'`).Scan(&login, &contact))
		require.Nil(t, login, "PATCH never writes the login e-mail")
		require.Nil(t, contact)
		// refused
		for _, c := range []struct {
			field string
			body  map[string]any
		}{
			{"username", map[string]any{"username": "an.nguyen"}},
			{"password", map[string]any{"password": "matkhau123"}},
			{"phone", map[string]any{"phone": "+84900000000"}},
			{"fullName", map[string]any{"fullName": nil}},
			{"fullName", map[string]any{}},
			{"email", map[string]any{"email": "nope"}},
			{"email", map[string]any{"email": 5}},
			{"dateOfBirth", map[string]any{"dateOfBirth": "2024-01-01"}},
			{"gender", map[string]any{"gender": "x"}},
		} {
			require.Contains(t, fields(t, e.do("PATCH", "/v1/me", c.body, o)), c.field, c.body)
		}
		// another customer's contact or login e-mail is no conflict
		w, _ := e.login(t, "+84912340008")
		require.Equal(t, 200, e.do("PATCH", "/v1/me", map[string]any{"email": "shared@example.com"}, bearer(w)).code)
		require.Equal(t, 200, e.do("PATCH", "/v1/me", map[string]any{"email": "Shared@Example.com"}, o).code)
		lg, _ := e.login(t, "login@example.com")
		require.Equal(t, 200, e.do("PATCH", "/v1/me", map[string]any{"email": "login@example.com"}, o).code)

		// an e-mail-OTP account: the login e-mail shows (verified) until a contact e-mail is given
		me := e.do("GET", "/v1/me", nil, bearer(lg))
		require.Equal(t, "login@example.com", me.body["email"])
		require.Equal(t, true, me.body["emailVerified"])
		require.Equal(t, "login@example.com", me.body["loginEmail"])
		r = e.do("PATCH", "/v1/me", map[string]any{"email": "LOGIN@example.com"}, bearer(lg))
		require.Equal(t, "LOGIN@example.com", r.body["email"])
		require.Equal(t, true, r.body["emailVerified"], "the same address as the verified login e-mail")
		r = e.do("PATCH", "/v1/me", map[string]any{"email": "khac@example.com"}, bearer(lg))
		require.Equal(t, "khac@example.com", r.body["email"])
		require.Equal(t, false, r.body["emailVerified"])
		require.Equal(t, "login@example.com", r.body["loginEmail"])
		r = e.do("PATCH", "/v1/me", map[string]any{"email": nil}, bearer(lg))
		require.Equal(t, "login@example.com", r.body["email"], "cleared: back to the login e-mail")
		require.Equal(t, true, r.body["emailVerified"])
		// the login e-mail cannot be cleared through the profile
		require.Equal(t, "login@example.com", r.body["loginEmail"])
	})

	// Review round 1 (critical): an e-mail-OTP account that completes its account and types a victim's
	// e-mail into its profile must not receive the victim's later e-mail-OTP sign-in.
	t.Run("TestProfileEmailIsNeverASignIn", func(t *testing.T) {
		e.reset(t)
		att, _ := e.login(t, "attacker@example.com")
		attID := att.body["customer"].(map[string]any)["id"]
		require.Equal(t, 200, account(bearer(att), full("ke.xau")).code)
		require.Equal(t, 200, e.do("PATCH", "/v1/me", map[string]any{"email": "victim@example.com"}, bearer(att)).code)

		v, _ := e.login(t, "victim@example.com")
		require.Equal(t, true, v.body["isNewCustomer"], "the victim gets their own account")
		require.NotEqual(t, attID, v.body["customer"].(map[string]any)["id"])
		me := e.do("GET", "/v1/me", nil, bearer(v))
		require.Equal(t, "victim@example.com", me.body["email"])
		require.Equal(t, "victim@example.com", me.body["loginEmail"])
		require.Equal(t, true, me.body["emailVerified"])
		require.Nil(t, me.body["username"])

		var login, contact string
		var verified bool
		require.NoError(t, e.pool.QueryRow(bg, `SELECT email::text, contact_email::text, email_verified_at IS NOT NULL FROM customer WHERE id = $1`,
			attID).Scan(&login, &contact, &verified))
		require.Equal(t, "attacker@example.com", login)
		require.Equal(t, "victim@example.com", contact, "untouched")
		require.True(t, verified)
		am := e.do("GET", "/v1/me", nil, bearer(att))
		require.Equal(t, "victim@example.com", am.body["email"])
		require.Equal(t, false, am.body["emailVerified"])
	})

	// Review round 2: a row that already holds an unverified login e-mail (written before contact_email existed)
	// is never adopted by an e-mail OTP sign-in: the address leaves it and the verifier gets their own account.
	t.Run("TestOtpNeverAdoptsUnverifiedEmail", func(t *testing.T) {
		e.reset(t)
		var att string
		require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO customer (phone, phone_verified_at, email, username, full_name)
			VALUES ('+84912340020', now(), 'victim2@example.com', 'ke.xau2', 'Kẻ Xấu') RETURNING id::text`).Scan(&att))
		v, _ := e.login(t, "Victim2@Example.com")
		require.Equal(t, true, v.body["isNewCustomer"])
		require.NotEqual(t, att, v.body["customer"].(map[string]any)["id"])
		me := e.do("GET", "/v1/me", nil, bearer(v))
		require.Equal(t, "victim2@example.com", me.body["loginEmail"])
		require.Equal(t, true, me.body["emailVerified"])
		var login, contact *string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT email::text, contact_email::text FROM customer WHERE id = $1`, att).Scan(&login, &contact))
		require.Nil(t, login, "freed from the unverified holder")
		require.Equal(t, "victim2@example.com", *contact, "kept as its contact e-mail")
		// a row whose only identifier is that unverified e-mail is its first real owner's: adopted, and verified
		var only string
		require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO customer (email) VALUES ('only2@example.com') RETURNING id::text`).Scan(&only))
		o, _ := e.login(t, "only2@example.com")
		require.Equal(t, only, o.body["customer"].(map[string]any)["id"])
		require.Equal(t, true, e.do("GET", "/v1/me", nil, bearer(o)).body["emailVerified"])
	})

	t.Run("TestPasswordChange", func(t *testing.T) {
		e.reset(t)
		const phone = "+84912340010"
		s1, c1 := e.login(t, phone) // OTP session
		require.Equal(t, 200, account(bearer(s1), full("doi.mk")).code)
		e.clk.Add(PasswordResetWindow + time.Minute)
		// the OTP session is now too old, also after a refresh (the window counts from the family's first session)
		r1 := refresh(c1)
		require.Equal(t, 200, r1.code, r1.raw)
		c1 = rtCookie(t, r1).Value
		f := fields(t, changePw(bearer(r1), map[string]any{"newPassword": "moi12345"}))
		require.Contains(t, f, "currentPassword")

		s2 := pwLogin("doi.mk", "matkhau123")
		require.Equal(t, 200, s2.code, s2.raw)
		c2 := rtCookie(t, s2).Value
		s3 := pwLogin("doi.mk", "matkhau123")
		c3 := rtCookie(t, s3).Value

		// policy and shape
		require.Contains(t, fields(t, changePw(bearer(s2), map[string]any{"currentPassword": "matkhau123", "newPassword": "short1"})), "newPassword")
		require.Contains(t, fields(t, changePw(bearer(s2), map[string]any{"currentPassword": "matkhau123", "newPassword": "DOI.MK"})), "newPassword")
		require.Contains(t, fields(t, changePw(bearer(s2), map[string]any{"currentPassword": "matkhau123"})), "newPassword")
		require.Contains(t, fields(t, changePw(bearer(s2), map[string]any{"newPassword": "moi12345", "x": 1})), "x")

		// with the current password
		r := changePw(bearer(s2), map[string]any{"currentPassword": "matkhau123", "newPassword": "moi12345"})
		require.Equal(t, 204, r.code, r.raw)
		require.Equal(t, 401, refresh(c1).code, "other session revoked")
		require.Equal(t, 401, refresh(c3).code, "other session revoked")
		r2 := refresh(c2)
		require.Equal(t, 200, r2.code, "current session kept: "+r2.raw)
		c2 = rtCookie(t, r2).Value
		var reasons []string
		rows, err := e.pool.Query(bg, `SELECT DISTINCT revoke_reason FROM session WHERE revoke_reason IS NOT NULL`)
		require.NoError(t, err)
		for rows.Next() {
			var s string
			require.NoError(t, rows.Scan(&s))
			reasons = append(reasons, s)
		}
		require.Equal(t, []string{"logout_all"}, reasons)
		require.Equal(t, 401, pwLogin("doi.mk", "matkhau123").code)
		require.Equal(t, 200, pwLogin("doi.mk", "moi12345").code)
		// a revoked session's access token cannot change the password
		r = changePw(bearer(s3), map[string]any{"currentPassword": "moi12345", "newPassword": "khac12345"})
		require.Equal(t, 401, r.code, r.raw)
		require.Contains(t, e.logs.String(), `"password changed"`)
		require.NotContains(t, e.logs.String(), "moi12345")

		// wrong current: 400 on currentPassword, then the per-username limiter
		for i := 0; i < PasswordFailsPerUser; i++ {
			r := changePw(bearer(r2), map[string]any{"currentPassword": "sai12345", "newPassword": "khac12345"})
			require.Contains(t, fields(t, r), "currentPassword", i)
		}
		r = changePw(bearer(r2), map[string]any{"currentPassword": "moi12345", "newPassword": "khac12345"})
		require.Equal(t, 429, r.code, r.raw)
		require.Equal(t, "RATE_LIMITED", r.errCode())
		require.NotEmpty(t, r.header.Get("Retry-After"))
		require.Equal(t, 429, pwLogin("doi.mk", "moi12345").code, "the same per-username limiter")
		e.clk.Add(PasswordFailWindow + time.Second)

		// "Quên mật khẩu": an OTP sign-in sets a new password without the current one, within the window
		s4, c4 := e.login(t, phone)
		e.clk.Add(PasswordResetWindow - time.Minute)
		r = changePw(bearer(s4), map[string]any{"newPassword": "quen12345"})
		require.Equal(t, 204, r.code, r.raw)
		require.Equal(t, 401, refresh(c2).code, "the password session is revoked")
		require.Equal(t, 200, refresh(c4).code, "the OTP session stays")
		require.Equal(t, 200, pwLogin("doi.mk", "quen12345").code)
		// one reset per OTP sign-in: the same family (still inside the window) needs the current password now
		require.Contains(t, fields(t, changePw(bearer(s4), map[string]any{"newPassword": "lai12345"})), "currentPassword")
		require.Equal(t, 200, pwLogin("doi.mk", "quen12345").code, "unchanged")

		// a later OTP session, past the window: the current password is required again
		e.clk.Add(2 * time.Minute)
		s5, _ := e.login(t, phone)
		e.clk.Add(PasswordResetWindow + time.Second)
		require.Contains(t, fields(t, changePw(bearer(s5), map[string]any{"newPassword": "lan12345"})), "currentPassword")
		require.Equal(t, 204, changePw(bearer(s5), map[string]any{"currentPassword": "quen12345", "newPassword": "lan12345"}).code)
	})

	t.Run("TestPasswordFirstSet", func(t *testing.T) {
		e.reset(t)
		v, c := e.login(t, "+84912340011")
		e.clk.Add(PasswordResetWindow + time.Minute) // no password yet: no current needed, whatever the session
		r := changePw(bearer(v), map[string]any{"newPassword": "dau12345"})
		require.Equal(t, 204, r.code, r.raw)
		me := e.do("GET", "/v1/me", nil, bearer(v))
		require.Equal(t, true, me.body["hasPassword"])
		require.Equal(t, false, me.body["profileComplete"], "no username yet")
		require.Equal(t, 200, refresh(c).code)
		// dev tokens carry a sid without a session row: refused
		dt := e.do("POST", "/dev/token", map[string]any{"customerId": me.body["id"]}, reqOpt{})
		require.Equal(t, 200, dt.code, dt.raw)
		r = changePw(reqOpt{bearer: dt.body["accessToken"].(string)}, map[string]any{"currentPassword": "dau12345", "newPassword": "hai12345"})
		require.Equal(t, 401, r.code, r.raw)
	})
}
