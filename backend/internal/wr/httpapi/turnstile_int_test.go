//go:build int

package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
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
	// status4xx: answer 400 bad-request (Cloudflare refusing the request: a Fail, never a fail-open)
	status4xx atomic.Bool
	// rate429 / internalErr / hangTokens: client-drivable failures of real calls (review N1); probes still answered
	rate429, internalErr, hangTokens atomic.Bool
	probes                           atomic.Int64
	mu                               sync.Mutex
	used                             map[string]bool
	reqs                             []url.Values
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
		if r.PostForm.Get("response") == adapters.TurnstileProbeToken {
			f.probes.Add(1)
		}
		if f.rate429.Load() {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("rate limited"))
			return
		}
		if f.internalErr.Load() {
			_, _ = w.Write([]byte(`{"success":false,"error-codes":["internal-error"]}`))
			return
		}
		if f.hangTokens.Load() && r.PostForm.Get("response") != adapters.TurnstileProbeToken {
			select {
			case <-r.Context().Done():
			case <-time.After(TurnstileTimeout + time.Second):
			}
			return
		}
		if f.status4xx.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"success":false,"error-codes":["bad-request"]}`))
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
		case strings.HasPrefix(tok, "ok-wr-join"):
			ans = map[string]any{"success": true, "action": "wr-join", "hostname": "localhost", "challenge_ts": now}
		case strings.HasPrefix(tok, "ok-wr-redeem"):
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

// The tests drive the probes themselves (ProbeOnce); the background period is out of their way. Triggered probes
// (an unanswered call) still run, as in production.
func init() { TurnstileProbeEvery = time.Hour }

// realTurnstile is the verifier TURNSTILE_MODE=real builds (adapters.New options), pointed at the fake.
func realTurnstile(f *fakeSiteverify) func(*Deps) {
	return realTurnstileSecret(f, "real-secret")
}

func realTurnstileSecret(f *fakeSiteverify, secret string) func(*Deps) {
	return func(d *Deps) {
		d.Adapters.Turnstile = adapters.NewRealTurnstileVerifierWith(secret, f.srv.Client(), adapters.TurnstileOptions{
			URL: f.srv.URL, Hostnames: adapters.DevTurnstileHostnames, MaxAge: adapters.TurnstileTokenMaxAge,
		})
	}
}

// openBreaker: siteverify down, three probes: the breaker opens (shared key set); the cache is dropped.
func openBreaker(t *testing.T, a *app, f *fakeSiteverify) {
	t.Helper()
	f.down.Store(true)
	for range BreakerOpenProbes {
		a.srv.Flags().Breaker().ProbeOnce(bg)
	}
	require.True(t, a.srv.Flags().Breaker().Open(bg))
}

func closeBreaker(t *testing.T, a *app, f *fakeSiteverify) {
	t.Helper()
	f.down.Store(false)
	for range BreakerCloseProbes {
		a.srv.Flags().Breaker().ProbeOnce(bg)
	}
	require.False(t, a.srv.Flags().Breaker().Open(bg))
}

// calledAt: makes the customer's number called (serving and passed) so it may redeem.
func (e *env) calledAt(t *testing.T, j map[string]any) {
	t.Helper()
	seq := int64(j["seq"].(float64))
	e.setServing(t, seq)
	e.addPassed(t, 0, seq)
}

func (e *env) unverifiedMarker(t *testing.T, sid, cid string) bool {
	t.Helper()
	n, err := e.rdb.HExists(bg, scoreKey(e.k, sid), unverifiedField(cid)).Result()
	require.NoError(t, err)
	return n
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

// Review I1 / I3: with the breaker CLOSED nothing fails open. siteverify down → 503 BOT_CHECK_UNAVAILABLE +
// Retry-After (the client retries); a 4xx from siteverify → 403 (never a fail-open); a refused secret → 503 and
// the misconfigured metric; the page's sentinel while Cloudflare answers → 403 BOT_CHECK_UNAVAILABLE.
func TestTurnstileClosedBreakerFailsClosed(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	f := startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(f))

	f.down.Store(true)
	_, auth := e.token(t)
	r := a.join(auth, map[string]any{"turnstileToken": "ok-wr-join-down"})
	require.Equal(t, 503, r.code, string(r.body))
	require.Equal(t, "BOT_CHECK_UNAVAILABLE", r.errCode(t))
	require.Equal(t, "2", r.header.Get("Retry-After"))
	f.down.Store(false)

	f.status4xx.Store(true)
	_, auth = e.token(t)
	r = a.join(auth, map[string]any{"turnstileToken": "ok-wr-join-4xx"})
	require.Equal(t, 403, r.code, string(r.body))
	require.Equal(t, "BOT_CHECK_FAILED", r.errCode(t))
	f.status4xx.Store(false)

	_, auth = e.token(t)
	r = a.join(auth, map[string]any{"turnstileToken": TurnstileUnavailableToken})
	require.Equal(t, 403, r.code, string(r.body))
	require.Equal(t, "BOT_CHECK_UNAVAILABLE", r.errCode(t))
	require.Contains(t, r.json(t)["error"].(map[string]any)["message"], "challenges.cloudflare.com")

	bad := e.makeApp(t, realTurnstileSecret(f, "wrong-secret"))
	before := adapters.TurnstileMisconfiguredTotal.Load()
	beforeJoin := TurnstileCount("wr-join", "misconfigured")
	_, auth = e.token(t)
	r = bad.join(auth, map[string]any{"turnstileToken": "ok-wr-join-misconf"})
	require.Equal(t, 503, r.code, string(r.body))
	require.Equal(t, "BOT_CHECK_UNAVAILABLE", r.errCode(t))
	require.Equal(t, before+1, adapters.TurnstileMisconfiguredTotal.Load())
	require.Equal(t, beforeJoin+1, TurnstileCount("wr-join", "misconfigured"))
	issued, _ := e.rdb.Get(bg, e.k.Issued).Int64()
	require.Zero(t, issued, "nobody joined")
}

// C1 / I2: the breaker OPEN (siteverify down for 3 probes): a join without a token (the page's sentinel) or with
// one siteverify cannot judge fails open; the TURNSTILE_UNVERIFIED marker is in Redis before the join is
// answered; the PG flag follows; Cloudflare back: the redeem is challenged (403 FLAGGED, then 200 with a token).
// While the breaker is open the marker-only challenge fails open too. A 4xx stays a refusal even when open.
func TestTurnstileOpenBreakerFailsOpen(t *testing.T) {
	e := startEnv(t)
	sid := e.seed(t, "")
	f := startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(f))
	openBreaker(t, a, f)

	before := TurnstileCount("wr-join", "fail_open")
	cid, auth := e.token(t)
	r := a.join(auth, map[string]any{"turnstileToken": TurnstileUnavailableToken})
	require.Equal(t, 200, r.code, string(r.body))
	require.True(t, e.unverifiedMarker(t, sid, cid), "the marker is written before the join answers")
	j := r.json(t)
	cid2, auth2 := e.token(t)
	r = a.join(auth2, map[string]any{"turnstileToken": "ok-wr-join-undecidable"})
	require.Equal(t, 200, r.code, string(r.body))
	require.True(t, e.unverifiedMarker(t, sid, cid2))
	j2 := r.json(t)
	require.Equal(t, before+2, TurnstileCount("wr-join", "fail_open"))
	_, bot := e.token(t)
	require.Equal(t, 403, a.join(bot, map[string]any{}).code, "an empty token is a definitive no, even now")

	a.srv.Flags().Settle()
	a.srv.Flags().Flush(bg)
	require.Contains(t, e.flagRows(t, sid), flagRow{customerID: cid, rule: "TURNSTILE_UNVERIFIED", score: 0, status: "OPEN"})

	// still open: the marker-only challenge fails open (the sale goes on)
	e.calledAt(t, j2)
	r = a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j2["ticket"], "turnstileToken": TurnstileUnavailableToken}, authH(auth2))
	require.Equal(t, 200, r.code, string(r.body))

	// Cloudflare back: the unverified buyer must solve the challenge
	closeBreaker(t, a, f)
	e.calledAt(t, j)
	redeem := func(token string) *resp {
		return a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j["ticket"], "turnstileToken": token}, authH(auth))
	}
	r = redeem("")
	require.Equal(t, 403, r.code, string(r.body))
	require.Equal(t, "BOT_CHECK_FAILED", r.errCode(t))
	require.Equal(t, "FLAGGED", r.errDetails(t)["reason"])
	r = redeem(TurnstileUnavailableToken)
	require.Equal(t, 403, r.code, "the sentinel while Cloudflare answers")
	require.Equal(t, "BOT_CHECK_UNAVAILABLE", r.errCode(t))
	f.down.Store(true) // siteverify fails again, the breaker not (yet) open: 503, retry
	r = redeem("ok-wr-redeem-3")
	require.Equal(t, 503, r.code, string(r.body))
	require.Equal(t, "BOT_CHECK_UNAVAILABLE", r.errCode(t))
	f.down.Store(false)
	require.Equal(t, 200, redeem("ok-wr-redeem").code)

	// a 4xx is a refusal whatever the breaker says
	openBreaker(t, a, f)
	f.down.Store(false)
	f.status4xx.Store(true)
	_, auth3 := e.token(t)
	require.Equal(t, 403, a.join(auth3, map[string]any{"turnstileToken": "ok-wr-join-4xx-open"}).code)
}

// Review N2: replicas vote; the global state needs ≥ 2 unhealthy voters and a strict majority (1 of 1 alone).
// Replica B follows the votes within the 2 s cache; nobody deletes another's vote.
func TestTurnstileBreakerVotesAcrossReplicas(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	f := startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(f))
	b := e.makeApp(t, realTurnstile(f))
	require.False(t, b.srv.Flags().Breaker().Open(bg))
	f.down.Store(true)
	for range BreakerOpenProbes {
		a.srv.Flags().Breaker().ProbeOnce(bg)
		b.srv.Flags().Breaker().ProbeOnce(bg)
	}
	votes := e.rdb.HGetAll(bg, BreakerVotesKey).Val()
	require.Len(t, votes, 2, "one field per replica")
	for _, v := range votes {
		require.True(t, strings.HasPrefix(v, "u:"), v)
	}
	ttl := e.rdb.PTTL(bg, BreakerVotesKey).Val()
	require.Greater(t, ttl, BreakerVoteTTL)
	a.srv.Flags().Breaker().forgetCache() // a's view is up to 2 s old (it read before b's third vote)
	require.True(t, a.srv.Flags().Breaker().Open(bg))
	require.Equal(t, "open", e.rdb.Get(bg, BreakerStateKey).Val(), "the transition is recorded once")
	time.Sleep(BreakerCacheFor + 100*time.Millisecond)
	_, auth := e.token(t)
	r := b.join(auth, map[string]any{"turnstileToken": TurnstileUnavailableToken})
	require.Equal(t, 200, r.code, "replica B fails open too: %s", r.body)
	f.down.Store(false)
	for range BreakerCloseProbes {
		a.srv.Flags().Breaker().ProbeOnce(bg)
		b.srv.Flags().Breaker().ProbeOnce(bg)
	}
	require.Len(t, e.rdb.HGetAll(bg, BreakerVotesKey).Val(), 2, "votes are overwritten, never deleted")
	time.Sleep(BreakerCacheFor + 100*time.Millisecond)
	require.False(t, b.srv.Flags().Breaker().Open(bg))
	require.Equal(t, "closed", e.rdb.Get(bg, BreakerStateKey).Val())
	_, auth = e.token(t)
	require.Equal(t, 403, b.join(auth, map[string]any{"turnstileToken": TurnstileUnavailableToken}).code)
}

// Review N2: one replica with broken egress (its own siteverify down) does not open the breaker for anyone, never
// accepts the sentinel itself (503 at once for real tokens: localOpen), and the state does not flap over cycles;
// a second sick replica out of three opens it.
func TestTurnstileOneSickReplicaDoesNotOpen(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	sick, ok1, ok2 := startFakeSiteverify(t), startFakeSiteverify(t), startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(sick))
	b := e.makeApp(t, realTurnstile(ok1))
	c := e.makeApp(t, realTurnstile(ok2))
	sick.down.Store(true)
	for cycle := range 10 { // ten probe periods of every replica
		a.srv.Flags().Breaker().ProbeOnce(bg)
		b.srv.Flags().Breaker().ProbeOnce(bg)
		c.srv.Flags().Breaker().ProbeOnce(bg)
		for _, x := range []*app{a, b, c} {
			x.srv.Flags().Breaker().forgetCache()
			require.False(t, x.srv.Flags().Breaker().Open(bg), "cycle %d: never open", cycle)
		}
		st, _ := e.rdb.Get(bg, BreakerStateKey).Result()
		require.NotEqual(t, "open", st, "cycle %d: no flapping", cycle)
	}
	require.True(t, a.srv.Flags().Breaker().LocalUnhealthy())
	_, auth := e.token(t)
	r := a.join(auth, map[string]any{"turnstileToken": TurnstileUnavailableToken})
	require.Equal(t, 403, r.code, "localOpen never accepts the sentinel: %s", r.body)
	before := TurnstileCount("wr-join", "local_unhealthy")
	_, auth = e.token(t)
	r = a.join(auth, map[string]any{"turnstileToken": "ok-wr-join-sick"})
	require.Equal(t, 503, r.code, string(r.body))
	require.Equal(t, before+1, TurnstileCount("wr-join", "local_unhealthy"), "answered at once, siteverify not called")

	// stale votes are absent: two old unhealthy fields change nothing
	now := time.Now()
	old := strconv.FormatInt(now.Add(-BreakerVoteTTL-time.Second).UnixMilli(), 10)
	require.NoError(t, e.rdb.HSet(bg, BreakerVotesKey, "ghost-1", "u:"+old, "ghost-2", "u:"+old).Err())
	b.srv.Flags().Breaker().forgetCache()
	require.False(t, b.srv.Flags().Breaker().Open(bg))

	// a second replica sick: 2 of 3 → open everywhere
	ok2.down.Store(true)
	for range BreakerOpenProbes {
		c.srv.Flags().Breaker().ProbeOnce(bg)
	}
	b.srv.Flags().Breaker().forgetCache()
	require.True(t, b.srv.Flags().Breaker().Open(bg))
}

// Review N1: client-drivable failures of real calls never open the breaker: a 429 flood, an internal-error flood
// and a flood past our own 2 s deadline each answer 503 to the calls and only trigger probes, which Cloudflare
// answers. The probes triggered are rate-limited (≤ 1 per 2 s per process).
func TestTurnstilePassiveFloodsNeverOpen(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	f := startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(f))
	br := a.srv.Flags().Breaker()
	flood := func(name string, n int) {
		t.Helper()
		var wg sync.WaitGroup
		codes := make([]int, n)
		for i := range n {
			_, auth := e.token(t)
			wg.Add(1)
			go func() {
				defer wg.Done()
				codes[i] = a.join(auth, map[string]any{"turnstileToken": "ok-wr-join-" + name + strconv.Itoa(i)}).code
			}()
		}
		wg.Wait()
		for i, c := range codes {
			require.Equal(t, 503, c, "%s %d", name, i)
		}
		time.Sleep(300 * time.Millisecond) // a triggered probe runs
		br.forgetCache()
		require.False(t, br.LocalUnhealthy(), name)
		require.False(t, br.Open(bg), name)
	}
	f.rate429.Store(true)
	before := f.probes.Load()
	flood("429-", 40) // 429 is an answer (Cloudflare is up): 503 to the calls, no probe, nothing opens
	require.Equal(t, before, f.probes.Load())
	f.rate429.Store(false)
	f.internalErr.Store(true)
	flood("ie-", 40) // internal-error too
	require.Equal(t, before, f.probes.Load())
	f.internalErr.Store(false)
	f.hangTokens.Store(true)
	flood("slow-", 20) // every call hits our 2 s deadline: unanswered → a probe, which Cloudflare answers
	triggered := f.probes.Load() - before
	require.GreaterOrEqual(t, triggered, int64(1), "an unanswered call triggers a probe")
	require.LessOrEqual(t, triggered, int64(2), "≤ 1 triggered probe per 2 s")
	f.hangTokens.Store(false)
	require.Empty(t, e.rdb.Get(bg, BreakerStateKey).Val())
}

// Review N1: over TurnstileMaxInFlight a call is shed: 503, siteverify not called, nothing observed.
func TestTurnstileShedOverCap(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	f := startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(f))
	br := a.srv.Flags().Breaker()
	for range TurnstileMaxInFlight {
		require.True(t, br.tryAcquire())
	}
	calls := len(f.requests())
	before := TurnstileCount("wr-join", "shed")
	_, auth := e.token(t)
	r := a.join(auth, map[string]any{"turnstileToken": "ok-wr-join-shed"})
	require.Equal(t, 503, r.code, string(r.body))
	require.Equal(t, "2", r.header.Get("Retry-After"))
	require.Equal(t, before+1, TurnstileCount("wr-join", "shed"))
	require.Equal(t, calls, len(f.requests()), "siteverify not called")
	require.Empty(t, br.trigger, "not observed: no probe triggered")
	for range TurnstileMaxInFlight {
		br.release()
	}
	_, auth = e.token(t)
	require.Equal(t, 200, a.join(auth, map[string]any{"turnstileToken": "ok-wr-join-after-shed"}).code)
}

// Review minor: a challenge read that fails (HMGET error) challenges the customer instead of skipping it.
func TestTurnstileChallengeReadErrorChallenges(t *testing.T) {
	e := startEnv(t)
	sid := e.seed(t, "")
	f := startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(f))
	_, auth := e.token(t)
	j := a.join(auth, map[string]any{"turnstileToken": "ok-wr-join-hmget"}).json(t)
	e.calledAt(t, j)
	require.NoError(t, e.rdb.Set(bg, scoreKey(e.k, sid), "not-a-hash", 0).Err()) // HMGET → WRONGTYPE
	r := a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j["ticket"]}, authH(auth))
	require.Equal(t, 403, r.code, string(r.body))
	require.Equal(t, "FLAGGED", r.errDetails(t)["reason"])
	r = a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j["ticket"], "turnstileToken": "ok-wr-redeem-hmget"}, authH(auth))
	require.Equal(t, 200, r.code, string(r.body))
}

// I2: the marker write fails → 503, and the customer is not in the queue.
func TestTurnstileMarkerWriteFailsRefusesJoin(t *testing.T) {
	e := startEnv(t)
	sid := e.seed(t, "")
	f := startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(f))
	openBreaker(t, a, f)
	require.NoError(t, e.rdb.Set(bg, scoreKey(e.k, sid), "not-a-hash", 0).Err()) // HSET → WRONGTYPE
	cid, auth := e.token(t)
	r := a.join(auth, map[string]any{"turnstileToken": TurnstileUnavailableToken})
	require.Equal(t, 503, r.code, string(r.body))
	require.Nil(t, e.entry(t, cid), "no entry without the marker")
}

// I3: GO-API-124 F7 restored: a score-flagged customer, and a strict session, never fail open: siteverify down
// (breaker open or not) → 503 BOT_CHECK_UNAVAILABLE + Retry-After, the sentinel too; never a 403, never admitted.
func TestTurnstileFlaggedAndStrictFailClosed(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	f := startFakeSiteverify(t)
	a := e.makeApp(t, func(d *Deps) { realTurnstile(f)(d); d.FlagChallengeScore = 50 })
	var last map[string]any
	var auth string
	for i := range 4 { // the 4th account of one device: DEVICE_FANOUT (50)
		_, auth = e.token(t)
		last = a.join(auth, map[string]any{"turnstileToken": "ok-wr-join-dev-" + string(rune('a'+i))}, "x-device-hash", "bot-dev").json(t)
		a.srv.Flags().Settle()
	}
	e.calledAt(t, last)
	redeem := func(token string) *resp {
		return a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": last["ticket"], "turnstileToken": token}, authH(auth, "x-device-hash", "bot-dev"))
	}
	openBreaker(t, a, f)
	for _, tok := range []string{"ok-wr-redeem-x", TurnstileUnavailableToken} {
		r := redeem(tok)
		require.Equal(t, 503, r.code, "%s: %s", tok, r.body)
		require.Equal(t, "BOT_CHECK_UNAVAILABLE", r.errCode(t))
		require.Equal(t, "2", r.header.Get("Retry-After"))
	}
	require.EqualValues(t, 0, e.rdb.ZCard(bg, e.k.Active).Val(), "a flagged customer is never admitted unverified")
	closeBreaker(t, a, f)
	require.Equal(t, 200, redeem("ok-wr-redeem-4").code)

	// strict (a new session: the first app's writer is closed before its session is truncated)
	a.close(t)
	e.seed(t, "", func(c *store.WrCfg) { c.TurnstileMode = "strict" })
	s := e.makeApp(t, realTurnstile(f))
	_, sauth := e.token(t)
	sj := s.join(sauth, map[string]any{"turnstileToken": "ok-wr-join-strict"}).json(t)
	e.calledAt(t, sj)
	openBreaker(t, s, f)
	for _, tok := range []string{"ok-wr-redeem-y", TurnstileUnavailableToken} {
		r := s.do("POST", "/wr/v1/redeem", map[string]any{"ticket": sj["ticket"], "turnstileToken": tok}, authH(sauth))
		require.Equal(t, 503, r.code, "%s: %s", tok, r.body)
		require.Equal(t, "BOT_CHECK_UNAVAILABLE", r.errCode(t))
	}
}

// The siteverify wait is bounded (TurnstileTimeout): a hanging Cloudflare answers 503 in about 2 s, not 10.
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
	require.Equal(t, 503, r.code, string(r.body))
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
	e.calledAt(t, j)
	r := a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j["ticket"]}, authH(auth))
	require.Equal(t, 403, r.code, string(r.body))
	require.Equal(t, "BOT_CHECK_FAILED", r.errCode(t))
	require.Nil(t, r.errDetails(t)["reason"])
	r = a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j["ticket"], "turnstileToken": "ok-wr-redeem-2"}, authH(auth))
	require.Equal(t, 200, r.code, string(r.body))
}

// Final review minor (a): the vote hash is pruned — a replica removes its own field at stop, and a reader deletes
// fields older than 5 minutes (replicas gone without stop); live fields of others stay.
func TestTurnstileBreakerVotesPruned(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	f := startFakeSiteverify(t)
	a := e.makeApp(t, realTurnstile(f))
	b := e.makeApp(t, realTurnstile(f))
	a.srv.Flags().Breaker().ProbeOnce(bg)
	b.srv.Flags().Breaker().ProbeOnce(bg)
	require.Len(t, e.rdb.HGetAll(bg, BreakerVotesKey).Val(), 2)
	dead := strconv.FormatInt(time.Now().Add(-BreakerVotePrune-time.Minute).UnixMilli(), 10)
	recent := strconv.FormatInt(time.Now().Add(-time.Minute).UnixMilli(), 10)
	require.NoError(t, e.rdb.HSet(bg, BreakerVotesKey, "crashed", "u:"+dead, "junk", "x", "quiet", "h:"+recent).Err())
	b.srv.Flags().Breaker().forgetCache()
	b.srv.Flags().Breaker().Open(bg)
	votes := e.rdb.HGetAll(bg, BreakerVotesKey).Val()
	require.NotContains(t, votes, "crashed")
	require.NotContains(t, votes, "junk")
	require.Contains(t, votes, "quiet", "stale (ignored) but younger than 5 min: kept")
	a.close(t)
	votes = e.rdb.HGetAll(bg, BreakerVotesKey).Val()
	require.NotContains(t, votes, a.srv.Flags().Breaker().instance, "own field removed at stop")
	require.Contains(t, votes, b.srv.Flags().Breaker().instance, "never another's")
}
