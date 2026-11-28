//go:build int

package httpapi

// POST /wr/v1/release (Task 10): a buyer who leaves the checkout gives the place back at once.

import (
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

func admissionJti(t *testing.T, token string) string {
	t.Helper()
	c := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(token, c)
	require.NoError(t, err)
	j, _ := c["jti"].(string)
	return j
}

func (a *app) release(auth string, q string) *resp {
	url := "/wr/v1/release"
	if q != "" {
		url += "?q=" + q
	}
	return a.do("POST", url, nil, authH(auth))
}

// redeemCalled joins, is called and redeems; returns the caller and its admission token.
func (e *env) redeemCalled(t *testing.T, a *app) (caller, string) {
	t.Helper()
	c := e.joinCalled(t, a)
	r := a.redeem(c.auth, map[string]any{"ticket": c.ticket})
	require.Equal(t, 200, r.code, string(r.body))
	return c, r.json(t)["admission"].(string)
}

func TestReleaseFreesPlace(t *testing.T) {
	e := startEnv(t)
	sid := e.seed(t, "", func(c *store.WrCfg) { c.MaxActive = 1 })
	a := e.makeApp(t, nil)

	A, admA := e.redeemCalled(t, a)
	jtiA := admissionJti(t, admA)
	require.Equal(t, []string{jtiA}, e.activeMembers(t))

	B := e.joinCalled(t, a)
	r := a.redeem(B.auth, map[string]any{"ticket": B.ticket})
	require.Equal(t, 429, r.code, string(r.body))
	require.Equal(t, "WR_BUSY", r.errCode(t))
	require.Equal(t, "CHECKOUT_FULL", r.errDetails(t)["reason"])

	r = a.release(A.auth, "")
	require.Equal(t, 204, r.code, string(r.body))
	require.Contains(t, r.cookie("dt_wr"), "Max-Age=0", "the admission cookie is cleared")

	// Redis: the place is free, the token is dead, the entry is spent
	require.Empty(t, e.activeMembers(t))
	ttl, err := e.rdb.PTTL(bg, e.k.RvJti(jtiA)).Result()
	require.NoError(t, err)
	require.Greater(t, ttl, 800*time.Second, "rv:{jti} lives until the admission's exp")
	require.LessOrEqual(t, ttl, 900*time.Second)
	require.Equal(t, core.EntryUsedUp, e.entry(t, A.cid).Status)
	rv, err := e.st.CidRevoked(bg, A.cid)
	require.NoError(t, err)
	require.False(t, rv, "a release is not a customer revocation")

	// PG: the admission is released and revoked (jti only); no customer revocation row
	var released, revoked bool
	require.NoError(t, e.pool.QueryRow(bg, `SELECT released_at IS NOT NULL, revoked_at IS NOT NULL
      FROM waiting_room_admission WHERE jti = $1`, jtiA).Scan(&released, &revoked))
	require.True(t, released)
	require.True(t, revoked)
	var n int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*)::int FROM waiting_room_revocation WHERE session_id = $1`, sid).Scan(&n))
	require.Zero(t, n)
	require.NoError(t, a.writer.Flush(bg))
	require.Equal(t, core.EntryUsedUp, e.ticketRow(t, sid, A.cid).Status)

	// me no longer hands the admission back
	r = a.me(A.auth)
	require.Equal(t, 200, r.code, string(r.body))
	require.Equal(t, "USED_UP", r.json(t)["status"])
	require.Nil(t, r.json(t)["admission"])

	// B gets the place
	r = a.redeem(B.auth, map[string]any{"ticket": B.ticket})
	require.Equal(t, 200, r.code, string(r.body))
	require.Equal(t, []string{admissionJti(t, r.json(t)["admission"].(string))}, e.activeMembers(t))

	// A joins again: a new number at the back
	r = a.join(A.auth, nil)
	require.Equal(t, 200, r.code, string(r.body))
	require.Greater(t, int64(r.json(t)["seq"].(float64)), B.seq)
}

func TestReleaseIdempotent(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	a := e.makeApp(t, nil)

	t.Run("no entry → 204", func(t *testing.T) {
		_, auth := e.token(t)
		r := a.release(auth, "")
		require.Equal(t, 204, r.code, string(r.body))
	})
	t.Run("still waiting → 204, the entry is untouched", func(t *testing.T) {
		cid, auth := e.token(t)
		require.Equal(t, 200, a.join(auth, nil).code)
		before := e.entry(t, cid)
		r := a.release(auth, "")
		require.Equal(t, 204, r.code, string(r.body))
		require.Equal(t, before.Status, e.entry(t, cid).Status)
	})
	t.Run("twice → 204 twice", func(t *testing.T) {
		c, adm := e.redeemCalled(t, a)
		require.Equal(t, 204, a.release(c.auth, "").code)
		require.Equal(t, 204, a.release(c.auth, "").code)
		require.Equal(t, core.EntryUsedUp, e.entry(t, c.cid).Status)
		n, err := e.rdb.Exists(bg, e.k.RvJti(admissionJti(t, adm))).Result()
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
	})
	t.Run("no bearer → 401", func(t *testing.T) {
		r := a.do("POST", "/wr/v1/release", nil, nil)
		require.Equal(t, 401, r.code, string(r.body))
	})
}

func TestReleaseOnEventQueue(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	ev := uuid.NewString()
	kE := core.NewKeys(ev)
	e.seedQueue(t, ev, time.Now().Add(-time.Minute))
	a := e.makeApp(t, nil)
	qE := "?q=" + ev

	cid, auth := e.token(t)
	r := a.do("POST", "/wr/v1/join"+qE, map[string]any{"turnstileToken": "pass"}, authH(auth))
	require.Equal(t, 200, r.code, string(r.body))
	ticket := r.json(t)["ticket"].(string)
	require.NoError(t, e.rdb.Set(bg, kE.Serving, 1, 0).Err())
	r = a.do("POST", "/wr/v1/redeem"+qE, map[string]any{"ticket": ticket}, authH(auth))
	require.Equal(t, 200, r.code, string(r.body))
	jti := admissionJti(t, r.json(t)["admission"].(string))

	// main has nothing of this buyer: release there is a no-op
	require.Equal(t, 204, a.release(auth, "").code)
	n, err := e.rdb.ZCard(bg, kE.Active).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	require.Equal(t, 204, a.release(auth, ev).code)
	n, err = e.rdb.ZCard(bg, kE.Active).Result()
	require.NoError(t, err)
	require.Zero(t, n)
	x, err := e.rdb.Exists(bg, kE.RvJti(jti)).Result()
	require.NoError(t, err)
	require.EqualValues(t, 1, x)
	en, err := store.New(e.rdb, ev).GetEntry(bg, cid)
	require.NoError(t, err)
	require.Equal(t, core.EntryUsedUp, en.Status)
}

// A release whose Lua ran but whose reply was lost (or whose ticket enqueue failed): the retry finds the
// entry USED_UP with the admission's jti and persists the ticket again, so PG does not keep it ADMITTED.
func TestReleaseRetryAfterLostReply(t *testing.T) {
	e := startEnv(t)
	sid := e.seed(t, "")
	a := e.makeApp(t, nil)

	c, adm := e.redeemCalled(t, a)
	require.NoError(t, a.writer.Flush(bg))
	require.Equal(t, core.EntryAdmitted, e.ticketRow(t, sid, c.cid).Status)

	// the first release: PG + Lua committed, nothing reached the ticket writer
	_, err := e.pool.Exec(bg, `UPDATE waiting_room_admission SET released_at = now(), revoked_at = now() WHERE jti = $1`,
		admissionJti(t, adm))
	require.NoError(t, err)
	ok, err := e.st.ReleaseAdmission(bg, c.cid, admissionJti(t, adm))
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, a.writer.Flush(bg))
	require.Equal(t, core.EntryAdmitted, e.ticketRow(t, sid, c.cid).Status, "precondition: PG still ADMITTED")

	r := a.release(c.auth, "")
	require.Equal(t, 204, r.code, string(r.body))
	require.NoError(t, a.writer.Flush(bg))
	require.Equal(t, core.EntryUsedUp, e.ticketRow(t, sid, c.cid).Status)
}
