//go:build int

package httpapi

// TestGoldenJSONShapes: the Go responses match the wire contract recorded from the TS service
// (tools/dev/record-wr-fixtures.ts → testdata/*.json). Volatile values (tokens, timestamps, seq, …) are
// normalised to placeholders of the same JSON type on both sides, so key sets, nesting, types and nulls
// must be identical, as must status codes, the relevant headers and every stable value (error codes,
// messages, statuses).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

var volatile = map[string]bool{
	"ticket": true, "admission": true, "serverTime": true, "expiresAt": true, "updatedAt": true, "seq": true,
	"retryAfterMs": true, "x": true, "kid": true, "opensAt": true,
}

func normalise(v any, key string) any {
	switch x := v.(type) {
	case nil:
		return nil
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = normalise(e, "")
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			out[k] = normalise(e, k)
		}
		return out
	case string:
		if volatile[key] {
			return "<" + key + ">"
		}
	case float64:
		if volatile[key] {
			return float64(0)
		}
	}
	return v
}

var (
	cookieVal = regexp.MustCompile(`^([^=]+)=[^;]*`)
	maxAge    = regexp.MustCompile(`Max-Age=\d+`)
	digits    = regexp.MustCompile(`^\d+$`)
)

type fixture struct {
	Name    string         `json:"name"`
	Status  int            `json:"status"`
	Headers map[string]any `json:"headers"`
	Body    any            `json:"body"`
	RawBody *string        `json:"rawBody"`
}

func recordGo(r *resp) fixture {
	h := map[string]any{}
	for _, k := range []string{"content-type", "cache-control", "retry-after"} {
		if v := r.header.Get(k); v != "" {
			if k == "retry-after" && digits.MatchString(v) && v != "5" {
				v = "<n>"
			}
			h[k] = v
		}
	}
	if cs := r.header.Values("Set-Cookie"); len(cs) > 0 {
		out := []any{}
		for _, c := range cs {
			out = append(out, maxAge.ReplaceAllString(cookieVal.ReplaceAllString(c, "$1=<value>"), "Max-Age=<n>"))
		}
		h["set-cookie"] = out
	}
	f := fixture{Status: r.code, Headers: h}
	if len(r.body) > 0 {
		var b any
		if err := json.Unmarshal(r.body, &b); err == nil {
			f.Body = normalise(b, "")
		} else {
			s := string(r.body)
			f.RawBody = &s
		}
	}
	return f
}

// shape is the type skeleton of a JSON value (keys, nesting, JSON types, nulls).
func shape(v any) any {
	switch x := v.(type) {
	case nil:
		return "null"
	case map[string]any:
		out := map[string]any{}
		for k, e := range x {
			out[k] = shape(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = shape(e)
		}
		return out
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "bool"
	}
	return fmt.Sprintf("%T", v)
}

func TestGoldenJSONShapes(t *testing.T) {
	files, err := filepath.Glob("testdata/*.json")
	require.NoError(t, err)
	require.NotEmpty(t, files, "run tools/dev/record-wr-fixtures.ts")
	want := map[string]fixture{}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		require.NoError(t, err)
		var fx fixture
		require.NoError(t, json.Unmarshal(raw, &fx))
		want[fx.Name] = fx
	}

	e := startEnv(t)
	got := map[string]*resp{}
	var a *app
	fresh := func(pgState string, over func(*Deps), mods ...func(*store.WrCfg)) {
		if a != nil {
			a.close(t)
		}
		e.seed(t, pgState, mods...)
		a = e.makeApp(t, over)
	}
	rec := func(name string, r *resp) { got[name] = r }
	called := func() caller { return e.joinCalled(t, a) }

	// ---------- status / jwks ----------
	fresh("", nil)
	cfg, err := e.st.ReadCfg(bg)
	require.NoError(t, err)
	st := controller.BuildStatus(*cfg, controller.StatusCounts{Serving: 5, Issued: 9, AdvancePerSec: 1.25},
		[]adapters.EventAvailability{{EventID: "e1", Slug: "s", Title: "T", Status: "ON_SALE"}}, time.Now().UnixMilli(), "main")
	stb, _ := json.Marshal(st)
	require.NoError(t, e.rdb.Set(bg, e.k.Status, stb, 0).Err())
	rec("status_active", a.do("GET", "/wr/v1/status", nil, nil))
	fresh("", nil)
	_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED'`)
	require.NoError(t, err)
	rec("status_off", a.do("GET", "/wr/v1/status", nil, nil))
	fresh("", nil)
	rec("status_recovering", a.do("GET", "/wr/v1/status", nil, nil))
	rec("jwks", a.do("GET", "/wr/v1/.well-known/jwks.json", nil, nil))

	// ---------- join / me / redeem / leave ----------
	fresh("", nil)
	{
		_, auth := e.token(t)
		rec("join_waiting", a.join(auth, nil))
		rec("me_waiting", a.me(auth))
		rec("leave", a.do("DELETE", "/wr/v1/me", nil, authH(auth)))
		rec("me_abandoned", a.me(auth))
	}
	{
		c := called()
		rec("redeem_ok", a.redeem(c.auth, map[string]any{"ticket": c.ticket}))
		rec("redeem_again", a.redeem(c.auth, map[string]any{"ticket": c.ticket}))
		rec("join_admitted", a.join(c.auth, map[string]any{"existingTicket": c.ticket}))
		rec("me_admitted", a.me(c.auth))
		require.NoError(t, e.rdb.HSet(bg, e.k.Entry(c.cid), "admExp", time.Now().UnixMilli()-1000).Err())
		rec("me_used_up", a.me(c.auth))
	}
	fresh("PREQUEUE", nil, withState(core.StatePrequeue))
	{
		_, auth := e.token(t)
		rec("join_pre", a.join(auth, nil))
		rec("me_pre", a.me(auth))
	}

	// ---------- errors ----------
	fresh("", nil)
	rec("err_unauthenticated", a.me(""))
	rec("err_unauthenticated_join", a.do("POST", "/wr/v1/join", map[string]any{}, nil))
	{
		_, auth := e.token(t)
		rec("err_bot_check_failed", a.join(auth, map[string]any{}))
		for range 4 {
			a.join(auth, map[string]any{})
		}
		rec("err_rate_limited", a.join(auth, nil))
	}
	pv := false
	_, unverified := e.idp.token(t, tokenOpts{phoneVerified: &pv})
	rec("err_phone_not_verified", a.join(unverified, nil))
	_, blocked := e.idp.token(t, tokenOpts{blocked: true})
	rec("err_account_blocked", a.join(blocked, nil))
	{
		cid, auth := e.token(t)
		e.revokeCid(t, cid)
		rec("err_revoked", a.join(auth, nil))
		rec("err_me_revoked", a.me(auth))
	}
	{
		_, auth := e.token(t)
		rec("err_me_no_entry", a.me(auth))
		ucid, uauth := e.token(t)
		rec("err_redeem_no_entry", a.redeem(uauth, map[string]any{"ticket": e.ticketFor(t, ucid, i64(1), ticketOver{})}))
	}
	{
		cid, auth := e.token(t)
		j := a.join(auth, nil).json(t)
		jt, jseq := j["ticket"].(string), int64(j["seq"].(float64))
		rec("err_ticket_invalid", a.redeem(auth, map[string]any{"ticket": "x.y"}))
		rec("err_not_yet", a.redeem(auth, map[string]any{"ticket": jt}))
		e.setServing(t, jseq)
		rec("err_ticket_stale", a.redeem(auth, map[string]any{"ticket": e.ticketFor(t, cid, i64(jseq+1000), ticketOver{})}))
		e.patchCfg(t, "hardPause", "1")
		rec("err_paused", a.redeem(auth, map[string]any{"ticket": jt}))
		e.patchCfg(t, "hardPause", "0")
		require.NoError(t, e.rdb.HSet(bg, e.k.Bucket1, "tokens", "0", "ts", time.Now().UnixMilli()+60_000).Err())
		rec("err_busy", a.redeem(auth, map[string]any{"ticket": jt}))
		require.NoError(t, e.rdb.Del(bg, e.k.Bucket1).Err())
		e.putEntry(t, cid, store.Entry{Seq: &jseq, Status: core.EntryWaiting, FirstTryAt: i64(700_000)})
		e.addPassed(t, 0, jseq)
		rec("err_ticket_expired", a.redeem(auth, map[string]any{"ticket": jt}))
	}
	{
		c := called()
		a.st.redeem = func(_ context.Context, _ string, _ int64, _ string) (store.RedeemOutcome, error) {
			return store.RedeemOutcome{}, fmt.Errorf("boom")
		}
		rec("err_internal", a.redeem(c.auth, map[string]any{"ticket": c.ticket}))
		a.st.redeem = nil
	}
	for _, s := range []struct {
		state core.WrState
		name  string
	}{{core.StateOff, "err_off"}, {core.StateDraining, "err_closed"}, {core.StateRecovering, "err_recovering_state"}} {
		fresh("", nil, withState(s.state))
		_, auth := e.token(t)
		rec(s.name, a.join(auth, nil))
	}
	fresh("", nil)
	require.NoError(t, e.rdb.Del(bg, e.k.Cfg).Err())
	{
		_, auth := e.token(t)
		rec("err_recovering", a.join(auth, nil))
	}

	// ---------- framework behaviour ----------
	fresh("", nil)
	_, auth := e.token(t)
	jsonH := authH(auth, "content-type", "application/json")
	rec("err_not_found", a.do("GET", "/nope", nil, nil))
	rec("err_method_not_found", a.do("PUT", "/wr/v1/join", nil, authH(auth)))
	rec("err_bad_json", a.do("POST", "/wr/v1/join", `{"x":`, jsonH))
	rec("err_empty_json", a.do("POST", "/wr/v1/join", "", jsonH))
	rec("err_unsupported_media", a.do("POST", "/wr/v1/join", "<x/>", authH(auth, "content-type", "application/xml")))
	big, _ := json.Marshal(map[string]string{"pad": strings.Repeat("x", 17*1024)})
	rec("err_body_too_large", a.do("POST", "/wr/v1/join", big, jsonH))
	rec("join_text_plain", a.do("POST", "/wr/v1/join", "hello", authH(auth, "content-type", "text/plain")))
	rec("join_no_body", a.do("POST", "/wr/v1/join", nil, authH(auth)))

	// ---------- internal ----------
	rec("internal_health", a.do("POST", "/internal/dev/health", map[string]any{"holdP95Ms": 900, "pgCpu": 40, "api5xxPct": 0.5}, nil))
	rec("err_internal_health_bad", a.do("POST", "/internal/dev/health", map[string]any{"holdP95Ms": "x"}, nil))
	rec("internal_events_unauth", a.do("POST", "/internal/redis-events", map[string]any{"type": "FAILOVER"}, nil))
	itok := map[string]string{"x-internal-token": "itok"}
	rec("internal_events_accepted", a.do("POST", "/internal/redis-events", map[string]any{"type": "REBOOT"}, itok))
	fo, _ := json.Marshal(map[string]string{"ElastiCache:FailoverComplete": "x"})
	sns, _ := json.Marshal(map[string]any{"Type": "Notification", "Message": string(fo)})
	rec("internal_events_sns_text", a.do("POST", "/internal/redis-events", string(sns),
		map[string]string{"x-internal-token": "itok", "content-type": "text/plain; charset=UTF-8"}))
	sc, _ := json.Marshal(map[string]string{"ElastiCache:SnapshotComplete": "x"})
	rec("internal_events_ignored", a.do("POST", "/internal/redis-events", map[string]any{"Type": "Notification", "Message": string(sc)}, itok))
	a.close(t)
	a = e.makeApp(t, func(d *Deps) { d.NodeEnv = "production" })
	rec("err_dev_health_production", a.do("POST", "/internal/dev/health", map[string]any{"holdP95Ms": 1, "pgCpu": 1, "api5xxPct": 0}, nil))

	// ---------- compare ----------
	names := make([]string, 0, len(want))
	for n := range want {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		t.Run(n, func(t *testing.T) {
			r, ok := got[n]
			require.True(t, ok, "no Go scenario for fixture %s", n)
			g, w := recordGo(r), want[n]
			require.Equal(t, w.Status, g.Status, "status; body %s", r.body)
			require.Equal(t, w.Headers, g.Headers, "headers")
			require.Equal(t, shape(w.Body), shape(g.Body), "JSON shape; body %s", r.body)
			require.Equal(t, w.Body, g.Body, "normalised body; body %s", r.body)
			require.Equal(t, w.RawBody, g.RawBody, "raw body")
		})
	}
	for n := range got {
		_, ok := want[n]
		require.True(t, ok, "Go scenario %s has no fixture", n)
	}
}
