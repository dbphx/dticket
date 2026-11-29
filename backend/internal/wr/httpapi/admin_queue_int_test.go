//go:build int

package httpapi

// Per-event waiting rooms: the admin acts on the queue of the session it is asked about, not on main.

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/admin"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

func TestAdminActsOnSessionQueue(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	a := e.makeApp(t, nil)
	ev := uuid.NewString()
	k := core.NewKeys(ev)
	id := sid(a.create(t, map[string]any{"eventId": ev}))
	e.setState(t, id, "ACTIVE")
	// the event's queue runs the session; main has no cfg at all (OFF)
	c := defaultCfg()
	c.SessionID, c.State, c.Rate, c.MaxActive = id, core.StateActive, 100, 30_000
	require.NoError(t, e.rdb.HSet(bg, k.Cfg, store.CfgToHash(c)).Err())
	require.NoError(t, e.rdb.Set(bg, k.Ceiling, 60_000, 0).Err())
	require.NoError(t, e.rdb.Set(bg, k.Issued, 500, 0).Err())
	require.NoError(t, e.rdb.Set(bg, k.Serving, 200, 0).Err())

	t.Run("live reads the event queue while main is OFF", func(t *testing.T) {
		r := a.api("GET", adminBase+"/"+id+"/live", nil)
		require.Equal(t, 200, r.code, string(r.body))
		m := r.json(t)
		require.Equal(t, true, m["live"])
		require.EqualValues(t, 500, m["issued"])
		require.EqualValues(t, 300, m["waiting"])
		require.EqualValues(t, 30_000, m["maxActive"])
	})

	t.Run("end counts the event queue's backlog", func(t *testing.T) {
		r := a.action(id, "end", nil)
		require.Equal(t, 409, r.code, string(r.body))
		require.EqualValues(t, 300, r.json(t)["error"].(map[string]any)["details"].(map[string]any)["waiting"])
	})

	t.Run("revoke writes the event queue's keys, not main's", func(t *testing.T) {
		cid, _ := e.token(t)
		r := a.api("POST", adminBase+"/"+id+"/revoke", map[string]any{"customerIds": []string{cid}, "reason": "r"})
		require.Equal(t, 200, r.code, string(r.body))
		require.EqualValues(t, 1, e.rdb.Exists(bg, k.RvCid(cid)).Val())
		require.EqualValues(t, 0, e.rdb.Exists(bg, e.k.RvCid(cid)).Val())
	})

	t.Run("block revokes in every live queue", func(t *testing.T) {
		mid := e.insertSession(t, "ACTIVE", 7)
		mc := defaultCfg()
		mc.SessionID, mc.State = mid, core.StateActive
		require.NoError(t, e.rdb.HSet(bg, e.k.Cfg, store.CfgToHash(mc)).Err())
		cid, _ := e.token(t)
		_, err := e.pool.Exec(bg, `INSERT INTO identity.customer (id, email) VALUES ($1, $2)`, cid, cid+"@x.vn")
		require.NoError(t, err)
		r := a.api("POST", "/admin/v1/waiting-room/customers/"+cid+"/block", map[string]any{"reason": "fraud"})
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, mid, r.json(t)["sessionId"])
		require.EqualValues(t, 1, e.rdb.Exists(bg, k.RvCid(cid)).Val(), "event queue")
		require.EqualValues(t, 1, e.rdb.Exists(bg, e.k.RvCid(cid)).Val(), "main queue")
		require.NoError(t, e.rdb.Del(bg, e.k.Cfg).Err())
	})

	t.Run("report takes called from the event queue", func(t *testing.T) {
		r := a.api("GET", adminBase+"/"+id+"/report", nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.EqualValues(t, 200, r.json(t)["called"])
	})

	t.Run("live survives a PG outage for a fresh service whose registry knows the queue", func(t *testing.T) {
		down := &downAdminRepo{Repo: e.repo}
		down.down.Store(true)
		reg := store.NewRegistry(e.rdb)
		reg.For(ev) // a queue this process has a store for
		svc := admin.New(admin.Deps{Repo: down, Store: e.st, Stores: reg, Qid: "main"})
		out, err := svc.Live(bg, id)
		require.NoError(t, err)
		ls, ok := out.(admin.LiveStats)
		require.True(t, ok, "%T", out)
		require.EqualValues(t, 500, ls.Issued)
		require.Nil(t, ls.PgState)

		// a registry that does not know the queue: 503 path (an error), never main's numbers
		bare := admin.New(admin.Deps{Repo: down, Store: e.st, Stores: store.NewRegistry(e.rdb), Qid: "main"})
		_, err = bare.Live(bg, id)
		require.Error(t, err)
	})
}
