//go:build int

package httpapi

// GO-API-75 follow-ups of the gate switch: the ON retry after a 23505 whose winner already ended, the OFF
// Redis read outside the locks, and the GET live numbers of this session only.

import (
	"context"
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

// racingGateRepo: before each of the first `races` creates, a "concurrent" ON commits a live session for the
// event; the create then hits wrs_one_live (23505) and the competitor is switched off again before the
// caller can re-read it.
type racingGateRepo struct {
	admin.Repo
	e     *env
	t     *testing.T
	races int
	n     atomic.Int32
}

func (r *racingGateRepo) CreateSession(ctx context.Context, s pg.NewSession, c pg.Querier) (*pg.SessionRow, error) {
	if int(r.n.Add(1)) > r.races {
		return r.Repo.CreateSession(ctx, s, c)
	}
	other, err := r.Repo.CreateSession(bg, s, nil) // committed: the concurrent winner
	require.NoError(r.t, err)
	row, err := r.Repo.CreateSession(ctx, s, c)
	_, uerr := r.e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, other.ID)
	require.NoError(r.t, uerr)
	return row, err
}

type txFlagRepo struct {
	admin.Repo
	inTx *atomic.Bool
}

func (r *txFlagRepo) Tx(ctx context.Context, fn func(q pg.Querier) error) error {
	return r.Repo.Tx(ctx, func(q pg.Querier) error {
		r.inTx.Store(true)
		defer r.inTx.Store(false)
		return fn(q)
	})
}

// cfgReadHook records, for every Redis command on key, whether the admin had a PG transaction open.
type cfgReadHook struct {
	key       string
	inTx      *atomic.Bool
	reads     atomic.Int32
	readsInTx atomic.Int32
}

func (h *cfgReadHook) see(cmd redis.Cmder) {
	for _, a := range cmd.Args() {
		if s, ok := a.(string); ok && s == h.key {
			h.reads.Add(1)
			if h.inTx.Load() {
				h.readsInTx.Add(1)
			}
		}
	}
}

func (h *cfgReadHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *cfgReadHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error { h.see(cmd); return next(ctx, cmd) }
}
func (h *cfgReadHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, c := range cmds {
			h.see(c)
		}
		return next(ctx, cmds)
	}
}

func TestGateFollowUps(t *testing.T) {
	e := startEnv(t)
	e.reset(t)

	t.Run("on: a 23505 whose winner already ended retries the create once", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		rr := &racingGateRepo{Repo: e.repo, e: e, t: t, races: 1}
		a := e.makeApp(t, func(d *Deps) { d.AdminRepo = rr })
		r := a.api("POST", gateBase+"/"+ev+"/on", nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.EqualValues(t, 2, rr.n.Load(), "one retry")
		require.Equal(t, 1, e.liveCount(t, ev))
		var live string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text FROM waiting_room_session WHERE queue_id = $1 AND state <> 'ENDED'`, ev).Scan(&live))
		require.Equal(t, live, r.json(t)["id"])
		require.Equal(t, 1, e.gateAudit(t, "WR_GATE_ON", ev))
	})

	t.Run("on: the retry losing the same way again → 409, nothing left live", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		rr := &racingGateRepo{Repo: e.repo, e: e, t: t, races: 2}
		a := e.makeApp(t, func(d *Deps) { d.AdminRepo = rr })
		r := a.api("POST", gateBase+"/"+ev+"/on", nil)
		require.Equal(t, 409, r.code, string(r.body))
		require.Equal(t, "CONFLICT", r.json(t)["error"].(map[string]any)["code"])
		require.EqualValues(t, 2, rr.n.Load())
		require.Equal(t, 0, e.liveCount(t, ev))
		require.Equal(t, 0, e.gateAudit(t, "WR_GATE_ON", ev))
	})

	t.Run("off: the queue size is read from Redis before the transaction takes its locks", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		inTx := &atomic.Bool{}
		hook := &cfgReadHook{key: core.NewKeys(ev).Cfg, inTx: inTx}
		rdb := redis.NewClient(e.rdb.Options())
		t.Cleanup(func() { _ = rdb.Close() })
		rdb.AddHook(hook)
		a := e.makeApp(t, func(d *Deps) {
			d.AdminRepo = &txFlagRepo{Repo: e.repo, inTx: inTx}
			d.Redis = rdb
		})
		on := a.api("POST", gateBase+"/"+ev+"/on", nil).json(t)
		id := on["id"].(string)
		e.setState(t, id, "ACTIVE")
		k := core.NewKeys(ev)
		c := defaultCfg()
		c.SessionID, c.State = id, core.StateActive
		require.NoError(t, e.rdb.HSet(bg, k.Cfg, store.CfgToHash(c)).Err())
		require.NoError(t, e.rdb.Set(bg, k.Issued, 12, 0).Err())
		require.NoError(t, e.rdb.Set(bg, k.Serving, 5, 0).Err())

		off := a.api("POST", gateBase+"/"+ev+"/off", nil)
		require.Equal(t, 200, off.code, string(off.body))
		require.Positive(t, hook.reads.Load())
		require.Zero(t, hook.readsInTx.Load(), "no Redis read while the session / event locks are held")
		var details string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT details::text FROM audit_log WHERE action = 'WR_GATE_OFF' AND target = $1`, ev).Scan(&details))
		require.Contains(t, details, `"waiting": 7`)
		require.Contains(t, details, `"unknown": false`)
	})

	t.Run("GET: the live numbers are this session's only", func(t *testing.T) {
		a := e.makeApp(t, nil)
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		on := a.api("POST", gateBase+"/"+ev+"/on", nil).json(t)
		k := core.NewKeys(ev)
		// Redis still runs a previous session of the queue (the controller has not ticked yet)
		c := defaultCfg()
		c.SessionID, c.State, c.MaxActive = uuid.NewString(), core.StateActive, 500
		require.NoError(t, e.rdb.HSet(bg, k.Cfg, store.CfgToHash(c)).Err())
		require.NoError(t, e.rdb.Set(bg, k.Issued, 40, 0).Err())
		require.NoError(t, e.rdb.Set(bg, k.Serving, 10, 0).Err())
		m := a.api("GET", gateBase+"/"+ev, nil).json(t)
		require.Equal(t, true, m["on"])
		require.Equal(t, map[string]any{"waiting": float64(0), "activeAdmissions": float64(0), "carried": float64(0), "maxActive": float64(0)}, m["live"])
		// once the cfg is this session's, its numbers show
		c.SessionID = on["id"].(string)
		require.NoError(t, e.rdb.HSet(bg, k.Cfg, store.CfgToHash(c)).Err())
		live := a.api("GET", gateBase+"/"+ev, nil).json(t)["live"].(map[string]any)
		require.EqualValues(t, 30, live["waiting"])
		require.EqualValues(t, 500, live["maxActive"])
	})

	t.Run("the settings of a live gate: the session PATCH takes maxActive, rate, burst and admissionTtlS", func(t *testing.T) {
		a := e.makeApp(t, nil)
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		id := a.api("POST", gateBase+"/"+ev+"/on", nil).json(t)["id"].(string)
		r := a.api("PATCH", "/admin/v1/waiting-room/sessions/"+id, map[string]any{"maxActive": 1, "rate": 80, "burst": 40, "admissionTtlS": 600})
		require.Equal(t, 200, r.code, string(r.body))
		s := r.json(t)
		require.EqualValues(t, 1, s["maxActive"])
		require.EqualValues(t, 80, s["rate"])
		require.EqualValues(t, 40, s["burst"])
		require.EqualValues(t, 600, s["admissionTtlS"])
	})

	t.Run("Redis down: GET still answers the switch from PG (numbers unavailable) and OFF still works", func(t *testing.T) {
		up := e.makeApp(t, nil)
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		id := up.api("POST", gateBase+"/"+ev+"/on", nil).json(t)["id"].(string)
		e.setState(t, id, "ACTIVE") // running: OFF wants the queue size from Redis
		dead := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 200 * time.Millisecond, MaxRetries: -1})
		t.Cleanup(func() { _ = dead.Close() })
		a := e.makeApp(t, func(d *Deps) { d.Redis = dead })
		r := a.api("GET", gateBase+"/"+ev, nil)
		require.Equal(t, 200, r.code, string(r.body))
		m := r.json(t)
		require.Equal(t, true, m["on"])
		require.Equal(t, id, m["session"].(map[string]any)["id"])
		require.Equal(t, map[string]any{"waiting": float64(0), "activeAdmissions": float64(0), "carried": float64(0),
			"maxActive": float64(0), "unavailable": true}, m["live"])
		off := a.api("POST", gateBase+"/"+ev+"/off", nil)
		require.Equal(t, 200, off.code, string(off.body))
		require.Equal(t, "ENDED", off.json(t)["session"].(map[string]any)["state"])
		require.Equal(t, 0, e.liveCount(t, ev))
		var details string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT details::text FROM audit_log WHERE action = 'WR_GATE_OFF' AND target = $1`, ev).Scan(&details))
		require.Contains(t, details, `"unknown": true`)
	})
}
