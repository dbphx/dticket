//go:build int

package orders

// Checkout anti-bot over HTTP (07 §8.1): Turnstile before the guard, the risk-score gate, the checkout rules
// after commit, and the per-customer rate limits.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/ratelimit"
	"github.com/dticket/backend/internal/risk"
	"github.com/dticket/backend/internal/wr/adapters"
)

// fakeTurnstile: "pass" passes, "down" is siteverify unreachable, anything else fails. It records calls.
type fakeTurnstile struct{ calls []string }

func (f *fakeTurnstile) Check(_ context.Context, token string, action adapters.TurnstileAction, _ string) adapters.TurnstileVerdict {
	f.calls = append(f.calls, string(action)+":"+token)
	switch token {
	case "pass":
		return adapters.TurnstilePass
	case "down":
		return adapters.TurnstileUnavailable
	}
	return adapters.TurnstileFail
}

// withAntiBot remounts the order routes with ab (Risk on the test pool when nil and wanted).
func (e *env) withAntiBot(ab AntiBot) {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	e.h = api.NewServer(api.Deps{Orders: New(e.svc, e.auth, e.guard).WithAntiBot(ab).WithCustomerSource(e.customerSource()), Log: log})
}

func (e *env) riskSvc() *risk.Service {
	return risk.NewService(risk.Options{Pool: e.pool, Redis: e.rdb})
}

func gaBodyToken(s seededShow, qty int, token string) string {
	return fmt.Sprintf(`{"showId":%q,"items":[{"ticketTypeId":%q,"qty":%d}],"turnstileToken":%q}`, s.ShowID, s.TTID, qty, token)
}

func (e *env) holdsUsed(t *testing.T, cid string) string {
	t.Helper()
	used, err := e.rdb.HGet(bg, k.Entry(cid), "holdsUsed").Result()
	require.NoError(t, err)
	return used
}

func (e *env) flagRules(t *testing.T, cid string) []string {
	t.Helper()
	rows, err := e.pool.Query(bg, `SELECT rule FROM risk_flag WHERE customer_id = $1 ORDER BY rule`, cid)
	require.NoError(t, err)
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var r string
		require.NoError(t, rows.Scan(&r))
		out = append(out, r)
	}
	return out
}

func TestCheckoutTurnstileRequired(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	ts := &fakeTurnstile{}
	rs := e.riskSvc()
	e.withAntiBot(AntiBot{Turnstile: TurnstileEnforce, Verifier: ts, Risk: rs})
	e.seedCfg(t, cfgOpts{})
	a := e.admitted(t)
	h := map[string]string{"Authorization": a.auth, "X-Admission-Token": a.token}

	// missing token, then an invalid one: 403 BOT_CHECK_FAILED, the guard was never charged
	for _, body := range []string{gaBody(e.show, 1), gaBodyToken(e.show, 1, "forged")} {
		r := e.doBody(http.MethodPost, "/v1/me/orders", body, map[string]string{"Authorization": a.auth, "X-Admission-Token": a.token,
			"Idempotency-Key": uuid.NewString()})
		require.Equal(t, 403, r.Code, r.Body.String())
		require.Equal(t, "BOT_CHECK_FAILED", errOf(t, r).Error.Code)
		require.Equal(t, "0", e.holdsUsed(t, a.cid))
	}
	require.Equal(t, []string{"checkout:forged"}, ts.calls, "an empty token is not sent to siteverify")
	rs.Wait()
	require.Equal(t, []string{"TURNSTILE_LOWSCORE"}, e.flagRules(t, a.cid), "failures are flagged, once per rule")

	// siteverify down → 503 BOT_CHECK_UNAVAILABLE, Retry-After: 2, nothing charged
	r := e.doBody(http.MethodPost, "/v1/me/orders", gaBodyToken(e.show, 1, "down"), map[string]string{"Authorization": a.auth,
		"X-Admission-Token": a.token, "Idempotency-Key": uuid.NewString()})
	require.Equal(t, 503, r.Code, r.Body.String())
	require.Equal(t, "BOT_CHECK_UNAVAILABLE", errOf(t, r).Error.Code)
	require.Equal(t, "2", r.Header().Get("Retry-After"))
	require.Equal(t, "0", e.holdsUsed(t, a.cid))

	// a valid token → 201
	h["Idempotency-Key"] = "k-turnstile"
	first := e.doBody(http.MethodPost, "/v1/me/orders", gaBodyToken(e.show, 1, "pass"), h)
	require.Equal(t, 201, first.Code, first.Body.String())
	require.Equal(t, "1", e.holdsUsed(t, a.cid))

	// the replay of the completed key needs no token (and a fresh one is not a different request)
	for _, body := range []string{gaBody(e.show, 1), gaBodyToken(e.show, 1, "another")} {
		again := e.doBody(http.MethodPost, "/v1/me/orders", body, h)
		require.Equal(t, 201, again.Code, again.Body.String())
		require.Equal(t, "true", again.Header().Get("Idempotent-Replayed"))
		require.JSONEq(t, first.Body.String(), again.Body.String())
	}
	require.Equal(t, "1", e.holdsUsed(t, a.cid))
	require.Len(t, ts.calls, 3, "replays never reach siteverify")
}

func TestCheckoutTurnstileLogMode(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	rs := e.riskSvc()
	e.withAntiBot(AntiBot{Turnstile: TurnstileLog, Verifier: &fakeTurnstile{}, Risk: rs})
	e.seedCfg(t, cfgOpts{state: "OFF"})

	b := e.buyer(t)
	r := e.doBody(http.MethodPost, "/v1/me/orders", gaBodyToken(e.show, 1, "forged"), map[string]string{"Authorization": b.auth,
		"Idempotency-Key": uuid.NewString()})
	require.Equal(t, 201, r.Code, r.Body.String())
	rs.Wait()
	require.Equal(t, []string{"TURNSTILE_LOWSCORE"}, e.flagRules(t, b.cid))
	var details map[string]any
	require.NoError(t, e.pool.QueryRow(bg, `SELECT details FROM risk_flag WHERE customer_id = $1`, b.cid).Scan(&details))
	require.Equal(t, map[string]any{"reason": "invalid", "mode": "log"}, details)

	// siteverify down in log mode: passes, no flag
	c := e.buyer(t)
	r = e.doBody(http.MethodPost, "/v1/me/orders", gaBodyToken(e.show, 1, "down"), map[string]string{"Authorization": c.auth,
		"Idempotency-Key": uuid.NewString()})
	require.Equal(t, 201, r.Code, r.Body.String())
	rs.Wait()
	require.Empty(t, e.flagRules(t, c.cid))
}

// admittedIat is admitted with the admission's iat set to iat (fractional seconds, as a JWT allows).
func (e *env) admittedIat(t *testing.T, iat time.Time) admittedT {
	t.Helper()
	return e.admittedClaims(t, iat, nil)
}

// admittedClaims: iat (seconds, fractional allowed) and, when iatMs is set, the queue's iatMs claim.
func (e *env) admittedClaims(t *testing.T, iat time.Time, iatMs *time.Time) admittedT {
	t.Helper()
	b := e.buyer(t)
	jti := uuid.NewString()
	require.NoError(t, e.rdb.HSet(bg, k.Entry(b.cid), "status", "ADMITTED", "jti", jti, "holdsUsed", "0", "seq", "1").Err())
	sec := float64(iat.UnixMilli()) / 1000
	claims := jwt.MapClaims{
		"qid": e.show.EventID, "ep": 7, "seq": 1, "iss": "dticket-wr", "aud": "dticket-api", "sub": b.cid, "jti": jti,
		"iat": sec, "nbf": int64(sec), "exp": time.Now().Unix() + 900,
	}
	if iatMs != nil {
		claims["iatMs"] = iatMs.UnixMilli()
	}
	tok := e.queue.sign(t, claims)
	return admittedT{buyerT: b, jti: jti, token: tok}
}

func TestSuperhumanCheckoutFlag(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	rs := e.riskSvc()
	e.withAntiBot(AntiBot{Risk: rs})
	e.seedCfg(t, cfgOpts{})

	fast := e.admittedIat(t, time.Now().Add(-200*time.Millisecond))
	r := e.order(map[string]string{"Authorization": fast.auth, "X-Admission-Token": fast.token})
	require.Equal(t, 201, r.Code, r.Body.String())
	slow := e.admittedIat(t, time.Now().Add(-5*time.Second))
	r = e.order(map[string]string{"Authorization": slow.auth, "X-Admission-Token": slow.token})
	require.Equal(t, 201, r.Code, r.Body.String())
	// the queue's iatMs claim wins over iat (whole seconds): ms-fast with an old iat is flagged, ms-slow with
	// a fresh iat is not
	msFast := time.Now().Add(-200 * time.Millisecond)
	fastMs := e.admittedClaims(t, time.Now().Add(-5*time.Second).Truncate(time.Second), &msFast)
	r = e.order(map[string]string{"Authorization": fastMs.auth, "X-Admission-Token": fastMs.token})
	require.Equal(t, 201, r.Code, r.Body.String())
	msSlow := time.Now().Add(-3 * time.Second)
	slowMs := e.admittedClaims(t, time.Now().Truncate(time.Second), &msSlow)
	r = e.order(map[string]string{"Authorization": slowMs.auth, "X-Admission-Token": slowMs.token})
	require.Equal(t, 201, r.Code, r.Body.String())
	rs.Wait()
	require.Equal(t, []string{"SUPERHUMAN_CHECKOUT"}, e.flagRules(t, fast.cid))
	require.Empty(t, e.flagRules(t, slow.cid))
	require.Equal(t, []string{"SUPERHUMAN_CHECKOUT"}, e.flagRules(t, fastMs.cid))
	require.Empty(t, e.flagRules(t, slowMs.cid))
	var orderID *string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT order_id::text FROM risk_flag WHERE customer_id = $1`, fast.cid).Scan(&orderID))
	require.NotNil(t, orderID)
	var gap float64
	require.NoError(t, e.pool.QueryRow(bg, `SELECT (details->>'gapMs')::float FROM risk_flag WHERE customer_id = $1`, fast.cid).Scan(&gap))
	require.Less(t, gap, 1500.0)
	// IP and device are recorded for the fan-out rules
	var n int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM risk_checkout_event WHERE customer_id = $1`, slow.cid).Scan(&n))
	require.Equal(t, 1, n)
}

func TestCheckoutDeviceFanout(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	rs := e.riskSvc()
	e.withAntiBot(AntiBot{Risk: rs})
	e.seedCfg(t, cfgOpts{state: "OFF"})
	dev := "farm-" + uuid.NewString()
	var farm []buyerT
	for i := 0; i < 3; i++ {
		b := e.buyer(t)
		farm = append(farm, b)
		r := e.order(map[string]string{"Authorization": b.auth, "X-Device-Hash": dev})
		require.Equal(t, 201, r.Code, r.Body.String())
		rs.Wait()
	}
	for _, b := range farm {
		require.Equal(t, []string{"DEVICE_FANOUT_ORDER"}, e.flagRules(t, b.cid), "every account of the farm is flagged")
	}
}

func TestRiskBlocksNewHolds(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	rs := e.riskSvc()
	e.withAntiBot(AntiBot{Risk: rs})
	e.seedCfg(t, cfgOpts{state: "OFF"})
	b := e.buyer(t)

	// an existing order, then PAID
	c := e.order(map[string]string{"Authorization": b.auth})
	require.Equal(t, 201, c.Code, c.Body.String())
	paid := viewOf(t, c).OrderID
	tx, err := e.pool.Begin(bg)
	require.NoError(t, err)
	var hold string
	require.NoError(t, tx.QueryRow(bg, `SELECT hold_id::text FROM orders WHERE id = $1`, paid).Scan(&hold))
	ok, err := inventory.ConvertHoldToSold(bg, tx, hold, paid)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = tx.Exec(bg, `UPDATE orders SET status = 'PAID', paid_at = now() WHERE id = $1`, paid)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(bg))

	// score 40 + 50 = 90 ≥ 80
	_, err = rs.Record(bg, b.cid, e.show.ShowID, nil, []risk.Hit{
		{Rule: risk.SuperhumanCheckout, Score: 40, Details: map[string]any{}},
		{Rule: risk.DeviceFanoutOrder, Score: 50, Details: map[string]any{}},
	})
	require.NoError(t, err)
	r := e.order(map[string]string{"Authorization": b.auth})
	require.Equal(t, 403, r.Code, r.Body.String())
	body := errOf(t, r)
	require.Equal(t, "BOT_CHECK_FAILED", body.Error.Code)
	require.Equal(t, map[string]any{"reason": "risk"}, body.Error.Details)
	// another show is not affected
	other := seedShow(t, e.pool, showOpts{})
	require.Equal(t, 201, e.doBody(http.MethodPost, "/v1/me/orders", gaBody(other, 1),
		map[string]string{"Authorization": b.auth, "Idempotency-Key": uuid.NewString()}).Code)

	// the paid order is untouched
	g := e.do(http.MethodGet, "/v1/me/orders/"+paid, map[string]string{"Authorization": b.auth})
	require.Equal(t, 200, g.Code)
	require.Equal(t, "PAID", viewOf(t, g).Status)

	// staff dismiss one flag: 40 < 80 → holds again
	flags, err := rs.List(bg, e.show.ShowID, risk.StatusOpen)
	require.NoError(t, err)
	var dev string
	for _, f := range flags {
		if f.CustomerID == b.cid && f.Rule == string(risk.DeviceFanoutOrder) {
			dev = f.ID
		}
	}
	require.NotEmpty(t, dev)
	_, err = rs.Dismiss(bg, dev, uuid.NewString(), "human")
	require.NoError(t, err)
	r = e.order(map[string]string{"Authorization": b.auth})
	require.Equal(t, 201, r.Code, r.Body.String())
}

func TestOrderPollRateLimited(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	e.withAntiBot(AntiBot{Limiter: ratelimit.New(e.rdb, nil)})
	e.seedCfg(t, cfgOpts{state: "OFF"})
	b := e.buyer(t)
	c := e.order(map[string]string{"Authorization": b.auth})
	require.Equal(t, 201, c.Code, c.Body.String())
	id := viewOf(t, c).OrderID

	get := func() *httptest.ResponseRecorder {
		return e.do(http.MethodGet, "/v1/me/orders/"+id, map[string]string{"Authorization": b.auth})
	}
	start := time.Now()
	require.Equal(t, 200, get().Code)
	require.Equal(t, 200, get().Code)
	r := get()
	require.Less(t, time.Since(start), time.Second, "the three GETs must fall within 1 s")
	require.Equal(t, 429, r.Code, r.Body.String())
	require.Equal(t, "RATE_LIMITED", errOf(t, r).Error.Code)
	ra, err := strconv.Atoi(r.Header().Get("Retry-After"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, ra, 1)
	// a 2 s poll is fine
	time.Sleep(time.Second)
	require.Equal(t, 200, get().Code)
	// another customer has its own bucket
	o := e.buyer(t)
	require.Equal(t, 404, e.do(http.MethodGet, "/v1/me/orders/"+id, map[string]string{"Authorization": o.auth}).Code)

	// create: 10 per minute
	d := e.buyer(t)
	codes := map[int]int{}
	for i := 0; i < 11; i++ {
		codes[e.order(map[string]string{"Authorization": d.auth}).Code]++
	}
	require.Equal(t, 1, codes[201])
	require.Equal(t, 9, codes[409], "ACTIVE_ORDER_EXISTS: still under the limit")
	require.Equal(t, 1, codes[429])
}
