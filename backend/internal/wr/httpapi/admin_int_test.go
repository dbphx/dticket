//go:build int

package httpapi

// Port of apps/queue/test/admin/admin.int.test.ts: spec 06 §7.7 admin API (served by queue-http under
// /admin/v1/waiting-room, see internal/wr/admin), §8.2 flags and the revocation flow, through the
// server against real Redis + PG. It lives in package httpapi to share the http int-test env.
//
// "flag evaluation never blocks join: a Redis index failure still answers 200" is not repeated here: it
// involves no admin route and is TestFlags' second case (flags_int_test.go).

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/dticket/backend/internal/blocklist"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/admin"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

const adminBase = "/admin/v1/waiting-room/sessions"

var adminStaff = uuid.NewString()

func staffH() map[string]string { return map[string]string{"x-dev-staff": adminStaff} }

func (a *app) api(method, url string, payload any) *resp { return a.do(method, url, payload, staffH()) }

func (a *app) action(id, name string, body any) *resp {
	if body == nil {
		body = map[string]any{}
	}
	return a.api("POST", adminBase+"/"+id+"/actions/"+name, body)
}

// create posts a session opening in 1 h (rate 70) merged with over; it must answer 201.
func (a *app) create(t *testing.T, over map[string]any) map[string]any {
	t.Helper()
	body := map[string]any{"opensAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano), "rate": 70}
	for k, v := range over {
		body[k] = v
	}
	r := a.api("POST", adminBase, body)
	require.Equal(t, 201, r.code, string(r.body))
	return r.json(t)
}

func sid(m map[string]any) string { return m["id"].(string) }

func (e *env) pgSession(t *testing.T, id string) *pg.SessionRow {
	t.Helper()
	s, err := e.repo.SessionByID(bg, id)
	require.NoError(t, err)
	require.NotNil(t, s)
	return s
}

func (e *env) setState(t *testing.T, id, state string) {
	t.Helper()
	_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = $2 WHERE id = $1`, id, state)
	require.NoError(t, err)
}

// setCfg is the TS h.setCfg: a full cfg (defaults + mod) and the ceiling.
func (e *env) setCfg(t *testing.T, mod func(*store.WrCfg), ceiling int64) {
	t.Helper()
	c := defaultCfg()
	if mod != nil {
		mod(&c)
	}
	require.NoError(t, e.rdb.HSet(bg, e.k.Cfg, store.CfgToHash(c)).Err())
	require.NoError(t, e.rdb.Set(bg, e.k.Ceiling, ceiling, 0).Err())
}

type auditRow struct {
	actor, action, target string
	details               map[string]any
}

func (e *env) audits(t *testing.T, action string) []auditRow {
	t.Helper()
	q := `SELECT actor::text, action, target, details FROM audit_log`
	args := []any{}
	if action != "" {
		q += ` WHERE action = $1`
		args = append(args, action)
	}
	rows, err := e.pool.Query(bg, q+` ORDER BY created_at`, args...)
	require.NoError(t, err)
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		var raw []byte
		require.NoError(t, rows.Scan(&r.actor, &r.action, &r.target, &raw))
		require.NoError(t, json.Unmarshal(raw, &r.details))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

func (e *env) redisNowMs(t *testing.T) int64 {
	t.Helper()
	tm, err := e.rdb.Time(bg).Result()
	require.NoError(t, err)
	return tm.UnixMilli()
}

// downAdminRepo fails the admin's PG reads while down is set (TS: vi.spyOn(repo.pool, 'query')).
type downAdminRepo struct {
	*pg.Repo
	down atomic.Bool
}

var errPoolTimeout = errors.New("timeout exceeded when trying to connect")

func (r *downAdminRepo) SessionByID(ctx context.Context, id string) (*pg.SessionRow, error) {
	if r.down.Load() {
		return nil, errPoolTimeout
	}
	return r.Repo.SessionByID(ctx, id)
}

func (r *downAdminRepo) OpenFlagCount(ctx context.Context, sid string) (int, error) {
	if r.down.Load() {
		return 0, errPoolTimeout
	}
	return r.Repo.OpenFlagCount(ctx, sid)
}

func TestAdmin(t *testing.T) {
	e := startEnv(t)
	run := func(name string, fn func(t *testing.T, a *app)) {
		t.Run(name, func(t *testing.T) {
			e.reset(t)
			fn(t, e.makeApp(t, nil))
		})
	}

	// ---------- auth ----------

	run("missing or invalid X-Dev-Staff → 401 on every route", func(t *testing.T, a *app) {
		for _, mu := range [][2]string{{"GET", adminBase}, {"POST", adminBase}, {"GET", adminBase + "/" + uuid.NewString() + "/live"}} {
			var body any
			if mu[0] == "POST" {
				body = map[string]any{}
			}
			require.Equal(t, 401, a.do(mu[0], mu[1], body, map[string]string{}).code, mu[1])
			require.Equal(t, 401, a.do(mu[0], mu[1], body, map[string]string{"x-dev-staff": "nope"}).code, mu[1])
		}
	})

	// ---------- gating (M4) ----------

	run("ADMIN_ENABLED=false, or production without it, does not register the admin routes", func(t *testing.T, a *app) {
		off, on := false, true
		a = e.makeApp(t, func(d *Deps) { d.AdminEnabled = &off })
		require.Equal(t, 404, a.api("GET", adminBase, nil).code)
		a = e.makeApp(t, func(d *Deps) { d.NodeEnv = "production" })
		require.Equal(t, 404, a.api("GET", adminBase, nil).code)
		a = e.makeApp(t, func(d *Deps) { d.NodeEnv = "production"; d.AdminEnabled = &on })
		require.Equal(t, 200, a.api("GET", adminBase, nil).code)
	})

	// ---------- sessions ----------

	run("create: prequeueAt defaults to opensAt − 15 min, epoch = max+1, burst/maxActive NULL, audited", func(t *testing.T, a *app) {
		s := a.create(t, nil)
		require.Equal(t, "SCHEDULED", s["state"])
		opens, err := time.Parse(time.RFC3339, s["opensAt"].(string))
		require.NoError(t, err)
		pre, err := time.Parse(time.RFC3339, s["prequeueAt"].(string))
		require.NoError(t, err)
		require.Equal(t, 15*time.Minute, opens.Sub(pre))
		row := e.pgSession(t, sid(s))
		require.Nil(t, row.Burst)
		require.Nil(t, row.MaxActive)
		require.Equal(t, 70, row.Rate)
		require.Equal(t, adminStaff, row.CreatedBy)
		e.setState(t, sid(s), "ENDED")
		s2 := a.create(t, map[string]any{"burst": 10, "maxActive": 99})
		require.Equal(t, s["epoch"].(float64)+1, s2["epoch"])
		row2 := e.pgSession(t, sid(s2))
		require.Equal(t, 10, *row2.Burst)
		require.Equal(t, 99, *row2.MaxActive)
		rows := e.audits(t, "WR_SESSION_CREATE")
		require.Len(t, rows, 2)
		require.Equal(t, adminStaff, rows[0].actor)
		require.Equal(t, sid(s), rows[0].target)
	})

	run("create: 409 while a live session exists; 400 when rate is outside 1..2000", func(t *testing.T, a *app) {
		a.create(t, nil)
		r := a.api("POST", adminBase, map[string]any{"opensAt": time.Now().Add(time.Hour).Format(time.RFC3339)})
		require.Equal(t, 409, r.code)
		require.Equal(t, "CONFLICT", r.errCode(t))
		for _, rate := range []float64{0, 2001, 1.5} {
			e.reset(t)
			r := a.api("POST", adminBase, map[string]any{"opensAt": time.Now().Add(time.Hour).Format(time.RFC3339), "rate": rate})
			require.Equal(t, 400, r.code, rate)
		}
	})

	run("list and get", func(t *testing.T, a *app) {
		s := a.create(t, nil)
		l := a.api("GET", adminBase, nil)
		require.Equal(t, 200, l.code)
		var ids []string
		for _, x := range l.json(t)["sessions"].([]any) {
			ids = append(ids, x.(map[string]any)["id"].(string))
		}
		require.Equal(t, []string{sid(s)}, ids)
		require.Equal(t, sid(s), a.api("GET", adminBase+"/"+sid(s), nil).json(t)["id"])
		require.Equal(t, 404, a.api("GET", adminBase+"/"+uuid.NewString(), nil).code)
	})

	run("an event's session lives in the event's queue; one live per queue; list filters by eventId", func(t *testing.T, a *app) {
		ea, eb := uuid.NewString(), uuid.NewString()
		sa := a.create(t, map[string]any{"eventId": ea})
		sb := a.create(t, map[string]any{"eventId": eb})
		sm := a.create(t, nil)
		require.Equal(t, ea, e.pgSession(t, sid(sa)).QueueID)
		require.Equal(t, eb, e.pgSession(t, sid(sb)).QueueID)
		require.Equal(t, "main", e.pgSession(t, sid(sm)).QueueID)
		r := a.api("POST", adminBase, map[string]any{"opensAt": time.Now().Add(time.Hour).Format(time.RFC3339), "eventId": ea})
		require.Equal(t, 409, r.code)
		var ids []string
		for _, x := range a.api("GET", adminBase+"?eventId="+ea, nil).json(t)["sessions"].([]any) {
			ids = append(ids, x.(map[string]any)["id"].(string))
		}
		require.Equal(t, []string{sid(sa)}, ids)
		require.Len(t, a.api("GET", adminBase, nil).json(t)["sessions"], 3)
		require.Equal(t, 400, a.api("GET", adminBase+"?eventId=nope", nil).code)
		// ?queueId=main: main's sessions only (the admin warns before an event session while main is live)
		ids = nil
		for _, x := range a.api("GET", adminBase+"?queueId=main", nil).json(t)["sessions"].([]any) {
			ids = append(ids, x.(map[string]any)["id"].(string))
		}
		require.Equal(t, []string{sid(sm)}, ids)
		require.Len(t, a.api("GET", adminBase+"?queueId="+eb, nil).json(t)["sessions"], 1)
		require.Equal(t, 400, a.api("GET", adminBase+"?queueId=MAIN", nil).code)
	})

	run("Review#3: editing opensAt/prequeueAt after PREQUEUE → 409", func(t *testing.T, a *app) {
		s := a.create(t, nil)
		later := time.Now().Add(120 * time.Minute).UTC().Format(time.RFC3339Nano)
		require.Equal(t, 200, a.api("PATCH", adminBase+"/"+sid(s), map[string]any{"opensAt": later}).code)
		e.setState(t, sid(s), "PREQUEUE")
		require.Equal(t, 409, a.api("PATCH", adminBase+"/"+sid(s), map[string]any{"opensAt": later}).code)
		require.Equal(t, 409, a.api("PATCH", adminBase+"/"+sid(s), map[string]any{"prequeueAt": later}).code)
		// other fields are still editable
		require.Equal(t, 200, a.api("PATCH", adminBase+"/"+sid(s), map[string]any{"messageVi": "Sắp mở"}).code)
	})

	run("rate change > ±50% requires confirm=true", func(t *testing.T, a *app) {
		s := a.create(t, map[string]any{"rate": 100})
		u := adminBase + "/" + sid(s)
		r := a.api("PATCH", u, map[string]any{"rate": 151})
		require.Equal(t, 409, r.code)
		require.Equal(t, true, r.errDetails(t)["requiresConfirm"])
		require.Equal(t, 409, a.api("PATCH", u, map[string]any{"rate": 49}).code)
		require.Equal(t, 200, a.api("PATCH", u, map[string]any{"rate": 150}).code)
		require.Equal(t, 200, a.api("PATCH", u, map[string]any{"rate": 300, "confirm": true}).code)
		require.Equal(t, 300, e.pgSession(t, sid(s)).Rate)
	})

	run("patch: allowed fields only, bumps updated_at, burst/maxActive stay derived (NULL)", func(t *testing.T, a *app) {
		s := a.create(t, nil)
		u := adminBase + "/" + sid(s)
		before := e.pgSession(t, sid(s)).UpdatedAt
		time.Sleep(5 * time.Millisecond)
		r := a.api("PATCH", u, map[string]any{
			"rate": 80, "holdRate": 120, "holdBudget": 4, "autoBrake": false, "turnstileMode": "strict",
			"messageVi": "vi", "messageEn": "en", "closesAt": time.Now().Add(300 * time.Minute).UTC().Format(time.RFC3339Nano),
		})
		require.Equal(t, 200, r.code, string(r.body))
		row := e.pgSession(t, sid(s))
		require.Equal(t, 80, row.Rate)
		require.Equal(t, 120, row.HoldRate)
		require.Equal(t, 4, row.HoldBudget)
		require.False(t, row.AutoBrake)
		require.Equal(t, "strict", row.TurnstileMode)
		require.Equal(t, "vi", *row.MessageVi)
		require.Equal(t, "en", *row.MessageEn)
		require.Nil(t, row.Burst)
		require.Nil(t, row.MaxActive)
		require.True(t, row.UpdatedAt.After(before))
		require.Equal(t, 400, a.api("PATCH", u, map[string]any{"state": "ACTIVE"}).code)
		require.Equal(t, 400, a.api("PATCH", u, map[string]any{"epoch": 9}).code)
		require.Len(t, e.audits(t, "WR_SESSION_PATCH"), 1)
	})

	// ---------- actions ----------

	run("state actions write PG only (CAS on the from-state) and are audited", func(t *testing.T, a *app) {
		s := a.create(t, nil)
		id := sid(s)
		cfgBefore, err := e.rdb.HGetAll(bg, e.k.Cfg).Result()
		require.NoError(t, err)
		require.Equal(t, 409, a.action(id, "pause", nil).code) // SCHEDULED cannot pause
		r := a.action(id, "open-prequeue", nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, "PREQUEUE", r.json(t)["state"])
		require.Equal(t, "OPENING", a.action(id, "open", nil).json(t)["state"])
		e.setState(t, id, "ACTIVE")
		require.Equal(t, "PAUSED", a.action(id, "pause", nil).json(t)["state"])
		require.Equal(t, "ACTIVE", a.action(id, "resume", nil).json(t)["state"])
		m := a.action(id, "hard-pause", nil).json(t)
		require.Equal(t, "PAUSED", m["state"])
		require.Equal(t, true, m["hardPause"])
		m = a.action(id, "resume", nil).json(t)
		require.Equal(t, "ACTIVE", m["state"])
		require.Equal(t, false, m["hardPause"])
		require.NotNil(t, e.pgSession(t, id).HardPauseClearedAt)
		require.Equal(t, "DRAINING", a.action(id, "drain", nil).json(t)["state"])
		require.Equal(t, 400, a.action(id, "bogus", nil).code)
		// Redis untouched: the controller applies PG on its next tick
		cfgAfter, err := e.rdb.HGetAll(bg, e.k.Cfg).Result()
		require.NoError(t, err)
		require.Equal(t, cfgBefore, cfgAfter)
		var acts []string
		for _, x := range e.audits(t, "") {
			acts = append(acts, x.action)
			require.Equal(t, adminStaff, x.actor)
		}
		require.Equal(t, []string{"WR_SESSION_CREATE", "WR_OPEN_PREQUEUE", "WR_OPEN", "WR_PAUSE", "WR_RESUME",
			"WR_HARD_PAUSE", "WR_RESUME", "WR_DRAIN"}, acts)
	})

	run("M3: resume reports writerLagMs and refuses (409 CAUSE_PERSISTS) while it is still > 30 s, unless force", func(t *testing.T, a *app) {
		id := sid(a.create(t, nil))
		e.setState(t, id, "ACTIVE")
		a.action(id, "hard-pause", nil)
		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "h1", "45000:"+itoa(time.Now().UnixMilli())).Err())
		r := a.action(id, "resume", nil)
		require.Equal(t, 409, r.code)
		require.Equal(t, "CAUSE_PERSISTS", r.errDetails(t)["reason"])
		require.EqualValues(t, 45000, r.errDetails(t)["writerLagMs"])
		require.True(t, e.pgSession(t, id).HardPause)
		r = a.action(id, "resume", map[string]any{"force": true})
		require.Equal(t, 200, r.code)
		m := r.json(t)
		require.Equal(t, "ACTIVE", m["state"])
		require.Equal(t, false, m["hardPause"])
		require.EqualValues(t, 45000, m["writerLagMs"])
		// M2: the resume stamp is Redis TIME (the clock autoHardPausedAt uses)
		cleared := e.pgSession(t, id).HardPauseClearedAt.UnixMilli()
		require.Less(t, abs(e.redisNowMs(t)-cleared), int64(2_000))
		require.NoError(t, e.rdb.Del(bg, e.k.WriterLag).Err())
		a.action(id, "hard-pause", nil)
		r = a.action(id, "resume", nil)
		require.Equal(t, 200, r.code)
		require.EqualValues(t, 0, r.json(t)["writerLagMs"])
	})

	run("GO-API-136: GET session carries the health block — manual pause, automatic pause with its auto-resume window", func(t *testing.T, a *app) {
		id := sid(a.create(t, nil))
		e.setState(t, id, "ACTIVE")
		h := a.api("GET", adminBase+"/"+id, nil).json(t)["health"].(map[string]any)
		require.Equal(t, "unknown", h["pg"], "no controller report yet")
		require.Equal(t, "ok", h["redis"])
		require.Nil(t, h["hardPause"])
		require.Nil(t, h["autoResume"])

		a.action(id, "hard-pause", nil)
		h = a.api("GET", adminBase+"/"+id, nil).json(t)["health"].(map[string]any)
		hp := h["hardPause"].(map[string]any)
		require.Equal(t, true, hp["on"])
		require.Equal(t, false, hp["auto"])
		require.Equal(t, "MANUAL", hp["reason"])
		require.NotNil(t, hp["since"])
		a.action(id, "resume", nil)
		row := e.pgSession(t, id)
		require.False(t, row.HardPause)
		require.Nil(t, row.HardPauseReason)

		// the controller's automatic pause (PersistAutoHardPause) and its leader report with a healthy window
		_, err := e.repo.PersistAutoHardPause(bg, id, time.Now().Add(time.Second), "PG_UNWRITABLE")
		require.NoError(t, err)
		since, resumes := time.Now().UnixMilli(), time.Now().Add(time.Minute).UnixMilli()
		require.NoError(t, e.st.WriteQueueHealth(bg, store.QueueHealth{AtMs: since, Pg: "ok", AutoResumeAfterS: 60,
			HealthySinceMs: &since, ResumesAtMs: &resumes}))
		h = a.api("GET", adminBase+"/"+id, nil).json(t)["health"].(map[string]any)
		require.Equal(t, "ok", h["pg"])
		hp = h["hardPause"].(map[string]any)
		require.Equal(t, true, hp["auto"])
		require.Equal(t, "PG_UNWRITABLE", hp["reason"])
		ar := h["autoResume"].(map[string]any)
		require.Equal(t, time.UnixMilli(resumes).UTC().Format("2006-01-02T15:04:05.000Z"), ar["resumesAt"])

		// the admin resume still works on an automatic pause, and clears who paused it
		require.Equal(t, 200, a.action(id, "resume", nil).code)
		row = e.pgSession(t, id)
		require.False(t, row.HardPause)
		require.False(t, row.HardPauseAuto)
	})

	run("open-prequeue / open pull prequeueAt / opensAt forward to now", func(t *testing.T, a *app) {
		// the stamps are Redis TIME (Service.redisNow): compare on that clock, not this host's
		id := sid(a.create(t, nil))
		t0 := e.redisNowMs(t)
		a.action(id, "open-prequeue", nil)
		require.LessOrEqual(t, e.pgSession(t, id).PrequeueAt.UnixMilli(), e.redisNowMs(t))
		a.action(id, "open", nil)
		row := e.pgSession(t, id)
		require.GreaterOrEqual(t, row.OpensAt.UnixMilli(), t0)
		require.LessOrEqual(t, row.OpensAt.UnixMilli(), e.redisNowMs(t))
	})

	run("end with queued users requires force and reason", func(t *testing.T, a *app) {
		id := sid(a.create(t, nil))
		e.setState(t, id, "ACTIVE")
		e.setCfg(t, func(c *store.WrCfg) { c.SessionID, c.State = id, core.StateActive }, 1_000_000)
		e.setNum(t, e.k.Issued, 10)
		e.setServing(t, 4)
		r := a.action(id, "end", nil)
		require.Equal(t, 409, r.code)
		require.EqualValues(t, 6, r.errDetails(t)["waiting"])
		require.Equal(t, true, r.errDetails(t)["requiresForce"])
		require.Equal(t, 409, a.action(id, "end", map[string]any{"force": true}).code) // reason required
		r = a.action(id, "end", map[string]any{"force": true, "reason": "sold out"})
		require.Equal(t, 200, r.code)
		require.Equal(t, "ENDED", r.json(t)["state"])
		rows := e.audits(t, "WR_END")
		require.Len(t, rows, 1)
		d := rows[0].details
		require.Equal(t, true, d["force"])
		require.Equal(t, "sold out", d["reason"])
		require.EqualValues(t, 6, d["waiting"])
		require.EqualValues(t, 0, d["pre"])
	})

	run("end with a non-empty pre-queue also requires force; an empty queue ends directly", func(t *testing.T, a *app) {
		id := sid(a.create(t, nil))
		e.setState(t, id, "PREQUEUE")
		e.setCfg(t, func(c *store.WrCfg) { c.SessionID, c.State = id, core.StatePrequeue }, 1_000_000)
		require.NoError(t, e.rdb.SAdd(bg, e.k.Pre, "c1").Err())
		require.Equal(t, 409, a.action(id, "end", nil).code)
		require.NoError(t, e.rdb.Del(bg, e.k.Pre).Err())
		require.Equal(t, 200, a.action(id, "end", nil).code)
	})

	// ---------- revoke (§7.7) ----------

	type admitted struct{ cid, auth, jti string }
	liveAdmitted := func(t *testing.T, id string) admitted {
		cid, auth := e.token(t)
		jti := uuid.NewString()
		exp := time.Now().Add(600 * time.Second)
		require.NoError(t, e.repo.InsertAdmission(bg, pg.AdmissionRow{JTI: jti, SessionID: id, CustomerID: cid, Seq: 3,
			KID: "wra-1", Token: "jwt", RedeemedAt: time.Now(), ExpiresAt: exp}))
		seq, expMs, jwt := int64(3), exp.UnixMilli(), "jwt"
		e.putEntry(t, cid, store.Entry{Seq: &seq, Status: core.EntryAdmitted, Jti: &jti, AdmExp: &expMs, AdmJwt: &jwt})
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Active, redis.Z{Score: float64(expMs), Member: jti}).Err())
		return admitted{cid, auth, jti}
	}

	run("revoke: writes PG synchronously, sets rvc/rv, entry REVOKED, ZREM active; guard rejects token", func(t *testing.T, a *app) {
		id := sid(a.create(t, nil))
		e.setState(t, id, "ACTIVE")
		e.setCfg(t, func(c *store.WrCfg) { c.SessionID, c.State = id, core.StateActive }, 1_000_000)
		x := liveAdmitted(t, id)
		_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_flag (id, session_id, customer_id, rule, score, details) VALUES ($1,$2,$3,'DEVICE_FANOUT',50,'{}')`,
			uuid.NewString(), id, x.cid)
		require.NoError(t, err)

		r := a.api("POST", adminBase+"/"+id+"/revoke", map[string]any{"customerIds": []string{x.cid}, "reason": "bot ring"})
		require.Equal(t, 200, r.code, string(r.body))
		require.EqualValues(t, 1, r.json(t)["revoked"])

		var cid, reason, by string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT customer_id::text, reason, by_staff::text FROM waiting_room_revocation WHERE session_id = $1`, id).
			Scan(&cid, &reason, &by))
		require.Equal(t, []string{x.cid, "bot ring", adminStaff}, []string{cid, reason, by})
		var revokedAt *time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT revoked_at FROM waiting_room_admission WHERE jti = $1`, x.jti).Scan(&revokedAt))
		require.NotNil(t, revokedAt)
		var flagStatus string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT status FROM waiting_room_flag WHERE customer_id = $1`, x.cid).Scan(&flagStatus))
		require.Equal(t, "REVOKED", flagStatus)

		rvcTTL := e.rdb.PTTL(bg, e.k.RvCid(x.cid)).Val()
		require.Greater(t, rvcTTL, 86_000_000*time.Millisecond)
		require.LessOrEqual(t, rvcTTL, 86_400_000*time.Millisecond)
		rvTTL := e.rdb.PTTL(bg, e.k.RvJti(x.jti)).Val()
		require.Greater(t, rvTTL, 590_000*time.Millisecond)
		require.LessOrEqual(t, rvTTL, 600_000*time.Millisecond)
		require.Equal(t, core.EntryRevoked, e.entry(t, x.cid).Status)
		require.ErrorIs(t, e.rdb.ZScore(bg, e.k.Active, x.jti).Err(), redis.Nil)
		rows := e.audits(t, "WR_REVOKE")
		require.Len(t, rows, 1)
		require.Equal(t, adminStaff, rows[0].actor)
		require.Equal(t, id, rows[0].target)
		require.Equal(t, []any{x.cid}, rows[0].details["customerIds"])
		require.Equal(t, "bot ring", rows[0].details["reason"])

		// the guard (spec §7.9 step 4) checks rv:{jti} / rvc:{sub}: both are set
		require.EqualValues(t, 2, e.rdb.Exists(bg, e.k.RvJti(x.jti), e.k.RvCid(x.cid)).Val())
	})

	run("a revoked customer gets 403 WR_REVOKED on join, redeem and me", func(t *testing.T, a *app) {
		s := a.create(t, nil)
		id := sid(s)
		ep := int64(s["epoch"].(float64))
		e.setState(t, id, "ACTIVE")
		e.setCfg(t, func(c *store.WrCfg) { c.SessionID, c.State, c.Epoch = id, core.StateActive, ep }, 1_000_000)
		x := liveAdmitted(t, id)
		// a customer who never joined (no entry) is revoked too
		ycid, yauth := e.token(t)
		r := a.api("POST", adminBase+"/"+id+"/revoke", map[string]any{"customerIds": []string{x.cid, ycid}, "reason": "r"})
		require.Equal(t, 200, r.code, string(r.body))
		for _, who := range [][2]string{{x.cid, x.auth}, {ycid, yauth}} {
			ticket := e.ticketFor(t, who[0], i64(3), ticketOver{ep: &ep})
			j := a.join(who[1], map[string]any{"turnstileToken": "pass", "existingTicket": ticket})
			require.Equal(t, 403, j.code)
			require.Equal(t, "WR_REVOKED", j.errCode(t))
			rd := a.redeem(who[1], map[string]any{"ticket": ticket})
			require.Equal(t, 403, rd.code)
			require.Equal(t, "WR_REVOKED", rd.errCode(t))
			me := a.me(who[1], "x-queue-ticket", ticket)
			require.Equal(t, 403, me.code)
			require.Equal(t, "WR_REVOKED", me.errCode(t))
		}
	})

	// round 3: blocking a customer takes effect at once (the access token says blocked=false for up to
	// 15 min): customer.status locked, identity sessions revoked (no refresh), and in the live session the
	// customer revocation (rvc + waiting_room_revocation) so the queue and the guard refuse now
	run("block customer: locked in PG, sessions revoked, revoked in the live session, queue refuses at once", func(t *testing.T, a *app) {
		s := a.create(t, nil)
		id := sid(s)
		ep := int64(s["epoch"].(float64))
		e.setState(t, id, "ACTIVE")
		e.setCfg(t, func(c *store.WrCfg) { c.SessionID, c.State, c.Epoch = id, core.StateActive, ep }, 1_000_000)
		x := liveAdmitted(t, id)
		_, err := e.pool.Exec(bg, `INSERT INTO identity.customer (id, email) VALUES ($1, $2)`, x.cid, x.cid+"@x.vn")
		require.NoError(t, err)
		_, err = e.pool.Exec(bg, `INSERT INTO identity.session (subject_type, subject_id, family_id, refresh_token_hash, auth_method, expires_at, absolute_expires_at)
			VALUES ('customer', $1, gen_random_uuid(), decode(md5(random()::text), 'hex'), 'otp_email', now() + interval '1 day', now() + interval '30 days')`, x.cid)
		require.NoError(t, err)

		r := a.api("POST", "/admin/v1/waiting-room/customers/"+x.cid+"/block", map[string]any{"reason": "chargeback fraud"})
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, true, r.json(t)["locked"])
		require.Equal(t, id, r.json(t)["sessionId"])

		var status string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT status FROM identity.customer WHERE id = $1`, x.cid).Scan(&status))
		require.Equal(t, "locked", status)
		var open int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*)::int FROM identity.session WHERE subject_id = $1 AND revoked_at IS NULL`, x.cid).Scan(&open))
		require.Zero(t, open)
		require.EqualValues(t, 1, e.rdb.Exists(bg, e.k.RvCid(x.cid)).Val())
		require.EqualValues(t, 1, e.rdb.Exists(bg, blocklist.Key(x.cid)).Val(), "session-independent marker")
		require.EqualValues(t, -1, e.rdb.TTL(bg, blocklist.Key(x.cid)).Val(), "no TTL")
		require.Len(t, e.audits(t, "CUSTOMER_BLOCK"), 1)
		// the still-valid access token (blocked=false) is refused at once: the marker answers before the
		// session revocation does
		ticket := e.ticketFor(t, x.cid, i64(3), ticketOver{ep: &ep})
		j := a.join(x.auth, map[string]any{"turnstileToken": "pass", "existingTicket": ticket})
		require.Equal(t, 403, j.code)
		require.Equal(t, "ACCOUNT_BLOCKED", j.errCode(t))
		// redeem reads the marker too (round 5); the session revocation (rvc, checked above) is the second layer
		rd := a.redeem(x.auth, map[string]any{"ticket": ticket})
		require.Equal(t, 403, rd.code)
		require.Equal(t, "ACCOUNT_BLOCKED", rd.errCode(t))
		// idempotent
		require.Equal(t, 200, a.api("POST", "/admin/v1/waiting-room/customers/"+x.cid+"/block", map[string]any{"reason": "again"}).code)
	})

	// round 4: I4 (deletion_pending can be blocked, deleted cannot) and the audited unblock
	run("block works with no session and for deletion_pending; unblock restores the previous status", func(t *testing.T, a *app) {
		u := "/admin/v1/waiting-room/customers/"
		for _, st := range []string{"active", "deletion_pending"} {
			cid := uuid.NewString()
			_, err := e.pool.Exec(bg, `INSERT INTO identity.customer (id, email, status) VALUES ($1, $2, $3)`, cid, cid+"@x.vn", st)
			require.NoError(t, err)
			r := a.api("POST", u+cid+"/block", map[string]any{"reason": "fraud"})
			require.Equal(t, 200, r.code, string(r.body))
			require.Nil(t, r.json(t)["sessionId"], "no session running")
			var got string
			require.NoError(t, e.pool.QueryRow(bg, `SELECT status FROM identity.customer WHERE id = $1`, cid).Scan(&got))
			require.Equal(t, "locked", got)
			require.EqualValues(t, 1, e.rdb.Exists(bg, blocklist.Key(cid)).Val())
			// a second block keeps the status to restore
			require.Equal(t, 200, a.api("POST", u+cid+"/block", map[string]any{"reason": "again"}).code)

			r = a.api("POST", u+cid+"/unblock", map[string]any{"reason": "appeal accepted"})
			require.Equal(t, 200, r.code, string(r.body))
			require.Equal(t, false, r.json(t)["locked"])
			require.NoError(t, e.pool.QueryRow(bg, `SELECT status FROM identity.customer WHERE id = $1`, cid).Scan(&got))
			require.Equal(t, st, got)
			require.Zero(t, e.rdb.Exists(bg, blocklist.Key(cid)).Val())
			// unblock is idempotent
			require.Equal(t, 200, a.api("POST", u+cid+"/unblock", map[string]any{"reason": "again"}).code)
		}
		require.Len(t, e.audits(t, "CUSTOMER_UNBLOCK"), 4)
		gone := uuid.NewString()
		_, err := e.pool.Exec(bg, `INSERT INTO identity.customer (id, email, status) VALUES ($1, $2, 'deleted')`, gone, gone+"@x.vn")
		require.NoError(t, err)
		require.Equal(t, 404, a.api("POST", u+gone+"/block", map[string]any{"reason": "r"}).code)
		require.Equal(t, 404, a.api("POST", u+gone+"/unblock", map[string]any{"reason": "r"}).code)
		require.Equal(t, 401, a.do("POST", u+gone+"/unblock", map[string]any{"reason": "r"}, nil).code)
	})

	// N replicas (GO-API-116): an unblock that runs (on another replica) after the block's identity commit and
	// before the waiting room's own marker write must not end with the marker on an active customer (no TTL:
	// refused until the next unblock). unblockAfterBlock runs the whole unblock route right after identity's block.
	run("a block racing an unblock never leaves the marker on an active customer", func(t *testing.T, a *app) {
		var self *app
		ran := false
		self = e.makeApp(t, func(d *Deps) {
			d.Customers = &unblockAfterBlock{CustomerAdmin: d.Customers, fn: func(cid string) {
				if ran {
					return
				}
				ran = true
				r := self.api("POST", "/admin/v1/waiting-room/customers/"+cid+"/unblock", map[string]any{"reason": "appeal accepted"})
				require.Equal(t, 200, r.code, string(r.body))
			}}
		})
		cid := uuid.NewString()
		_, err := e.pool.Exec(bg, `INSERT INTO identity.customer (id, email) VALUES ($1, $2)`, cid, cid+"@x.vn")
		require.NoError(t, err)
		r := self.api("POST", "/admin/v1/waiting-room/customers/"+cid+"/block", map[string]any{"reason": "fraud"})
		require.Equal(t, 200, r.code, string(r.body))
		require.True(t, ran)
		var got string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT status FROM identity.customer WHERE id = $1`, cid).Scan(&got))
		require.Equal(t, "active", got, "the unblock committed last")
		require.Zero(t, e.rdb.Exists(bg, blocklist.Key(cid)).Val(), "no marker on an active customer")
	})

	// round 4 / M4: admin writes take application/json only (a cross-site form can send text/plain or a
	// form encoding, never JSON without a preflight); a bodyless POST still works
	run("admin writes refuse a non-JSON body with 415", func(t *testing.T, a *app) {
		cid := uuid.NewString()
		_, err := e.pool.Exec(bg, `INSERT INTO identity.customer (id, email) VALUES ($1, $2)`, cid, cid+"@x.vn")
		require.NoError(t, err)
		u := "/admin/v1/waiting-room/customers/" + cid + "/block"
		for _, ct := range []string{"text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x", ""} {
			h := staffH()
			if ct != "" {
				h["content-type"] = ct
			}
			r := a.do("POST", u, `{"reason":"csrf"}`, h)
			require.Equal(t, 415, r.code, "%q: %s", ct, r.body)
			require.Equal(t, "UNSUPPORTED_MEDIA_TYPE", r.errCode(t))
			r = a.do("POST", adminBase, `{"opensAt":1900000000000}`, h)
			require.Equal(t, 415, r.code, ct)
		}
		var st string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT status FROM identity.customer WHERE id = $1`, cid).Scan(&st))
		require.Equal(t, "active", st, "nothing was written")
		h := staffH()
		h["content-type"] = "application/json; charset=utf-8"
		require.Equal(t, 200, a.do("POST", u, `{"reason":"json"}`, h).code)
		// no body, no content type: an action without options
		id := sid(a.create(t, nil))
		require.NotEqual(t, 415, a.do("POST", adminBase+"/"+id+"/actions/pause", nil, staffH()).code)
	})

	run("block customer validates: unknown 404, bad id / reason 400, no staff 401", func(t *testing.T, a *app) {
		u := "/admin/v1/waiting-room/customers/"
		require.Equal(t, 404, a.api("POST", u+uuid.NewString()+"/block", map[string]any{"reason": "r"}).code)
		require.Equal(t, 400, a.api("POST", u+"nope/block", map[string]any{"reason": "r"}).code)
		cid := uuid.NewString()
		_, err := e.pool.Exec(bg, `INSERT INTO identity.customer (id, email) VALUES ($1, $2)`, cid, cid+"@x.vn")
		require.NoError(t, err)
		require.Equal(t, 400, a.api("POST", u+cid+"/block", map[string]any{}).code)
		require.Equal(t, 400, a.api("POST", u+cid+"/block", map[string]any{"reason": "a\x00b"}).code)
		require.Equal(t, 401, a.do("POST", u+cid+"/block", map[string]any{"reason": "r"}, nil).code)
	})

	run("revoke validates the body and the session", func(t *testing.T, a *app) {
		id := sid(a.create(t, nil))
		u := adminBase + "/" + id + "/revoke"
		require.Equal(t, 400, a.api("POST", u, map[string]any{"customerIds": []string{}, "reason": "x"}).code)
		require.Equal(t, 400, a.api("POST", u, map[string]any{"customerIds": []string{"nope"}, "reason": "x"}).code)
		require.Equal(t, 400, a.api("POST", u, map[string]any{"customerIds": []string{uuid.NewString()}}).code)
		require.Equal(t, 404, a.api("POST", adminBase+"/"+uuid.NewString()+"/revoke",
			map[string]any{"customerIds": []string{uuid.NewString()}, "reason": "x"}).code)
	})

	// ---------- flags (§8.2) ----------

	run("flags: DEVICE_FANOUT fires at 4th account on same device_hash; no auto-revoke", func(t *testing.T, a *app) {
		s := a.create(t, nil)
		id := sid(s)
		ep := int64(s["epoch"].(float64))
		e.setState(t, id, "ACTIVE")
		e.setCfg(t, func(c *store.WrCfg) { c.SessionID, c.State, c.Epoch = id, core.StateActive, ep }, 1_000_000)
		var cids []string
		for range 4 {
			cid, auth := e.token(t)
			cids = append(cids, cid)
			require.Equal(t, 200, a.join(auth, nil, "x-device-hash", "dev-1").code)
		}
		a.srv.Flags().Settle()
		a.srv.Flags().Flush(bg)
		r := a.api("GET", adminBase+"/"+id+"/flags", nil)
		require.Equal(t, 200, r.code)
		flags := r.json(t)["flags"].([]any)
		require.Len(t, flags, 1)
		f := flags[0].(map[string]any)
		require.Equal(t, cids[3], f["customerId"])
		require.Equal(t, "DEVICE_FANOUT", f["rule"])
		require.EqualValues(t, 50, f["score"])
		require.Equal(t, "OPEN", f["status"])
		// never auto-revoked
		require.Zero(t, e.rdb.Exists(bg, e.k.RvCid(cids[3])).Val())
		require.Equal(t, core.EntryWaiting, e.entry(t, cids[3]).Status)
		var n int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*)::int FROM waiting_room_revocation`).Scan(&n))
		require.Zero(t, n)

		// filter + dismiss (audited)
		require.Empty(t, a.api("GET", adminBase+"/"+id+"/flags?rule=IP_FANOUT", nil).json(t)["flags"])
		d := a.api("POST", adminBase+"/"+id+"/flags/"+f["id"].(string)+"/dismiss", nil)
		require.Equal(t, 204, d.code)
		require.Empty(t, d.body)
		after := a.api("GET", adminBase+"/"+id+"/flags", nil).json(t)["flags"].([]any)
		require.Equal(t, "DISMISSED", after[0].(map[string]any)["status"])
		require.Len(t, e.audits(t, "WR_FLAG_DISMISS"), 1)
		require.Equal(t, 404, a.api("POST", adminBase+"/"+id+"/flags/"+uuid.NewString()+"/dismiss", nil).code)
	})

	run("NEW_ACCOUNT_BURST uses the account_created_at claim from the access token", func(t *testing.T, a *app) {
		s := a.create(t, nil)
		id := sid(s)
		ep := int64(s["epoch"].(float64))
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'PREQUEUE', prequeue_at = now() - interval '30 seconds' WHERE id = $1`, id)
		require.NoError(t, err)
		e.setCfg(t, func(c *store.WrCfg) {
			c.SessionID, c.State, c.Epoch, c.PrequeueAt = id, core.StatePrequeue, ep, time.Now().UnixMilli()-30_000
		}, 1_000_000)
		last := ""
		for i := range 22 {
			created := time.Now().Unix() - 3600
			cid, auth := e.idp.token(t, tokenOpts{accountCreatedAt: &created})
			last = cid
			// same /24 via the trusted proxy hop
			r := a.join(auth, nil, "x-forwarded-for", "203.0.113."+itoa(int64(i+1)))
			require.Equal(t, 200, r.code, string(r.body))
			a.srv.Flags().Settle()
		}
		a.srv.Flags().Flush(bg)
		flags := a.api("GET", adminBase+"/"+id+"/flags?rule=NEW_ACCOUNT_BURST", nil).json(t)["flags"].([]any)
		var got []string
		for _, f := range flags {
			got = append(got, f.(map[string]any)["customerId"].(string))
		}
		require.Equal(t, []string{last}, got)
	})

	// ---------- live and report ----------

	run("live: §10.1 metrics from Redis", func(t *testing.T, a *app) {
		id := sid(a.create(t, map[string]any{"rate": 100}))
		e.setState(t, id, "ACTIVE")
		e.setCfg(t, func(c *store.WrCfg) {
			c.SessionID, c.State, c.Rate, c.BrakeFactor, c.MaxActive, c.Gen = id, core.StateActive, 100, 0.5, 30_000, 3
		}, 60_000)
		e.setNum(t, e.k.Issued, 500)
		e.setServing(t, 200)
		require.NoError(t, e.rdb.SAdd(bg, e.k.Pre, "p1", "p2").Err())
		in := float64(time.Now().Add(time.Minute).UnixMilli())
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Active, redis.Z{Score: in, Member: "j1"}, redis.Z{Score: in, Member: "j2"},
			// a carried buyer (in the checkout before the queue went live) counts apart; an expired one not at all
			redis.Z{Score: in, Member: "carry:o1"}, redis.Z{Score: float64(time.Now().Add(-time.Second).UnixMilli()), Member: "carry:o2"}).Err())
		// … and the same carry: members in the companion zset `carried` (sync_carried.lua keeps both)
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Carried, redis.Z{Score: in, Member: "carry:o1"},
			redis.Z{Score: float64(time.Now().Add(-time.Second).UnixMilli()), Member: "carry:o2"}).Err())
		sec := time.Now().Unix()
		// valve 2 counters written by packages/admission-guard
		require.NoError(t, e.rdb.HSet(bg, e.k.Stats(sec-1), "joins", 30, "called", 50, "redeems", 20, "statusOrigin", 40,
			"holds", 70, "hold429", 10, "hold503", 25).Err())
		now := time.Now().UnixMilli()
		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "h1", "1200:"+itoa(now), "h2", "800:"+itoa(now), "gone", "99999:"+itoa(now-60_000)).Err())
		r := a.api("GET", adminBase+"/"+id+"/live", nil)
		require.Equal(t, 200, r.code, string(r.body))
		m := r.json(t)
		for k, v := range map[string]any{
			"live": true, "state": "ACTIVE", "gen": 3, "issued": 500, "serving": 200, "waiting": 300, "preCount": 2,
			"activeAdmissions": 2, "carried": 1, "maxActive": 30_000, "brakeFactor": 0.5, "effectiveRate": 50, "ceilingHeadroom": 59_500,
			"writerLagMs": 1200, "hardPause": false, "flagsOpen": 0,
		} {
			require.EqualValues(t, v, m[k], k)
		}
		for k, v := range map[string]float64{"joinsPerSec": 3, "calledPerSec": 5, "redeemsPerSec": 2, "statusOriginRps": 4,
			"holdsPerSec": 7, "holdBudget429PerSec": 1, "holdGlobal503PerSec": 2.5} {
			require.InDelta(t, v, m[k], 0.005, k)
		}
		require.IsType(t, float64(0), m["redeemRatio"])
		require.IsType(t, float64(0), m["backlog"])
		require.EqualValues(t, 6, m["etaLastSeconds"])
	})

	run("live for a session that is not in Redis answers from PG with live=false", func(t *testing.T, a *app) {
		id := sid(a.create(t, nil))
		r := a.api("GET", adminBase+"/"+id+"/live", nil)
		require.Equal(t, 200, r.code)
		m := r.json(t)
		require.Equal(t, false, m["live"])
		require.Equal(t, "SCHEDULED", m["state"])
	})

	t.Run("S4: live reads Redis first; a PG pool timeout blanks pgState, and with no Redis cfg answers 503 (not 500)", func(t *testing.T) {
		e.reset(t)
		down := &downAdminRepo{Repo: e.repo}
		a := e.makeApp(t, func(d *Deps) { d.AdminRepo = down })
		id := sid(a.create(t, map[string]any{"rate": 100}))
		e.setCfg(t, func(c *store.WrCfg) { c.SessionID, c.State, c.Rate = id, core.StateActive, 100 }, 60_000)
		down.down.Store(true)
		r := a.api("GET", adminBase+"/"+id+"/live", nil)
		require.Equal(t, 200, r.code, string(r.body))
		m := r.json(t)
		require.Equal(t, true, m["live"])
		require.Equal(t, "ACTIVE", m["state"])
		require.Nil(t, m["pgState"])
		require.Contains(t, m, "pgState")
		require.Nil(t, m["flagsOpen"])
		require.Contains(t, m, "flagsOpen")
		down.down.Store(false)
		require.NoError(t, e.rdb.Del(bg, e.k.Cfg).Err())
		down.down.Store(true)
		r2 := a.api("GET", adminBase+"/"+id+"/live", nil)
		require.Equal(t, 503, r2.code, string(r2.body))
		require.NotEmpty(t, r2.header.Get("Retry-After"))
	})

	run("report: §11.3 from PG", func(t *testing.T, a *app) {
		id := sid(a.create(t, nil))
		opens := e.pgSession(t, id).OpensAt
		at := func(ms int64) time.Time { return opens.Add(time.Duration(ms) * time.Millisecond) }
		cids := []string{uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()}
		var rows []pg.TicketRow
		for i, j := range []int64{-60_000, -30_000, 10_000, 20_000} {
			seq := int64(1)
			rows = append(rows, pg.TicketRow{CustomerID: cids[i], Seq: &seq, Status: core.EntryWaiting, JoinedAt: at(j), UpdatedAt: at(j)})
		}
		require.NoError(t, e.repo.UpsertTicketsSync(bg, id, rows))
		adm := func(cid string, redeemMs int64, released bool) {
			var rel *time.Time
			if released {
				x := at(redeemMs + 1000)
				rel = &x
			}
			require.NoError(t, e.repo.InsertAdmission(bg, pg.AdmissionRow{JTI: uuid.NewString(), SessionID: id, CustomerID: cid, Seq: 1,
				KID: "k", Token: "t", RedeemedAt: at(redeemMs), ExpiresAt: at(redeemMs + 900_000), ReleasedAt: rel}))
		}
		adm(cids[0], 40_000, true)  // waited 100 s
		adm(cids[1], 70_000, false) // waited 100 s
		adm(cids[2], 310_000, true) // waited 300 s
		require.NoError(t, e.repo.AppendServingLog(bg, pg.ServingLogRow{SessionID: id, ActiveClockMs: 1000, Serving: 2, Issued: 4}))
		require.NoError(t, e.repo.AppendServingLog(bg, pg.ServingLogRow{SessionID: id, ActiveClockMs: 2000, Serving: 4, Issued: 4}))
		_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_flag (id, session_id, customer_id, rule, score, details, status) VALUES
       ($1,$3,$4,'IP_FANOUT',30,'{}','OPEN'), ($2,$3,$5,'DEVICE_FANOUT',50,'{}','REVOKED')`,
			uuid.NewString(), uuid.NewString(), id, cids[0], cids[1])
		require.NoError(t, err)
		require.NoError(t, e.repo.Audit(bg, uuid.NewString(), "WR_OPENING", id, map[string]any{"seed": "abcd", "size": 2}, nil))
		require.NoError(t, e.repo.Audit(bg, uuid.NewString(), "WR_BRAKE", id, map[string]any{"from": 1, "to": 0.5}, nil))
		require.NoError(t, e.repo.Audit(bg, uuid.NewString(), "WR_PAUSE", id, map[string]any{}, nil))
		require.NoError(t, e.repo.Audit(bg, uuid.NewString(), "WR_RECOVERY", id, map[string]any{}, nil))

		r := a.api("GET", adminBase+"/"+id+"/report", nil)
		require.Equal(t, 200, r.code, string(r.body))
		rep := r.json(t)
		require.Equal(t, id, rep["sessionId"])
		require.Equal(t, map[string]any{"total": 4.0, "pre": 2.0, "post": 2.0}, rep["joins"])
		require.EqualValues(t, 4, rep["called"])
		require.EqualValues(t, 3, rep["redeems"])
		require.EqualValues(t, 0.75, rep["redeemRatio"])
		require.EqualValues(t, 2, rep["orders"])
		require.Equal(t, map[string]any{"total": 2.0, "open": 1.0, "revoked": 1.0, "dismissed": 0.0}, rep["flags"])
		require.Equal(t, "abcd", rep["shuffleSeed"])
		w := rep["waitSeconds"].(map[string]any)
		require.InDelta(t, 100, w["p50"], 0.005)
		require.Greater(t, w["p99"], 290.0)
		var acts []string
		for _, x := range rep["events"].([]any) {
			acts = append(acts, x.(map[string]any)["action"].(string))
		}
		require.Equal(t, []string{"WR_OPENING", "WR_BRAKE", "WR_PAUSE", "WR_RECOVERY"}, acts)
	})
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// round 4 / I2: the queue's identity check reads the session-independent block marker: a customer blocked
// while no session ran (no rvc) is refused at join with a still-valid blocked=false token.
func TestJoinRefusesBlockMarker(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	a := e.makeApp(t, nil)
	cid, auth := e.token(t)
	require.NoError(t, blocklist.Mark(bg, e.rdb, cid))
	r := a.join(auth, map[string]any{"turnstileToken": "pass"})
	require.Equal(t, 403, r.code, string(r.body))
	require.Equal(t, "ACCOUNT_BLOCKED", r.errCode(t))
	_, other := e.token(t)
	require.Equal(t, 200, a.join(other, map[string]any{"turnstileToken": "pass"}).code)

	// round 5 / m2: a customer already in the queue is refused at redeem and /me too (no session rvc needed)
	qcid, qauth := e.token(t)
	j := a.join(qauth, map[string]any{"turnstileToken": "pass"})
	require.Equal(t, 200, j.code, string(j.body))
	ticket := j.json(t)["ticket"]
	require.NoError(t, blocklist.Mark(bg, e.rdb, qcid))
	b := e.makeApp(t, nil) // a fresh process: no cached decision
	rd := b.redeem(qauth, map[string]any{"ticket": ticket})
	require.Equal(t, 403, rd.code, string(rd.body))
	require.Equal(t, "ACCOUNT_BLOCKED", rd.errCode(t))
	me := b.me(qauth)
	require.Equal(t, 403, me.code, string(me.body))
	require.Equal(t, "ACCOUNT_BLOCKED", me.errCode(t))
}

// unblockAfterBlock is CustomerAdmin with fn(cid) run after each successful Block (an unblock from another
// replica landing in the block's window).
type unblockAfterBlock struct {
	admin.CustomerAdmin
	fn func(cid string)
}

func (u *unblockAfterBlock) Block(ctx context.Context, cid, reason, staffID string) (string, error) {
	prev, err := u.CustomerAdmin.Block(ctx, cid, reason, staffID)
	if err == nil {
		u.fn(cid)
	}
	return prev, err
}
