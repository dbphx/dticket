//go:build int

package httpapi

// Port of apps/queue/test/http/internal.int.test.ts: internal routes (dev health, Redis failover events)
// and the http → controller failover bridge.

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/controller"
)

func TestInternal(t *testing.T) {
	e := startEnv(t)
	msg, _ := json.Marshal(map[string]string{"ElastiCache:FailoverComplete": "dticket-core-001"})
	snsFailover := map[string]any{"Type": "Notification", "Message": string(msg)}
	itok := map[string]string{"x-internal-token": "itok"}

	// ---------- POST /internal/dev/health ----------
	t.Run("sets DevMetrics (ts = now) and the Redis health hash the controller reads", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		before := time.Now().UnixMilli()
		r := a.do("POST", "/internal/dev/health", map[string]any{"holdP95Ms": 900, "pgCpu": 40, "api5xxPct": 0.5}, nil)
		require.Equal(t, 204, r.code, string(r.body))
		h, err := a.metrics.Read(bg)
		require.NoError(t, err)
		require.NotNil(t, h)
		require.Equal(t, 900.0, h.HoldP95Ms)
		require.Equal(t, 40.0, h.PgCpu)
		require.Equal(t, 0.5, h.Api5xxPct)
		require.GreaterOrEqual(t, h.Ts, before)
		fromRedis, err := adapters.NewRedisHealthMetrics(e.rdb, "main").Read(bg)
		require.NoError(t, err)
		require.Equal(t, h, fromRedis)
	})

	// review round 1 (minor): the dev health feeds one queue's brake (`q`, default main), not every queue's
	t.Run("q names the queue whose health hash is written; others untouched", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		ev := "01900000-0000-7000-8000-000000000011"
		r := a.do("POST", "/internal/dev/health?q="+ev, map[string]any{"holdP95Ms": 1, "pgCpu": 2, "api5xxPct": 100}, nil)
		require.Equal(t, 204, r.code, string(r.body))
		h, err := adapters.NewRedisHealthMetrics(e.rdb, ev).Read(bg)
		require.NoError(t, err)
		require.NotNil(t, h)
		require.Equal(t, 100.0, h.Api5xxPct)
		h, err = adapters.NewRedisHealthMetrics(e.rdb, "main").Read(bg)
		require.NoError(t, err)
		require.Nil(t, h, "main's hash is not written")
		r = a.do("POST", "/internal/dev/health?q=bad", map[string]any{"holdP95Ms": 1, "pgCpu": 2, "api5xxPct": 0}, nil)
		require.Equal(t, 400, r.code)
	})

	t.Run("rejects a bad body with 400", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		r := a.do("POST", "/internal/dev/health", map[string]any{"holdP95Ms": "x"}, nil)
		require.Equal(t, 400, r.code)
		require.Equal(t, "BAD_REQUEST", r.errCode(t))
		require.Equal(t, map[string]any{"issues": []any{"holdP95Ms: Expected number, received string", "pgCpu: Required", "api5xxPct: Required"}},
			r.errDetails(t))
	})

	t.Run("is not registered in production", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, func(d *Deps) { d.NodeEnv = "production" })
		r := a.do("POST", "/internal/dev/health", map[string]any{"holdP95Ms": 1, "pgCpu": 1, "api5xxPct": 0}, nil)
		require.Equal(t, 404, r.code)
	})

	// ---------- POST /internal/redis-events → controller (bridge) ----------
	t.Run("requires X-Internal-Token", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		for _, h := range []map[string]string{{}, {"x-internal-token": "nope"}} {
			r := a.do("POST", "/internal/redis-events", map[string]any{"type": "FAILOVER"}, h)
			require.Equal(t, 401, r.code)
		}
		n, err := e.rdb.Exists(bg, "wr:main:failoverEvent").Result()
		require.NoError(t, err)
		require.Zero(t, n)
	})

	t.Run("401 when INTERNAL_TOKEN is unset, even with an empty header", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, func(d *Deps) { d.InternalToken = "" })
		r := a.do("POST", "/internal/redis-events", map[string]any{"type": "FAILOVER"}, map[string]string{"x-internal-token": ""})
		require.Equal(t, 401, r.code)
	})

	t.Run("SNS failover → key in Redis → recovery.needed() picks it up, clears it with a compare", func(t *testing.T) {
		e.seed(t, "")
		require.NoError(t, e.rdb.Set(bg, e.k.Boot, "b", 0).Err())
		a := e.makeApp(t, nil)
		r := a.do("POST", "/internal/redis-events", snsFailover, itok)
		require.Equal(t, 202, r.code)
		require.JSONEq(t, `{"accepted":true,"type":"FAILOVER"}`, string(r.body))
		n, _ := e.rdb.Exists(bg, "wr:main:failoverEvent").Result()
		require.Equal(t, int64(1), n)
		sink := &adapters.RedisEventSink{}
		recovery := controller.NewRecoveryJob(controller.RecoveryDeps{Store: e.st, Repo: e.repo, Sink: sink,
			Opening: controller.NewOpeningJob(controller.OpeningDeps{Store: e.st, Repo: e.repo})})
		need, err := recovery.NeededLive(bg)
		require.NoError(t, err)
		require.True(t, need)
		require.True(t, sink.Pending())
		require.Equal(t, "FAILOVER", sink.Last().Type)
		n, _ = e.rdb.Exists(bg, "wr:main:failoverEvent").Result()
		require.Zero(t, n)
		sink.ClearAll()
		need, err = recovery.NeededLive(bg)
		require.NoError(t, err)
		require.False(t, need)
	})

	t.Run("SNS posts text/plain: the JSON string body is accepted", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		raw, _ := json.Marshal(snsFailover)
		r := a.do("POST", "/internal/redis-events", string(raw), map[string]string{"x-internal-token": "itok", "content-type": "text/plain; charset=UTF-8"})
		require.Equal(t, 202, r.code, string(r.body))
	})

	t.Run("accepts {type} directly (REBOOT) and ignores unrelated SNS messages", func(t *testing.T) {
		e.seed(t, "")
		a := e.makeApp(t, nil)
		r := a.do("POST", "/internal/redis-events", map[string]any{"type": "REBOOT"}, itok)
		require.Equal(t, 202, r.code)
		raw, err := e.rdb.Get(bg, "wr:main:failoverEvent").Result()
		require.NoError(t, err)
		var ev map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &ev))
		require.Equal(t, "REBOOT", ev["type"])
		require.NoError(t, e.rdb.Del(bg, "wr:main:failoverEvent").Err())
		m, _ := json.Marshal(map[string]string{"ElastiCache:SnapshotComplete": "x"})
		r = a.do("POST", "/internal/redis-events", map[string]any{"Type": "Notification", "Message": string(m)}, itok)
		require.Equal(t, 200, r.code)
		require.JSONEq(t, `{"ignored":true}`, string(r.body))
		n, _ := e.rdb.Exists(bg, "wr:main:failoverEvent").Result()
		require.Zero(t, n)
	})

	t.Run("take() never deletes an event written after it was read", func(t *testing.T) {
		e.seed(t, "")
		require.NoError(t, e.st.PublishFailoverEvent(bg, adapters.RedisEvent{Type: "FAILOVER", At: 1}))
		raw, err := e.rdb.Get(bg, "wr:main:failoverEvent").Result()
		require.NoError(t, err)
		require.NoError(t, e.st.PublishFailoverEvent(bg, adapters.RedisEvent{Type: "REBOOT", At: 2}))
		ok, err := e.st.ClearFailoverEvent(bg, raw)
		require.NoError(t, err)
		require.False(t, ok)
		ev, err := e.st.TakeFailoverEvent(bg)
		require.NoError(t, err)
		require.Equal(t, &adapters.RedisEvent{Type: "REBOOT", At: 2}, ev)
		ev, err = e.st.TakeFailoverEvent(bg)
		require.NoError(t, err)
		require.Nil(t, ev)
	})
}
