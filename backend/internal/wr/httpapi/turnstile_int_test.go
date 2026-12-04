//go:build int

package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/store"
)

// fakeSiteverify is a stand-in for Cloudflare's siteverify: tokens "ok-<action>" verify once for that action
// (hostname localhost, challenge_ts now), a second use answers timeout-or-duplicate, "host-evil" answers another
// hostname, "stale" a challenge_ts 10 minutes old; anything else is invalid-input-response. down=true answers
// 503 (Cloudflare unreachable).
type fakeSiteverify struct {
	srv  *httptest.Server
	down atomic.Bool
	mu   sync.Mutex
	used map[string]bool
	reqs []url.Values
}

func startFakeSiteverify(t *testing.T) *fakeSiteverify {
	f := &fakeSiteverify{used: map[string]bool{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.reqs = append(f.reqs, r.PostForm)
		f.mu.Unlock()
		if f.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		tok := r.PostForm.Get("response")
		ans := map[string]any{"success": false, "error-codes": []string{"invalid-input-response"}}
		f.mu.Lock()
		reused := f.used[tok]
		f.used[tok] = true
		f.mu.Unlock()
		now := time.Now().UTC().Format(time.RFC3339Nano)
		switch {
		case r.PostForm.Get("secret") != "real-secret":
			ans = map[string]any{"success": false, "error-codes": []string{"invalid-input-secret"}}
		case reused:
			ans = map[string]any{"success": false, "error-codes": []string{"timeout-or-duplicate"}}
		case tok == "ok-wr-join" || tok == "ok-wr-join-2" || tok == "ok-wr-join-3":
			ans = map[string]any{"success": true, "action": "wr-join", "hostname": "localhost", "challenge_ts": now}
		case tok == "ok-wr-redeem" || tok == "ok-wr-redeem-2":
			ans = map[string]any{"success": true, "action": "wr-redeem", "hostname": "localhost", "challenge_ts": now}
		case tok == "host-evil":
			ans = map[string]any{"success": true, "action": "wr-join", "hostname": "evil.example", "challenge_ts": now}
		case tok == "stale":
			ans = map[string]any{"success": true, "action": "wr-join", "hostname": "localhost",
				"challenge_ts": time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339Nano)}
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(ans)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSiteverify) requests() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.reqs...)
}

// realTurnstile is the verifier TURNSTILE_MODE=real builds (adapters.New options), pointed at the fake.
func realTurnstile(f *fakeSiteverify) func(*Deps) {
	return func(d *Deps) {
		d.Adapters.Turnstile = adapters.NewRealTurnstileVerifierWith("real-secret", f.srv.Client(), adapters.TurnstileOptions{
			URL: f.srv.URL, Hostnames: adapters.DevTurnstileHostnames, MaxAge: adapters.TurnstileTokenMaxAge,
		})
	}
}

// GO-API-132: with the real verifier a bot calling /wr/v1/join directly (no token, the dev "pass", a forged,
// reused, foreign-host or stale token, or a token for another action) is refused 403 BOT_CHECK_FAILED and
// never gets a number; a browser's fresh wr-join token joins.
func TestTurnstileRealRefusesDirectBots(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	f := startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(f))

	for _, body := range []map[string]any{
		{}, {"turnstileToken": ""}, {"turnstileToken": "pass"}, {"turnstileToken": "forged"},
		{"turnstileToken": "ok-wr-redeem"}, {"turnstileToken": "host-evil"}, {"turnstileToken": "stale"},
		{"turnstileToken": 42},
	} {
		_, bot := e.token(t) // one account per try: 5 joins a minute per account
		r := a.join(bot, body)
		require.Equal(t, 403, r.code, "%v: %s", body, r.body)
		require.Equal(t, "BOT_CHECK_FAILED", r.errCode(t))
	}
	issued, _ := e.rdb.Get(bg, e.k.Issued).Int64() // nil (no number issued yet) reads 0
	require.Zero(t, issued, "no number for a bot")

	cid, buyer := e.token(t)
	r := a.join(buyer, map[string]any{"turnstileToken": "ok-wr-join"}, "x-forwarded-for", "203.0.113.7")
	require.Equal(t, 200, r.code, string(r.body))
	require.Equal(t, "WAITING", r.json(t)["status"])
	require.NotNil(t, e.entry(t, cid))

	// single use: the same token again (another account) is refused
	_, other := e.token(t)
	r = a.join(other, map[string]any{"turnstileToken": "ok-wr-join"})
	require.Equal(t, 403, r.code, string(r.body))

	// what siteverify got: the secret, the token, an idempotency key; no call for an empty token
	reqs := f.requests()
	require.NotEmpty(t, reqs)
	for _, q := range reqs {
		require.Equal(t, "real-secret", q.Get("secret"))
		require.NotEmpty(t, q.Get("response"))
		require.Len(t, q.Get("idempotency_key"), 36)
	}
	var sawIP bool
	for _, q := range reqs {
		if q.Get("response") == "ok-wr-join" && q.Get("remoteip") != "" {
			sawIP = true
		}
	}
	require.True(t, sawIP, "remoteip is sent")
}

// GO-API-132 failure policy: siteverify unreachable (5xx / timeout) fails OPEN for join (spec 06 §8.1 is
// silent; an outage must not stop a sale), counted and flagged TURNSTILE_UNVERIFIED; the buyer is challenged at
// redeem once Cloudflare answers again (403 FLAGGED without a token, 200 with one); a redeem challenge that still
// cannot be verified fails open too. A definitive "no" stays a refusal throughout.
func TestTurnstileFailOpenWhenSiteverifyDown(t *testing.T) {
	e := startEnv(t)
	sid := e.seed(t, "")
	f := startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(f))

	f.down.Store(true)
	before := TurnstileCount("wr-join", "fail_open")
	cid, auth := e.token(t)
	r := a.join(auth, map[string]any{"turnstileToken": "whatever-cloudflare-cannot-judge"})
	require.Equal(t, 200, r.code, string(r.body))
	j := r.json(t)
	require.Equal(t, before+1, TurnstileCount("wr-join", "fail_open"))
	// an empty token is a definitive no even during an outage (nothing to verify)
	_, bot := e.token(t)
	require.Equal(t, 403, a.join(bot, map[string]any{}).code)

	a.srv.Flags().Settle()
	a.srv.Flags().Flush(bg)
	require.Contains(t, e.flagRows(t, sid), flagRow{customerID: cid, rule: "TURNSTILE_UNVERIFIED", score: 0, status: "OPEN"})

	seq := int64(j["seq"].(float64))
	e.setServing(t, seq)
	e.addPassed(t, 0, seq)
	redeem := func(token string) *resp {
		return a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j["ticket"], "turnstileToken": token}, authH(auth))
	}

	// Cloudflare is back: the unverified buyer must solve the challenge at redeem
	f.down.Store(false)
	r = redeem("")
	require.Equal(t, 403, r.code, string(r.body))
	require.Equal(t, "BOT_CHECK_FAILED", r.errCode(t))
	require.Equal(t, "FLAGGED", r.errDetails(t)["reason"])
	require.Equal(t, 403, redeem("ok-wr-join-2").code, "a token of another action")
	require.EqualValues(t, 0, e.rdb.ZCard(bg, e.k.Active).Val(), "no admission without the challenge")
	require.Equal(t, 200, redeem("ok-wr-redeem").code)

	// a second unverified buyer whose redeem challenge meets another outage: fails open (the sale goes on)
	f.down.Store(true)
	_, auth2 := e.token(t)
	r = a.join(auth2, map[string]any{"turnstileToken": "x"})
	require.Equal(t, 200, r.code, string(r.body))
	j2 := r.json(t)
	a.srv.Flags().Settle()
	seq2 := int64(j2["seq"].(float64))
	e.setServing(t, seq2)
	e.addPassed(t, 0, seq2)
	beforeRedeem := TurnstileCount("wr-redeem-flagged", "fail_open")
	r = a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j2["ticket"], "turnstileToken": "y"}, authH(auth2))
	require.Equal(t, 200, r.code, string(r.body))
	require.Equal(t, beforeRedeem+1, TurnstileCount("wr-redeem-flagged", "fail_open"))
}

// The siteverify wait is bounded (TurnstileTimeout): a hanging Cloudflare fails open in about 2 s, not 10.
func TestTurnstileSiteverifyTimeoutBounded(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(TurnstileTimeout + time.Second):
		}
	}))
	t.Cleanup(hang.Close)
	a := e.makeApp(t, func(d *Deps) {
		d.Adapters.Turnstile = adapters.NewRealTurnstileVerifierWith("real-secret", nil, adapters.TurnstileOptions{URL: hang.URL})
	})
	_, auth := e.token(t)
	start := time.Now()
	r := a.join(auth, map[string]any{"turnstileToken": "t"})
	took := time.Since(start)
	require.Equal(t, 200, r.code, string(r.body))
	require.GreaterOrEqual(t, took, TurnstileTimeout-100*time.Millisecond)
	require.Less(t, took, TurnstileTimeout+3*time.Second)
}

// strict mode: every redeem needs a wr-redeem token; a refusal carries no reason (not FLAGGED).
func TestTurnstileStrictRedeemReal(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "", func(c *store.WrCfg) { c.TurnstileMode = "strict" })
	f := startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(f))
	_, auth := e.token(t)
	j := a.join(auth, map[string]any{"turnstileToken": "ok-wr-join-3"}).json(t)
	seq := int64(j["seq"].(float64))
	e.setServing(t, seq)
	e.addPassed(t, 0, seq)
	r := a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j["ticket"]}, authH(auth))
	require.Equal(t, 403, r.code, string(r.body))
	require.Equal(t, "BOT_CHECK_FAILED", r.errCode(t))
	require.Nil(t, r.errDetails(t)["reason"])
	r = a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j["ticket"], "turnstileToken": "ok-wr-redeem-2"}, authH(auth))
	require.Equal(t, 200, r.code, string(r.body))
}
