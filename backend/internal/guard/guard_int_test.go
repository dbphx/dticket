//go:build int

package guard

// §7.9 steps 2–4 (W13): token, verify, revocation; plus OFF pass-through and the Redis-down fallbacks
// (port of test/guard.int.test.ts), and the Middleware.

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
)

func noCache() *Tuning {
	t := DefaultTuning()
	t.StateCache, t.PgStateCache, t.RevocationCache, t.PgRevocationRefresh = 0, 0, 0, 0
	t.RedisTimeout = 300 * time.Millisecond
	return &t
}

func (e *env) guardOf(over func(d *Deps)) *Guard {
	d := Deps{Redis: e.rdb, Pool: e.pool, JwksURL: e.issuer.jwksURL, ApiTaskCount: 1, Tuning: noCache()}
	if over != nil {
		over(&d)
	}
	if d.Directory == nil {
		d.Directory = e.dirWith(d.Pool, d.Redis)
	}
	return New(d)
}

// req: POST /v1/me/orders?x=1 with the token in the header (via "header") or the dt_wr cookie ("cookie").
func req(token, via string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/me/orders?x=1", nil)
	if token != "" && via == "header" {
		r.Header.Set("X-Admission-Token", token)
	}
	if token != "" && via == "cookie" {
		r.AddCookie(&http.Cookie{Name: "dt_wr", Value: token})
	}
	return r
}

func revokeInPg(t *testing.T, e *env, sid, cid string) {
	t.Helper()
	_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_revocation (session_id, customer_id, reason, by_staff) VALUES ($1, $2, 'bot', $3)`,
		sid, cid, uuid.NewString())
	require.NoError(t, err)
}

func TestGuard(t *testing.T) {
	e := startEnv(t)
	run := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) { e.reset(t); f(t) })
	}
	now := func() int64 { return time.Now().Unix() }

	// ---------- W13: missing / expired / wrong sub / old ep / revoked ----------
	run("→ ADMISSION_REQUIRED / EXPIRED / INVALID / INVALID / INVALID", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{epoch: i64(7)})
		g := e.guardOf(nil)
		ok := e.admit(t, admitOpts{sessionID: sid})

		missing := rejects(t, g.Check(bg, req("", ""), ok.cid), core.ErrAdmissionRequired)
		require.Equal(t, map[string]any{"queueUrl": "/waiting?return=%2Fv1%2Fme%2Forders%3Fx%3D1"}, missing.Details)

		n := now()
		expired := e.issuer.sign(t, claims{Sub: ok.cid, Ep: 7, Jti: ok.jti, Iat: i64(n - 1000), Nbf: i64(n - 1000), Exp: i64(n - 10)})
		rejects(t, g.Check(bg, req(expired, "header"), ok.cid), core.ErrAdmissionExpired)

		rejects(t, g.Check(bg, req(ok.token, "header"), uuid.NewString()), core.ErrAdmissionInvalid)

		oldEp := e.issuer.sign(t, claims{Sub: ok.cid, Ep: 6, Jti: ok.jti})
		rejects(t, g.Check(bg, req(oldEp, "header"), ok.cid), core.ErrAdmissionInvalid)

		byJti := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, e.rdb.Set(bg, k.RvJti(byJti.jti), "1", time.Minute).Err())
		rejects(t, g.Check(bg, req(byJti.token, "header"), byJti.cid), core.ErrAdmissionInvalid)

		byCid := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, e.rdb.Set(bg, k.RvCid(byCid.cid), "1", time.Minute).Err())
		rejects(t, g.Check(bg, req(byCid.token, "header"), byCid.cid), core.ErrAdmissionInvalid)

		// and the valid one passes, from the header or the dt_wr cookie
		require.NoError(t, g.Check(bg, req(ok.token, "header"), ok.cid))
		viaCookie := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, g.Check(bg, req(viaCookie.token, "cookie"), viaCookie.cid))
	})
	run("bad signature, unknown kid, wrong iss / aud, nbf in the future → ADMISSION_INVALID", func(t *testing.T) {
		e.seedLive(t, liveOpts{})
		g := e.guardOf(nil)
		cid := uuid.NewString()
		n := now()
		bad := []string{
			e.issuer.sign(t, claims{Sub: cid, Ep: 7}, signOpts{rogue: true}),
			e.issuer.sign(t, claims{Sub: cid, Ep: 7}, signOpts{rogue: true, kid: "nope"}),
			e.issuer.sign(t, claims{Sub: cid, Ep: 7, Iss: "someone-else"}),
			e.issuer.sign(t, claims{Sub: cid, Ep: 7, Aud: "dticket"}),
			e.issuer.sign(t, claims{Sub: cid, Ep: 7, Nbf: i64(n + 60)}),
			"not.a.jwt",
		}
		for _, tok := range bad {
			rejects(t, g.Check(bg, req(tok, "header"), cid), core.ErrAdmissionInvalid)
		}
	})
	run("exp / nbf have a 5 s leeway", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		g := e.guardOf(nil)
		a := e.admit(t, admitOpts{sessionID: sid})
		n := now()
		require.NoError(t, g.Check(bg, req(e.issuer.sign(t, claims{Sub: a.cid, Ep: 7, Jti: a.jti, Nbf: i64(n + 3), Exp: i64(n + 900)}), "header"), a.cid))
		b := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, g.Check(bg, req(e.issuer.sign(t, claims{Sub: b.cid, Ep: 7, Jti: b.jti, Iat: i64(n - 900), Nbf: i64(n - 900), Exp: i64(n - 2)}), "header"), b.cid))
	})
	run("the header wins over the cookie", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		g := e.guardOf(nil)
		a := e.admit(t, admitOpts{sessionID: sid})
		r := req(a.token, "header")
		r.AddCookie(&http.Cookie{Name: "dt_wr", Value: "garbage"})
		require.NoError(t, g.Check(bg, r, a.cid))
		r = req("garbage", "header")
		r.AddCookie(&http.Cookie{Name: "dt_wr", Value: a.token})
		rejects(t, g.Check(bg, r, a.cid), core.ErrAdmissionInvalid)
	})
	run("a stale admission whose entry moved on to another jti → ADMISSION_INVALID (not a budget error)", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		g := e.guardOf(nil)
		a := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, e.rdb.HSet(bg, k.Entry(a.cid), "jti", uuid.NewString(), "holdsUsed", "0").Err())
		rejects(t, g.Check(bg, req(a.token, "header"), a.cid), core.ErrAdmissionInvalid)
	})

	// ---------- state OFF ----------
	run("state OFF: guard passes without a token and without touching valve 2", func(t *testing.T) {
		e.seedLive(t, liveOpts{state: "OFF"})
		g := e.guardOf(nil)
		for i := 0; i < 5; i++ {
			require.NoError(t, g.Check(bg, req("", ""), uuid.NewString()))
		}
		require.Equal(t, int64(0), e.rdb.Exists(bg, k.Bucket2).Val())
		keys, err := e.rdb.Keys(bg, k.Prefix+"stats:*").Result()
		require.NoError(t, err)
		require.Empty(t, keys)
	})
	run("state OFF: no Redis cfg and no live PG session → passes", func(t *testing.T) {
		require.NoError(t, e.guardOf(nil).Check(bg, req("", ""), uuid.NewString()))
	})

	// ---------- W13: Redis down ----------
	run("Redis down: state from PG still gates; valid token passes; PG revocation list still blocks", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{epoch: i64(7)})
		ok := e.admit(t, admitOpts{sessionID: sid})
		byCid := e.admit(t, admitOpts{sessionID: sid})
		byJti := e.admit(t, admitOpts{sessionID: sid})
		revokeInPg(t, e, sid, byCid.cid)
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_admission SET revoked_at = now() WHERE jti = $1`, byJti.jti)
		require.NoError(t, err)

		g := e.guardOf(func(d *Deps) { d.Redis = deadRedis(t) })
		rejects(t, g.Check(bg, req("", ""), ok.cid), core.ErrAdmissionRequired)
		require.NoError(t, g.Check(bg, req(ok.token, "header"), ok.cid))
		rejects(t, g.Check(bg, req(byCid.token, "header"), byCid.cid), core.ErrAdmissionInvalid)
		rejects(t, g.Check(bg, req(byJti.token, "header"), byJti.cid), core.ErrAdmissionInvalid)
		// ep is checked against the PG session's epoch
		oldEp := e.issuer.sign(t, claims{Sub: ok.cid, Ep: 6, Jti: ok.jti})
		rejects(t, g.Check(bg, req(oldEp, "header"), ok.cid), core.ErrAdmissionInvalid)
	})
	run("Redis lost mid-sale: last known state keeps gating, admitted buyers continue on the in-process valve", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{epoch: i64(7), holdBudget: intp(6)})
		a := e.admit(t, admitOpts{sessionID: sid})
		rdb := e.killableRedis(t)
		g := e.guardOf(func(d *Deps) { d.Redis = rdb })
		require.NoError(t, g.Check(bg, req(a.token, "header"), a.cid))
		require.NoError(t, rdb.Close())
		rejects(t, g.Check(bg, req("", ""), uuid.NewString()), core.ErrAdmissionRequired)
		b := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, g.Check(bg, req(b.token, "header"), b.cid))
		// the 3 s spacing still applies in process
		rejects(t, g.Check(bg, req(b.token, "header"), b.cid), core.ErrHoldBudgetExceeded)
	})
	run("Redis down: the in-memory revocation set refreshes from PG every 30 s", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{epoch: i64(7), noRedisCfg: true})
		a := e.admit(t, admitOpts{sessionID: sid})
		var mu sync.Mutex
		clk := time.Now()
		tun := noCache()
		tun.PgRevocationRefresh = 30 * time.Second
		g := e.guardOf(func(d *Deps) {
			d.Redis = deadRedis(t)
			d.Now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clk }
			d.Tuning = tun
		})
		advance := func(d time.Duration) { mu.Lock(); clk = clk.Add(d); mu.Unlock() }
		require.NoError(t, g.Check(bg, req(a.token, "header"), a.cid))
		revokeInPg(t, e, sid, a.cid)
		advance(3_100 * time.Millisecond) // past the 3 s hold spacing, still inside the 30 s revocation refresh
		require.NoError(t, g.Check(bg, req(a.token, "header"), a.cid))
		advance(30 * time.Second)
		rejects(t, g.Check(bg, req(a.token, "header"), a.cid), core.ErrAdmissionInvalid)
	})

	// ---------- fix 1: revocation while Redis cannot be trusted (data loss / recovery) ----------
	run("FLUSHALL, revocation only in PG → the revoked token is ADMISSION_INVALID; an innocent one still passes", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{epoch: i64(7)})
		bot := e.admit(t, admitOpts{sessionID: sid})
		ok := e.admit(t, admitOpts{sessionID: sid})
		revokeInPg(t, e, sid, bot.cid)
		require.NoError(t, e.rdb.FlushAll(bg).Err()) // Redis is up but empty: no cfg, no boot, no rv:/rvc:, no e:{cid}
		g := e.guardOf(nil)
		rejects(t, g.Check(bg, req(bot.token, "header"), bot.cid), core.ErrAdmissionInvalid)
		require.NoError(t, g.Check(bg, req(ok.token, "header"), ok.cid)) // e:{cid} missing → in-process budget, Redis bucket
	})
	run("cfg RECOVERING (boot present): PG revocation still blocks although rv:/rvc: are not restored yet", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{state: "RECOVERING"})
		bot := e.admit(t, admitOpts{sessionID: sid})
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_admission SET revoked_at = now() WHERE jti = $1`, bot.jti)
		require.NoError(t, err)
		rejects(t, e.guardOf(nil).Check(bg, req(bot.token, "header"), bot.cid), core.ErrAdmissionInvalid)
	})
	run("cfg ACTIVE but boot missing (cfg rewritten before recovery finished): PG revocation still blocks", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		bot := e.admit(t, admitOpts{sessionID: sid})
		revokeInPg(t, e, sid, bot.cid)
		require.NoError(t, e.rdb.Del(bg, k.Boot).Err())
		rejects(t, e.guardOf(nil).Check(bg, req(bot.token, "header"), bot.cid), core.ErrAdmissionInvalid)
	})
	run("healthy Redis (boot present, not RECOVERING) trusts rv:/rvc: alone", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		revokeInPg(t, e, sid, a.cid) // PG-only revocation: Redis is authoritative here (admin writes both)
		require.NoError(t, e.guardOf(nil).Check(bg, req(a.token, "header"), a.cid))
	})

	// ---------- fix 2: half-restored entries ----------
	run("RECOVERING: empty entry jti → passes on the in-process budget; another non-empty jti → 503 INVENTORY_BUSY", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{state: "RECOVERING"})
		g := e.guardOf(nil)
		half := e.admit(t, admitOpts{sessionID: sid, entry: map[string]string{"jti": ""}})
		require.NoError(t, g.Check(bg, req(half.token, "header"), half.cid))
		moved := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, e.rdb.HSet(bg, k.Entry(moved.cid), "jti", uuid.NewString()).Err())
		rejects(t, g.Check(bg, req(moved.token, "header"), moved.cid), core.ErrInventoryBusy)
	})
	run("holdBudget from cfg reaches the Lua through the resolved state", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{holdBudget: intp(1)})
		a := e.admit(t, admitOpts{sessionID: sid, holdsUsed: 1})
		rejects(t, e.guardOf(nil).Check(bg, req(a.token, "header"), a.cid), core.ErrHoldBudgetExceeded)
	})

	// ---------- fix 3: JWKS last good ----------
	run("JWKS server down after the first fetch, cache expired → valid token passes, forged one is INVALID", func(t *testing.T) {
		is := startIssuer(t)
		sid := e.seedLive(t, liveOpts{})
		tun := noCache()
		tun.JwksCacheMaxAge = 50 * time.Millisecond
		g := e.guardOf(func(d *Deps) { d.JwksURL = is.jwksURL; d.Tuning = tun })
		first := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, g.Check(bg, req(is.sign(t, claims{Sub: first.cid, Ep: 7, Jti: first.jti}), "header"), first.cid))
		is.srv.Close()
		time.Sleep(120 * time.Millisecond) // past MaxAge: the set must be refetched, and that fails
		a := e.admit(t, admitOpts{sessionID: sid})
		t0 := time.Now()
		require.NoError(t, g.Check(bg, req(is.sign(t, claims{Sub: a.cid, Ep: 7, Jti: a.jti}), "header"), a.cid))
		b := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, g.Check(bg, req(is.sign(t, claims{Sub: b.cid, Ep: 7, Jti: b.jti}), "header"), b.cid))
		require.Less(t, time.Since(t0), 2*time.Second)
		forged := is.sign(t, claims{Sub: b.cid, Ep: 7, Jti: b.jti}, signOpts{rogue: true})
		rejects(t, g.Check(bg, req(forged, "header"), b.cid), core.ErrAdmissionInvalid)
	})
	run("no JWKS ever fetched and the fetch fails → 503 INVENTORY_BUSY, not INVALID", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		g := e.guardOf(func(d *Deps) { d.JwksURL = "http://127.0.0.1:1/wr/v1/.well-known/jwks.json" })
		rejects(t, g.Check(bg, req(a.token, "header"), a.cid), core.ErrInventoryBusy)
	})
	run("alg:none and HS256 signed with the public key bytes → ADMISSION_INVALID", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		g := e.guardOf(nil)
		require.NoError(t, g.Check(bg, req(a.token, "header"), a.cid)) // JWKS fetched
		n := now()
		cl := jwt.MapClaims{"iss": "dticket-wr", "aud": "dticket-api", "sub": a.cid, "jti": a.jti, "ep": 7, "qid": "main", "seq": 1,
			"iat": n, "nbf": n, "exp": n + 900}
		b64 := func(o any) string { b, _ := json.Marshal(o); return base64.RawURLEncoding.EncodeToString(b) }
		none := b64(map[string]string{"alg": "none", "typ": "JWT"}) + "." + b64(cl) + "."
		rejects(t, g.Check(bg, req(none, "header"), a.cid), core.ErrAdmissionInvalid)
		hs := jwt.NewWithClaims(jwt.SigningMethodHS256, cl)
		hs.Header["kid"] = "wra-1"
		hsTok, err := hs.SignedString([]byte(e.issuer.pub))
		require.NoError(t, err)
		rejects(t, g.Check(bg, req(hsTok, "header"), a.cid), core.ErrAdmissionInvalid)
		jwk, _ := json.Marshal(map[string]string{"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(e.issuer.pub),
			"kid": "wra-1", "alg": "EdDSA", "use": "sig"})
		hsJSON, err := hs.SignedString(jwk)
		require.NoError(t, err)
		rejects(t, g.Check(bg, req(hsJSON, "header"), a.cid), core.ErrAdmissionInvalid)
	})

	// ---------- Middleware ----------
	run("Middleware: a WrError is answered (status, Retry-After, body); a pass reaches the handler", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		g := e.guardOf(nil)
		reached := 0
		h := Middleware(g, func(*http.Request) string { return a.cid })(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reached++
			w.WriteHeader(http.StatusCreated)
		}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req("", ""))
		require.Equal(t, 403, w.Code)
		var body map[string]map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		require.Equal(t, "ADMISSION_REQUIRED", body["error"]["code"])
		require.Equal(t, 0, reached)

		w = httptest.NewRecorder()
		h.ServeHTTP(w, req(a.token, "header"))
		require.Equal(t, 201, w.Code)
		require.Equal(t, 1, reached)

		w = httptest.NewRecorder()
		h.ServeHTTP(w, req(a.token, "header")) // 3 s spacing
		require.Equal(t, 429, w.Code)
		require.Equal(t, "3", w.Header().Get("Retry-After"))
		require.Equal(t, 1, reached)
	})
}

// ---------- M3: token errors never pin the verifier to a stale JWKS ----------

type rotKey struct {
	kid  string
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
}

type rotatingIssuer struct {
	srv  *httptest.Server
	url  string
	mu   sync.Mutex
	keys []rotKey
	down bool
}

func newRotatingIssuer(t *testing.T) *rotatingIssuer {
	t.Helper()
	ri := &rotatingIssuer{}
	ri.rotate(t, "wra-1")
	ri.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ri.mu.Lock()
		defer ri.mu.Unlock()
		if ri.down {
			w.WriteHeader(500)
			_, _ = w.Write([]byte("down"))
			return
		}
		var ks []map[string]string
		for _, k := range ri.keys {
			ks = append(ks, map[string]string{"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(k.pub),
				"kid": k.kid, "alg": "EdDSA", "use": "sig"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": ks})
	}))
	t.Cleanup(ri.srv.Close)
	ri.url = ri.srv.URL + "/jwks"
	return ri
}

func (ri *rotatingIssuer) rotate(t *testing.T, kid string) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	ri.mu.Lock()
	ri.keys = append(ri.keys, rotKey{kid: kid, priv: priv, pub: pub})
	ri.mu.Unlock()
}

func (ri *rotatingIssuer) setDown(d bool) { ri.mu.Lock(); ri.down = d; ri.mu.Unlock() }

func (ri *rotatingIssuer) sign(t *testing.T, kid string, header map[string]any) string {
	t.Helper()
	ri.mu.Lock()
	var key ed25519.PrivateKey
	for _, k := range ri.keys {
		if k.kid == kid {
			key = k.priv
		}
	}
	ri.mu.Unlock()
	n := time.Now().Unix()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"ep": 7, "qid": "main", "seq": 1, "iss": "dticket-wr",
		"aud": "dticket-api", "sub": uuid.NewString(), "jti": uuid.NewString(), "iat": n, "nbf": n, "exp": n + 900})
	tok.Header["kid"] = kid
	for h, v := range header {
		tok.Header[h] = v
	}
	s, err := tok.SignedString(key)
	require.NoError(t, err)
	return s
}

func TestVerifierM3(t *testing.T) {
	t.Run("a token with an unknown crit header → ADMISSION_INVALID, and it does not count as a JWKS failure", func(t *testing.T) {
		ri := newRotatingIssuer(t)
		v := NewVerifier(VerifierOptions{JwksURL: ri.url})
		_, err := v.Verify(bg, ri.sign(t, "wra-1", nil)) // JWKS fetched
		require.NoError(t, err)
		require.False(t, v.set.BackingOff())
		crit := ri.sign(t, "wra-1", map[string]any{"crit": []string{"x-dticket-unknown"}, "x-dticket-unknown": 1})
		_, err = v.Verify(bg, crit)
		rejects(t, err, core.ErrAdmissionInvalid)
		require.False(t, v.set.BackingOff())
	})
	t.Run("after an earlier JWKS outage, a token with a new kid (key rotation) still verifies", func(t *testing.T) {
		ri := newRotatingIssuer(t)
		v := NewVerifier(VerifierOptions{JwksURL: ri.url, MaxAge: 50 * time.Millisecond})
		_, err := v.Verify(bg, ri.sign(t, "wra-1", nil))
		require.NoError(t, err)
		ri.setDown(true)
		time.Sleep(80 * time.Millisecond)               // past MaxAge: the refetch gets a 500
		_, err = v.Verify(bg, ri.sign(t, "wra-1", nil)) // passes on the last good set; backoff starts
		require.NoError(t, err)
		require.True(t, v.set.BackingOff())
		ri.setDown(false)
		ri.rotate(t, "wra-2")
		_, err = v.Verify(bg, ri.sign(t, "wra-2", nil)) // within the 5 s backoff: last good set misses the kid → remote once
		require.NoError(t, err)
	})
}
