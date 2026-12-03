//go:build int

package httpapi

// The flag-recorder half of apps/queue/test/admin/admin.int.test.ts "flags (§8.2)" (the admin listing and
// dismiss are Task 9): rows land in waiting_room_flag; flags never revoke and never block a join.

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

type flagRow struct {
	customerID, rule, status string
	score                    int
}

func (e *env) flagRows(t *testing.T, sid string) []flagRow {
	t.Helper()
	rows, err := e.pool.Query(bg, `SELECT customer_id::text, rule, score, status FROM waiting_room_flag WHERE session_id = $1 ORDER BY created_at`, sid)
	require.NoError(t, err)
	defer rows.Close()
	var out []flagRow
	for rows.Next() {
		var r flagRow
		require.NoError(t, rows.Scan(&r.customerID, &r.rule, &r.score, &r.status))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestFlags(t *testing.T) {
	e := startEnv(t)

	t.Run("DEVICE_FANOUT fires at 4th account on same device_hash; no auto-revoke", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		var cids []string
		for range 4 {
			cid, auth := e.token(t)
			cids = append(cids, cid)
			require.Equal(t, 200, a.join(auth, nil, "x-device-hash", "dev-1").code)
		}
		a.srv.Flags().Settle()
		a.srv.Flags().Flush(bg)
		rows := e.flagRows(t, sid)
		require.Equal(t, []flagRow{{customerID: cids[3], rule: "DEVICE_FANOUT", score: 50, status: "OPEN"}}, rows)
		n, _ := e.rdb.Exists(bg, e.k.RvCid(cids[3])).Result()
		require.Zero(t, n)
		require.Equal(t, core.EntryWaiting, e.entry(t, cids[3]).Status)
		var revs int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*)::int FROM waiting_room_revocation`).Scan(&revs))
		require.Zero(t, revs)
	})

	// round 3: the activity index (fl:*) is per session: the previous session's joins from an IP or device
	// do not count toward the next session's fan-out rules
	t.Run("the activity index is keyed by session", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		f := a.srv.Flags()
		ip, dev := "198.51.100.20", "dev-carry"
		ev := func(cid string) controller.JoinEvent {
			return controller.JoinEvent{Kind: "join", Cid: cid, IP: &ip, DeviceHash: &dev, At: time.Now().UnixMilli()}
		}
		for range 5 {
			_, err := f.joinIndex(bg, e.k, "session-a", ev(uuid.NewString()))
			require.NoError(t, err)
		}
		r, err := f.joinIndex(bg, e.k, "session-b", ev(uuid.NewString()))
		require.NoError(t, err)
		require.EqualValues(t, 1, r.IPAccounts)
		require.EqualValues(t, 1, r.DeviceAccounts)
		r, err = f.joinIndex(bg, e.k, "session-a", ev(uuid.NewString()))
		require.NoError(t, err)
		require.EqualValues(t, 6, r.IPAccounts)
	})

	t.Run("flag evaluation never blocks join: a recorder failure still answers 200", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		a.srv.svc.flags = nil // OnJoin on a nil recorder would panic; flag() must swallow it
		a.srv.svc.flag(func() { panic("boom") })
		_, auth := e.token(t)
		require.Equal(t, 200, a.join(auth, nil).code)
	})

	t.Run("NEW_ACCOUNT_BURST uses the account_created_at claim from the access token", func(t *testing.T) {
		now := time.Now()
		sid := e.seed(t, "PREQUEUE", withState(core.StatePrequeue), func(c *store.WrCfg) { c.PrequeueAt = now.UnixMilli() - 30_000 })
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET prequeue_at = now() - interval '30 seconds' WHERE id = $1`, sid)
		require.NoError(t, err)
		a := e.makeApp(t, nil)
		last := ""
		for i := range 22 {
			created := time.Now().Unix() - 3600
			cid, auth := e.idp.token(t, tokenOpts{accountCreatedAt: &created})
			last = cid
			// same /24 via the trusted proxy hop
			r := a.join(auth, nil, "x-forwarded-for", fmt.Sprintf("203.0.113.%d", i+1))
			require.Equal(t, 200, r.code, string(r.body))
			a.srv.Flags().Settle()
		}
		a.srv.Flags().Flush(bg)
		var burst []string
		for _, r := range e.flagRows(t, sid) {
			if r.rule == "NEW_ACCOUNT_BURST" {
				burst = append(burst, r.customerID)
			}
		}
		require.Equal(t, []string{last}, burst)
	})

	fastRedeems := func(t *testing.T, a *app, n int, hdr ...string) []string {
		t.Helper()
		var cids []string
		for range n {
			cid, auth := e.token(t)
			cids = append(cids, cid)
			j := a.join(auth, nil, hdr...).json(t)
			seq := int64(j["seq"].(float64))
			e.setServing(t, seq)
			e.addPassed(t, 5_000, seq)
			e.setActiveClock(t, 5_100)
			r := a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j["ticket"], "turnstileToken": "pass"}, authH(auth, hdr...))
			require.Equal(t, 200, r.code, string(r.body))
			a.srv.Flags().Settle()
		}
		a.srv.Flags().Flush(bg)
		return cids
	}
	superhuman := func(t *testing.T, sid string) []string {
		var hits []string
		for _, r := range e.flagRows(t, sid) {
			if r.rule == "SUPERHUMAN_REDEEM" {
				hits = append(hits, r.customerID)
			}
		}
		return hits
	}

	t.Run("SUPERHUMAN_REDEEM: three accounts on one device redeem within 300 ms of the call (F7)", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		cids := fastRedeems(t, a, 3, "x-device-hash", "dev-fast")
		require.Equal(t, []string{cids[2]}, superhuman(t, sid))
	})

	// GO-API-124 F7 (stress R7): accounts sharing only an IP (CGNAT, an office) are not a fast-redeem ring
	t.Run("SUPERHUMAN_REDEEM: fast redeems of accounts sharing only an IP are not flagged (F7)", func(t *testing.T) {
		sid := e.seed(t, "")
		a := e.makeApp(t, nil)
		fastRedeems(t, a, 4)
		require.Empty(t, superhuman(t, sid))
	})
}
