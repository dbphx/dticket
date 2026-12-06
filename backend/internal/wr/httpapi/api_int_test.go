//go:build int

package httpapi

// Port of apps/queue/test/http/api.int.test.ts: spec 06 §7.1–7.5, §7.8 through the handler against real
// Redis + PG and an in-process mock identity.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/keys"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

const statusCache = "public, s-maxage=1, stale-while-revalidate=2, stale-if-error=300"

func decodeClaims(t *testing.T, tok string) jwt.MapClaims {
	t.Helper()
	c := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(tok, c)
	require.NoError(t, err)
	return c
}

func verifyTicket(t *testing.T, e *env, tok string) core.TicketPayload {
	t.Helper()
	p, err := core.VerifyTicket(tok, e.ring)
	require.NoError(t, err)
	return p
}

func TestAPI(t *testing.T) {
	e := startEnv(t)

	// ---------- cfg gate (§7 preamble) ----------
	t.Run("any route returns 503 WR_RECOVERING when cfg is missing (never WR_OFF)", func(t *testing.T) {
		e.seed(t, "")
		require.NoError(t, e.rdb.Del(bg, e.k.Cfg).Err())
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		for _, q := range []struct {
			method, url string
			body        any
		}{
			{"POST", "/wr/v1/join", map[string]any{"turnstileToken": "pass"}},
			{"POST", "/wr/v1/redeem", map[string]any{"ticket": e.ticketFor(t, cid, i64(1), ticketOver{})}},
			{"GET", "/wr/v1/me", nil},
			{"DELETE", "/wr/v1/me", nil},
			{"GET", "/wr/v1/status", nil}, // session live, cfg/status missing → 503 (CDN serves stale)
		} {
			r := a.do(q.method, q.url, q.body, authH(auth))
			require.Equal(t, 503, r.code, q.url)
			require.Equal(t, "WR_RECOVERING", r.errCode(t), q.url)
			require.Equal(t, "5", r.header.Get("Retry-After"), q.url)
		}
	})

	t.Run("503 WR_RECOVERING when Redis throws on the cfg read", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		first := firstOnly()
		a.st.readCfg = func(ctx context.Context) (*store.WrCfg, error) {
			if first() {
				return nil, errors.New("redis down")
			}
			return e.st.ReadCfg(ctx)
		}
		_, auth := e.token(t)
		r := a.join(auth, nil)
		require.Equal(t, 503, r.code)
		require.Equal(t, "WR_RECOVERING", r.errCode(t))
	})

	t.Run("every route except status and jwks needs a bearer token", func(t *testing.T) {
		e.seed(t, "")
		require.NoError(t, e.rdb.Set(bg, e.k.Status, `{"state":"ACTIVE"}`, 0).Err())
		a := e.makeApp(t, nil)
		for _, q := range [][2]string{{"POST", "/wr/v1/join"}, {"POST", "/wr/v1/redeem"}, {"GET", "/wr/v1/me"}, {"DELETE", "/wr/v1/me"}} {
			var body any
			if q[0] == "POST" {
				body = map[string]any{}
			}
			r := a.do(q[0], q[1], body, nil)
			require.Equal(t, 401, r.code, q[1])
			b := r.json(t)
			require.Len(t, b, 2)
			require.IsType(t, float64(0), b["serverTime"])
			require.Equal(t, "UNAUTHENTICATED", r.errCode(t))
			require.Len(t, b["error"], 2) // code + message, no details
		}
		require.Equal(t, 200, a.do("GET", "/wr/v1/status", nil, nil).code)
		require.Equal(t, 200, a.do("GET", "/wr/v1/.well-known/jwks.json", nil, nil).code)
	})

	// ---------- POST /wr/v1/join (§7.2) ----------
	t.Run("join requires turnstile unless valid existingTicket; PHONE_NOT_VERIFIED; ACCOUNT_BLOCKED; 5/min/account RATE_LIMITED", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		tcid, tauth := e.token(t)
		r := a.join(tauth, map[string]any{})
		require.Equal(t, 403, r.code)
		require.Equal(t, "BOT_CHECK_FAILED", r.errCode(t))
		r = a.join(tauth, map[string]any{"turnstileToken": "fail"})
		require.Equal(t, "BOT_CHECK_FAILED", r.errCode(t))
		r = a.join(tauth, nil)
		require.Equal(t, 200, r.code)
		first := r.json(t)
		firstSeq := int64(first["seq"].(float64))
		r = a.join(tauth, map[string]any{"existingTicket": first["ticket"]})
		require.Equal(t, 200, r.code)
		require.Equal(t, first["seq"], r.json(t)["seq"])
		bcid, bauth := e.token(t)
		for _, bad := range []string{
			"garbage",
			e.ticketFor(t, bcid, &firstSeq, ticketOver{kid: "wrt-old"}),
			e.ticketFor(t, tcid, &firstSeq, ticketOver{}),
			e.ticketFor(t, bcid, &firstSeq, ticketOver{ep: i64(6)}),
			e.ticketFor(t, bcid, &firstSeq, ticketOver{qid: "other"}),
		} {
			r = a.join(bauth, map[string]any{"existingTicket": bad})
			require.Equal(t, 403, r.code, bad)
			require.Equal(t, "BOT_CHECK_FAILED", r.errCode(t))
		}
		r = a.join(bauth, nil)
		require.Equal(t, 429, r.code)
		require.Equal(t, "RATE_LIMITED", r.errCode(t))
		ra, _ := strconv.Atoi(r.header.Get("Retry-After"))
		require.Greater(t, ra, 0)
		_, other := e.token(t)
		require.Equal(t, 200, a.join(other, nil).code)

		pv := false
		_, unverified := e.idp.token(t, tokenOpts{phoneVerified: &pv})
		r = a.join(unverified, nil)
		require.Equal(t, 403, r.code)
		require.Equal(t, "PHONE_NOT_VERIFIED", r.errCode(t))
		_, blocked := e.idp.token(t, tokenOpts{blocked: true})
		r = a.join(blocked, nil)
		require.Equal(t, 403, r.code)
		require.Equal(t, "ACCOUNT_BLOCKED", r.errCode(t))
	})

	t.Run("rate limit counts exactly 5 per minute", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		_, auth := e.token(t)
		for range 5 {
			require.Equal(t, 200, a.join(auth, nil).code)
		}
		require.Equal(t, 429, a.join(auth, nil).code)
	})

	t.Run("join in ACTIVE returns signed ticket whose seq equals entry.seq", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		r := a.join(auth, nil, "x-forwarded-for", "203.0.113.9, 10.0.0.1", "x-device-hash", "dh-1")
		require.Equal(t, 200, r.code)
		b := r.json(t)
		en := e.entry(t, cid)
		require.Equal(t, []string{"admission", "pollAfterMs", "seq", "serverTime", "status", "ticket"}, sortedKeys(b))
		require.Equal(t, "WAITING", b["status"])
		require.Equal(t, float64(*en.Seq), b["seq"])
		require.Nil(t, b["admission"])
		require.Equal(t, float64(3000), b["pollAfterMs"])
		p := verifyTicket(t, e, b["ticket"].(string))
		require.Equal(t, 1, p.V)
		require.Equal(t, "wrt-1", p.Kid)
		require.Equal(t, "main", p.Qid)
		require.Equal(t, int64(7), p.Ep)
		require.Equal(t, cid, p.Cid)
		require.Equal(t, *en.Seq, *p.Seq)
		require.Equal(t, "dt_wrt="+b["ticket"].(string)+"; Secure; SameSite=Lax; Path=/wr", r.cookie("dt_wrt"))
		require.NoError(t, a.writer.Flush(bg))
		row := e.ticketRow(t, sid, cid)
		require.Equal(t, *en.Seq, *row.Seq)
		require.Equal(t, core.EntryWaiting, row.Status)
		require.Equal(t, "10.0.0.1", *row.ClientIP)
		require.Equal(t, "dh-1", *row.DeviceHash)
	})

	t.Run("a non-UTF-8 X-Device-Hash is stored latin1-decoded (as Node does) and never blocks the writer", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		r := a.join(auth, nil, "x-device-hash", "ab\xffcd")
		require.Equal(t, 200, r.code)
		other, oauth := e.token(t)
		require.Equal(t, 200, a.join(oauth, nil).code)
		require.NoError(t, a.writer.Flush(bg))
		require.Equal(t, "ab\u00ffcd", *e.ticketRow(t, sid, cid).DeviceHash)
		require.NotNil(t, e.ticketRow(t, sid, other))
	})

	t.Run("join in PREQUEUE returns PRE with seq null", func(t *testing.T) {
		sid := e.seed(t, "PREQUEUE", withState(core.StatePrequeue))
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		r := a.join(auth, nil)
		b := r.json(t)
		require.Equal(t, "PRE", b["status"])
		require.Contains(t, b, "seq")
		require.Nil(t, b["seq"])
		require.Contains(t, b, "admission")
		require.Nil(t, b["admission"])
		require.Nil(t, verifyTicket(t, e, b["ticket"].(string)).Seq)
		require.NoError(t, a.writer.Flush(bg))
		row := e.ticketRow(t, sid, cid)
		require.Nil(t, row.Seq)
		require.Equal(t, core.EntryPre, row.Status)
	})

	t.Run("state gate: OFF → 409 WR_OFF, DRAINING → 409 WR_CLOSED, RECOVERING → 503", func(t *testing.T) {
		for _, c := range []struct {
			state  core.WrState
			status int
			code   string
		}{{core.StateOff, 409, "WR_OFF"}, {core.StateDraining, 409, "WR_CLOSED"}, {core.StateRecovering, 503, "WR_RECOVERING"}} {
			e.seed(t, "", withState(c.state))
			a := e.makeApp(t, nil)
			_, auth := e.token(t)
			r := a.join(auth, nil)
			require.Equal(t, c.status, r.code, c.state)
			require.Equal(t, c.code, r.errCode(t), c.state)
			a.close(t)
		}
	})

	t.Run("revoked → 403 WR_REVOKED; ceiling reached → 503 WR_RECOVERING", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		e.revokeCid(t, cid)
		r := a.join(auth, nil)
		require.Equal(t, 403, r.code)
		require.Equal(t, "WR_REVOKED", r.errCode(t))
		e.setCeiling(t, 0)
		_, other := e.token(t)
		r = a.join(other, nil)
		require.Equal(t, 503, r.code)
		require.Equal(t, "WR_RECOVERING", r.errCode(t))
	})

	t.Run("ADMITTED but JWT not committed yet → 429 WR_BUSY with retryAfterMs 500–1000, while the reservation is in flight", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		jti := uuid.NewString()
		e.putEntry(t, cid, store.Entry{Seq: i64(3), Status: core.EntryAdmitted, Jti: &jti, AdmExp: i64(time.Now().UnixMilli() + 600_000)})
		require.NoError(t, e.rdb.HSet(bg, e.k.Entry(cid), "resAt", time.Now().UnixMilli()).Err())
		r := a.join(auth, nil)
		require.Equal(t, 429, r.code)
		require.Equal(t, "WR_BUSY", r.errCode(t))
		ms := r.errDetails(t)["retryAfterMs"].(float64)
		require.GreaterOrEqual(t, ms, float64(500))
		require.LessOrEqual(t, ms, float64(1000))
	})

	t.Run("NEED_PG_RESTORE: restores from PG when e:{cid} is gone; unknown ticket → new customer", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		e.upsertTicket(t, sid, cid, 42)
		r := a.join(auth, map[string]any{"existingTicket": e.ticketFor(t, cid, i64(42), ticketOver{})})
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, "WAITING", r.json(t)["status"])
		require.Equal(t, float64(42), r.json(t)["seq"])
		require.Equal(t, int64(42), *e.entry(t, cid).Seq)

		ucid, uauth := e.token(t)
		r = a.join(uauth, map[string]any{"existingTicket": e.ticketFor(t, ucid, i64(99), ticketOver{})})
		require.Equal(t, 200, r.code)
		require.NotEqual(t, float64(99), r.json(t)["seq"])

		vcid, vauth := e.token(t)
		e.upsertTicket(t, sid, vcid, 43)
		_, err := e.repo.Revoke(bg, sid, []string{vcid}, "bot", uuid.NewString(), nil)
		require.NoError(t, err)
		r = a.join(vauth, map[string]any{"existingTicket": e.ticketFor(t, vcid, i64(43), ticketOver{})})
		require.Equal(t, 403, r.code)
		require.Equal(t, "WR_REVOKED", r.errCode(t))
	})

	t.Run("503 WR_RECOVERING when the ticket writer buffer is full", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		a.writer.enqueue = func(string, pg.TicketRow) error { return fmt.Errorf("enqueue: %w", pg.ErrBufferFull) }
		_, auth := e.token(t)
		r := a.join(auth, nil)
		require.Equal(t, 503, r.code)
		require.Equal(t, "WR_RECOVERING", r.errCode(t))
	})

	// ---------- POST /wr/v1/redeem (§7.3) ----------
	t.Run("redeem success inserts admission row synchronously before responding; on PG failure → 503 and Redis rolled back", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		first := firstOnly()
		a.repo.insertAdmission = func(ctx context.Context, row pg.AdmissionRow) error {
			if first() {
				return errors.New("pg down")
			}
			return e.repo.InsertAdmission(ctx, row)
		}
		r := a.redeem(c.auth, map[string]any{"ticket": c.ticket})
		require.Equal(t, 503, r.code)
		en := e.entry(t, c.cid)
		require.Equal(t, core.EntryWaiting, en.Status)
		require.Nil(t, en.Jti)
		require.Empty(t, e.activeMembers(t))

		r = a.redeem(c.auth, map[string]any{"ticket": c.ticket})
		require.Equal(t, 200, r.code)
		b := r.json(t)
		require.Equal(t, []string{"admission", "expiresAt", "serverTime"}, sortedKeys(b))
		claims := decodeClaims(t, b["admission"].(string))
		rows := e.admissionRows(t, c.cid)
		require.Len(t, rows, 1)
		require.Equal(t, claims["jti"], rows[0].jti)
		require.Equal(t, sid, rows[0].sessionID)
		require.Equal(t, "wra-1", rows[0].kid)
		require.Equal(t, b["admission"], rows[0].token)
		require.Equal(t, c.seq, rows[0].seq)
		en = e.entry(t, c.cid)
		require.Equal(t, core.EntryAdmitted, en.Status)
		require.Equal(t, claims["jti"], *en.Jti)
		require.Equal(t, b["admission"], *en.AdmJwt)
		// §5.2 claims, verified against the published JWKS
		var set struct {
			Keys []struct{ X string } `json:"keys"`
		}
		require.NoError(t, json.Unmarshal(e.signer.JWKS(), &set))
		pub := mustPub(t, set.Keys[0].X)
		parsed, err := jwt.Parse(b["admission"].(string), func(*jwt.Token) (any, error) { return pub, nil },
			jwt.WithIssuer(keys.AdmissionIssuer), jwt.WithAudience(keys.AdmissionAudience))
		require.NoError(t, err)
		pc := parsed.Claims.(jwt.MapClaims)
		require.Equal(t, c.cid, pc["sub"])
		require.Equal(t, "main", pc["qid"])
		require.Equal(t, float64(7), pc["ep"])
		require.Equal(t, float64(c.seq), pc["seq"])
		require.Equal(t, float64(*en.AdmExp/1000), pc["exp"])
		exp, err := time.Parse(time.RFC3339Nano, b["expiresAt"].(string))
		require.NoError(t, err)
		require.Equal(t, *en.AdmExp, exp.UnixMilli())
		require.NoError(t, a.writer.Flush(bg))
		row := e.ticketRow(t, sid, c.cid)
		require.Equal(t, core.EntryAdmitted, row.Status)
		require.Equal(t, c.seq, *row.Seq)
	})

	t.Run("signing failure → 503 and Redis rolled back", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		first := firstOnly()
		a.signer.sign = func(ctx context.Context, c keys.AdmissionClaims) (string, error) {
			if first() {
				return "", errors.New("kms")
			}
			return e.signer.Sign(ctx, c)
		}
		r := a.redeem(c.auth, map[string]any{"ticket": c.ticket})
		require.Equal(t, 503, r.code)
		require.Equal(t, core.EntryWaiting, e.entry(t, c.cid).Status)
	})

	t.Run("redeem twice → same token; cookie dt_wr Path=/v1 httpOnly", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		r1 := a.redeem(c.auth, map[string]any{"ticket": c.ticket})
		r2 := a.redeem(c.auth, map[string]any{"ticket": c.ticket})
		require.Equal(t, 200, r1.code)
		require.Equal(t, 200, r2.code)
		require.Equal(t, r1.json(t)["admission"], r2.json(t)["admission"])
		require.Equal(t, r1.json(t)["expiresAt"], r2.json(t)["expiresAt"])
		ck := r1.cookie("dt_wr")
		m := regexp.MustCompile(`^dt_wr=` + regexp.QuoteMeta(r1.json(t)["admission"].(string)) + `; HttpOnly; Secure; SameSite=Lax; Path=/v1; Max-Age=(\d+)$`).FindStringSubmatch(ck)
		require.NotNil(t, m, ck)
		maxAge, _ := strconv.Atoi(m[1])
		require.Greater(t, maxAge, 890)
		require.LessOrEqual(t, maxAge, 900)
		require.NotEmpty(t, r2.cookie("dt_wr"))
		require.Len(t, e.admissionRows(t, c.cid), 1)
	})

	t.Run("invalid tickets → 400 WR_TICKET_INVALID", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		for _, bad := range []any{nil, "x.y", e.ticketFor(t, uuid.NewString(), &c.seq, ticketOver{}),
			e.ticketFor(t, c.cid, &c.seq, ticketOver{ep: i64(8)}), e.ticketFor(t, c.cid, &c.seq, ticketOver{kid: "wrt-old"})} {
			body := map[string]any{}
			if bad != nil {
				body["ticket"] = bad
			}
			r := a.redeem(c.auth, body)
			require.Equal(t, 400, r.code)
			require.Equal(t, "WR_TICKET_INVALID", r.errCode(t))
		}
	})

	t.Run("turnstileMode=strict requires turnstile", func(t *testing.T) {
		e.seed(t, "", func(c *store.WrCfg) { c.TurnstileMode = "strict" })
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		r := a.redeem(c.auth, map[string]any{"ticket": c.ticket})
		require.Equal(t, 403, r.code)
		require.Equal(t, "BOT_CHECK_FAILED", r.errCode(t))
		r = a.redeem(c.auth, map[string]any{"ticket": c.ticket, "turnstileToken": "pass"})
		require.Equal(t, 200, r.code)
	})

	t.Run("errors follow {error:{code,message,details}} with §7.8 status codes", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		j := a.join(auth, nil).json(t)
		jt := j["ticket"].(string)
		jseq := int64(j["seq"].(float64))
		r := a.redeem(auth, map[string]any{"ticket": jt})
		require.Equal(t, 409, r.code)
		require.JSONEq(t, `{"code":"WR_NOT_YET","message":"Your number has not been called yet.","details":{"serving":0}}`, mustJSON(t, r.json(t)["error"]))

		e.setServing(t, jseq)
		r = a.redeem(auth, map[string]any{"ticket": e.ticketFor(t, cid, i64(jseq+1000), ticketOver{})})
		require.Equal(t, 409, r.code)
		require.Equal(t, "WR_TICKET_STALE", r.errCode(t))
		st := r.errDetails(t)["ticket"].(string)
		p := verifyTicket(t, e, st)
		require.Equal(t, cid, p.Cid)
		require.Equal(t, jseq, *p.Seq)
		require.Equal(t, int64(7), p.Ep)
		require.Equal(t, "dt_wrt="+st+"; Secure; SameSite=Lax; Path=/wr", r.cookie("dt_wrt"))

		e.patchCfg(t, "hardPause", "1")
		r = a.redeem(auth, map[string]any{"ticket": jt})
		require.Equal(t, 503, r.code)
		require.Equal(t, "WR_PAUSED", r.errCode(t))
		e.patchCfg(t, "hardPause", "0")

		require.NoError(t, e.rdb.HSet(bg, e.k.Bucket1, "tokens", "0", "ts", time.Now().UnixMilli()+60_000).Err())
		r = a.redeem(auth, map[string]any{"ticket": jt})
		require.Equal(t, 429, r.code)
		require.Equal(t, "WR_BUSY", r.errCode(t))
		ms := r.errDetails(t)["retryAfterMs"].(float64)
		require.GreaterOrEqual(t, ms, float64(350))
		require.LessOrEqual(t, ms, float64(6500))
		ra, _ := strconv.Atoi(r.header.Get("Retry-After"))
		require.GreaterOrEqual(t, ra, 1)
		require.Equal(t, "RATE", r.errDetails(t)["reason"]) // valve 1: the bucket is empty
		// GO-API-124 F2: the hint is the door (live refused buyers) / effective rate: 300 ahead at rate×brake
		// 100/s → 3 s ± 30 % (it was 500 ms whatever the backlog)
		prev := e.rdb.HMGet(bg, e.k.Cfg, "rate", "brakeFactor").Val()
		e.patchCfg(t, "rate", "100", "brakeFactor", "1")
		nowMs := float64(time.Now().UnixMilli())
		for i := range 300 {
			require.NoError(t, e.rdb.ZAdd(bg, e.k.Door, redis.Z{Score: nowMs, Member: fmt.Sprintf("other-%d", i)}).Err())
		}
		require.NoError(t, e.rdb.HSet(bg, e.k.Bucket1, "tokens", "0", "ts", time.Now().UnixMilli()+60_000).Err())
		r = a.redeem(auth, map[string]any{"ticket": jt})
		require.Equal(t, 429, r.code)
		ms = r.errDetails(t)["retryAfterMs"].(float64)
		require.GreaterOrEqual(t, ms, float64(2100), "301 at the door, 100/s")
		require.LessOrEqual(t, ms, float64(3900))
		require.NoError(t, e.rdb.Del(bg, e.k.Door).Err())
		e.patchCfg(t, "rate", prev[0], "brakeFactor", prev[1])
		require.NoError(t, e.rdb.Del(bg, e.k.Bucket1).Err())

		// checkout full: maxActive buyers hold an unexpired admission → WR_BUSY CHECKOUT_FULL with the cap, ≥ 2 s
		e.patchCfg(t, "maxActive", "1")
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Active, redis.Z{Score: float64(time.Now().UnixMilli() + 600_000), Member: "someone-else"}).Err())
		r = a.redeem(auth, map[string]any{"ticket": jt})
		require.Equal(t, 429, r.code)
		require.Equal(t, "WR_BUSY", r.errCode(t))
		require.Equal(t, "CHECKOUT_FULL", r.errDetails(t)["reason"])
		require.EqualValues(t, 1, r.errDetails(t)["maxActive"])
		require.GreaterOrEqual(t, r.errDetails(t)["retryAfterMs"].(float64), float64(2000))
		// review round 1, item 6: the hint grows with the door (others waiting for a place), within 2–10 s:
		// 600 at the door at 100/s → about 6 s; 5 000 → capped at 10 s
		e.patchCfg(t, "rate", "100", "brakeFactor", "1")
		for _, c := range []struct {
			n        int
			min, max float64
		}{{600, 4_000, 8_000}, {5_000, 9_000, 10_000}} {
			nowMs := float64(time.Now().UnixMilli())
			for i := range c.n {
				require.NoError(t, e.rdb.ZAdd(bg, e.k.Door, redis.Z{Score: nowMs, Member: fmt.Sprintf("full-%d", i)}).Err())
			}
			r = a.redeem(auth, map[string]any{"ticket": jt})
			require.Equal(t, "CHECKOUT_FULL", r.errDetails(t)["reason"])
			ms := r.errDetails(t)["retryAfterMs"].(float64)
			require.GreaterOrEqual(t, ms, c.min, "door %d", c.n)
			require.LessOrEqual(t, ms, c.max, "door %d", c.n)
			ra, _ := strconv.Atoi(r.header.Get("Retry-After"))
			require.GreaterOrEqual(t, ra, int(c.min/1000))
			require.NoError(t, e.rdb.Del(bg, e.k.Door).Err())
		}
		require.NoError(t, e.rdb.ZRem(bg, e.k.Active, "someone-else").Err())

		// GO-API-142: the one free place is kept for a lower called number still at the door → WR_BUSY
		// QUEUE_AHEAD with the cap, hinted like CHECKOUT_FULL (≥ 2 s)
		lower := jseq - 1
		e.putEntry(t, "lower-cid", store.Entry{Seq: &lower, Status: core.EntryWaiting, FirstTryAt: i64(0)})
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Line, redis.Z{Score: float64(lower), Member: "lower-cid"}).Err())
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Door, redis.Z{Score: float64(time.Now().UnixMilli()), Member: "lower-cid"}).Err())
		r = a.redeem(auth, map[string]any{"ticket": jt})
		require.Equal(t, 429, r.code)
		require.Equal(t, "WR_BUSY", r.errCode(t))
		require.Equal(t, "QUEUE_AHEAD", r.errDetails(t)["reason"])
		require.EqualValues(t, 1, r.errDetails(t)["maxActive"])
		require.GreaterOrEqual(t, r.errDetails(t)["retryAfterMs"].(float64), float64(2000))
		require.NoError(t, e.rdb.Del(bg, e.k.Line, e.k.Door, e.k.Entry("lower-cid")).Err())

		e.putEntry(t, cid, store.Entry{Seq: &jseq, Status: core.EntryWaiting, FirstTryAt: i64(700_000)})
		e.addPassed(t, 0, jseq)
		r = a.redeem(auth, map[string]any{"ticket": jt})
		require.Equal(t, 410, r.code)
		require.Equal(t, "WR_TICKET_EXPIRED", r.errCode(t))
		require.Equal(t, map[string]any{"reason": "EXPIRED"}, r.errDetails(t))
		require.NoError(t, a.writer.Flush(bg))
		require.Equal(t, core.EntryExpired, e.ticketRow(t, sid, cid).Status)

		e.revokeCid(t, cid)
		r = a.redeem(auth, map[string]any{"ticket": jt})
		require.Equal(t, 403, r.code)
		require.Equal(t, "WR_REVOKED", r.errCode(t))

		ucid, uauth := e.token(t)
		r = a.redeem(uauth, map[string]any{"ticket": e.ticketFor(t, ucid, i64(1), ticketOver{})})
		require.Equal(t, 410, r.code)
		require.Equal(t, map[string]any{"reason": "NO_ENTRY"}, r.errDetails(t))
	})

	t.Run("unexpected errors → 500 INTERNAL", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		first := firstOnly()
		a.st.redeem = func(ctx context.Context, cid string, seq int64, jti string) (store.RedeemOutcome, error) {
			if first() {
				return store.RedeemOutcome{}, errors.New("boom")
			}
			return e.st.Redeem(ctx, cid, seq, jti)
		}
		r := a.redeem(c.auth, map[string]any{"ticket": c.ticket})
		require.Equal(t, 500, r.code)
		b := r.json(t)
		require.Equal(t, []string{"error", "serverTime"}, sortedKeys(b))
		require.JSONEq(t, `{"code":"INTERNAL","message":"Internal error."}`, mustJSON(t, b["error"]))
		require.True(t, a.logs.has(slog.LevelError, "unhandled error"))
	})

	// ---------- GET/DELETE /wr/v1/me (§7.4, §7.5) ----------
	t.Run("me returns the current record with a fresh ticket", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		j := a.join(auth, nil).json(t)
		r := a.me(auth)
		require.Equal(t, 200, r.code)
		b := r.json(t)
		require.Equal(t, "WAITING", b["status"])
		require.Equal(t, j["seq"], b["seq"])
		require.Nil(t, b["admission"])
		p := verifyTicket(t, e, b["ticket"].(string))
		require.Equal(t, cid, p.Cid)
		require.Equal(t, int64(j["seq"].(float64)), *p.Seq)
		require.NotEmpty(t, r.cookie("dt_wrt"))
	})

	t.Run("me restores from PG when e:{cid} missing", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		e.upsertTicket(t, sid, cid, 77)
		r := a.me(auth)
		require.Equal(t, 200, r.code)
		require.Equal(t, "WAITING", r.json(t)["status"])
		require.Equal(t, float64(77), r.json(t)["seq"])
		require.Equal(t, int64(77), *e.entry(t, cid).Seq)

		require.NoError(t, e.rdb.Del(bg, e.k.Entry(cid)).Err())
		r = a.me(auth, "cookie", "a=b; dt_wrt="+e.ticketFor(t, cid, i64(5), ticketOver{}))
		require.Equal(t, 404, r.code)
		require.Equal(t, "WR_TICKET_EXPIRED", r.errCode(t))
		require.Equal(t, map[string]any{"reason": "NO_ENTRY"}, r.errDetails(t))
		r = a.me(auth, "x-queue-ticket", e.ticketFor(t, cid, i64(77), ticketOver{}))
		require.Equal(t, 200, r.code)
		require.Equal(t, float64(77), r.json(t)["seq"])

		_, other := e.token(t)
		require.Equal(t, 404, a.me(other).code)
	})

	t.Run("me returns the admission when ADMITTED", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		c := e.joinCalled(t, a)
		adm := a.redeem(c.auth, map[string]any{"ticket": c.ticket}).json(t)["admission"]
		b := a.me(c.auth).json(t)
		require.Equal(t, "ADMITTED", b["status"])
		require.Equal(t, float64(c.seq), b["seq"])
		require.Equal(t, adm, b["admission"])
	})

	t.Run("DELETE me → 204, ABANDONED, row queued", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		cid, auth := e.token(t)
		j := a.join(auth, nil).json(t)
		r := a.do("DELETE", "/wr/v1/me", nil, authH(auth))
		require.Equal(t, 204, r.code)
		require.Empty(t, r.body)
		en := e.entry(t, cid)
		require.Equal(t, core.EntryAbandoned, en.Status)
		require.Equal(t, int64(j["seq"].(float64)), *en.Seq)
		require.NoError(t, a.writer.Flush(bg))
		row := e.ticketRow(t, sid, cid)
		require.Equal(t, core.EntryAbandoned, row.Status)
		require.Equal(t, int64(j["seq"].(float64)), *row.Seq)
	})

	// ---------- GET /wr/v1/status (§7.1) and jwks ----------
	t.Run("status has Cache-Control: public, s-maxage=1, stale-while-revalidate=2, stale-if-error=300", func(t *testing.T) {
		e.seed(t, "")
		js := `{"qid":"main","ep":7,"gen":1,"state":"ACTIVE","serving":5}`
		require.NoError(t, e.rdb.Set(bg, e.k.Status, js, 0).Err())
		a := e.makeApp(t, nil)
		r := a.do("GET", "/wr/v1/status", nil, nil)
		require.Equal(t, 200, r.code)
		require.Equal(t, statusCache, r.header.Get("Cache-Control"))
		require.Regexp(t, `^application/json`, r.header.Get("Content-Type"))
		require.JSONEq(t, js, string(r.body))
		sec := time.Now().Unix()
		n := int64(0)
		counted := int64(-1)
		for _, s := range []int64{sec - 1, sec} {
			v, _ := e.rdb.HGet(bg, e.k.Stats(s), "statusOrigin").Int64()
			n += v
			if v > 0 {
				counted = s
			}
		}
		require.Equal(t, int64(1), n)
		ttl, err := e.rdb.TTL(bg, e.k.Stats(counted)).Result()
		require.NoError(t, err)
		require.Greater(t, ttl, 3000*time.Second)
	})

	t.Run("no live session → OFF status (with cache header); session but no status key → 503", func(t *testing.T) {
		e.seed(t, "")
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED'`)
		require.NoError(t, err)
		a := e.makeApp(t, nil)
		r := a.do("GET", "/wr/v1/status", nil, nil)
		require.Equal(t, 200, r.code)
		require.Equal(t, statusCache, r.header.Get("Cache-Control"))
		require.Equal(t, "OFF", r.json(t)["state"])
		require.Contains(t, r.json(t), "ep")
		require.Nil(t, r.json(t)["ep"])
		a.close(t)

		e.seed(t, "")
		a = e.makeApp(t, nil)
		r = a.do("GET", "/wr/v1/status", nil, nil)
		require.Equal(t, 503, r.code)
		require.NotEqual(t, statusCache, r.header.Get("Cache-Control"))
	})

	t.Run("jwks is public with Cache-Control max-age=600", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		r := a.do("GET", "/wr/v1/.well-known/jwks.json", nil, nil)
		require.Equal(t, 200, r.code)
		require.Equal(t, "public, max-age=600", r.header.Get("Cache-Control"))
		require.JSONEq(t, string(e.signer.JWKS()), string(r.body))
	})

	// ---------- serverTime (Task 12 fix) ----------
	t.Run("join, me, redeem and error bodies carry serverTime (ms); /status does not", func(t *testing.T) {
		e.seed(t, "")
		require.NoError(t, e.rdb.Set(bg, e.k.Status, `{"state":"ACTIVE"}`, 0).Err())
		a := e.makeApp(t, nil)
		t0 := float64(time.Now().UnixMilli())
		c := e.joinCalled(t, a)
		j := a.join(c.auth, nil)
		me := a.me(c.auth)
		rd := a.redeem(c.auth, map[string]any{"ticket": c.ticket})
		er := a.me("")
		st := a.do("GET", "/wr/v1/status", nil, nil)
		t1 := float64(time.Now().UnixMilli())
		for name, r := range map[string]*resp{"join": j, "me": me, "redeem": rd, "401": er} {
			v, ok := r.json(t)["serverTime"].(float64)
			require.True(t, ok && v >= t0 && v <= t1, "%s: %s", name, r.body)
		}
		require.Equal(t, 200, rd.code)
		require.Equal(t, 401, er.code)
		require.NotContains(t, st.json(t), "serverTime")
	})

	// ---------- ticket writer lifecycle ----------
	t.Run("flushes on shutdown and publishes writer lag to Redis", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, func(d *Deps) { d.WriterLagInterval = 50 * time.Millisecond })
		cid, auth := e.token(t)
		require.Equal(t, 200, a.join(auth, nil).code)
		time.Sleep(150 * time.Millisecond)
		v, err := e.rdb.HGet(bg, "wr:main:writerLag", "http-test").Result()
		require.NoError(t, err)
		var lag, at int64
		_, err = fmt.Sscanf(v, "%d:%d", &lag, &at)
		require.NoError(t, err)
		require.GreaterOrEqual(t, lag, int64(0))
		require.Less(t, abs(time.Now().UnixMilli()-at), int64(5000))
		ttl, err := e.rdb.TTL(bg, "wr:main:writerLag").Result()
		require.NoError(t, err)
		require.Greater(t, ttl, time.Duration(0))
		require.LessOrEqual(t, ttl, 30*time.Second)
		a.close(t)
		require.Equal(t, core.EntryWaiting, e.ticketRow(t, sid, cid).Status)
	})
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}
