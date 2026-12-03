//go:build int

package adapters

import (
	"testing"
	"time"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/stretchr/testify/require"
)

func TestRedisHealthMetricsRoundTrip(t *testing.T) {
	rdb, err := platform.NewRedis(testkit.StartRedis(t), platform.RedisTuning{})
	require.NoError(t, err)
	defer rdb.Close()
	m := NewRedisHealthMetrics(rdb, "main")
	h, err := m.Read(ctx)
	require.NoError(t, err)
	require.Nil(t, h)
	want := core.Health{HoldP95Ms: 120.5, PgCpu: 40, Api5xxPct: 0.25, Ts: 1_700_000_000_000}
	require.NoError(t, m.Write(ctx, want))
	h, err = m.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, &want, h)
	require.Equal(t, "120.5", rdb.HGet(ctx, "wr:main:health", "holdP95Ms").Val())
	// a corrupt field reads as no health, like the TS Number.isFinite check
	require.NoError(t, rdb.HSet(ctx, "wr:main:health", "pgCpu", "abc").Err())
	h, err = m.Read(ctx)
	require.NoError(t, err)
	require.Nil(t, h)
}

func TestPgOutboxSourcePollPaid(t *testing.T) {
	pool, err := platform.NewPGPool(ctx, testkit.StartPG(t), 4, 5*time.Second)
	require.NoError(t, err)
	defer pool.Close()

	const sid, cid, jti = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	_, err = pool.Exec(ctx, `INSERT INTO waiting_room_session (id, epoch, state, prequeue_at, opens_at, rate, created_by)
		VALUES ($1, 1, 'ACTIVE', now(), now(), 10, $2)`, sid, cid)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO waiting_room_admission (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at)
		VALUES ($1, $2, $3, 1, 'k', 't', now() - interval '1 minute', now() + interval '10 minutes')`, jti, sid, cid)
	require.NoError(t, err)

	src := NewPgOutboxSource(pool)
	src.SettleMs = 0

	empty, err := src.PollPaid(ctx, nil, 10)
	require.NoError(t, err)
	require.Equal(t, 0, empty.Count)
	require.Nil(t, empty.Last)
	require.Empty(t, empty.Releases)

	// order.expired is never read; a non-uuid customerId never matches
	_, err = InsertOrderEvent(ctx, pool, "order.expired", map[string]string{"customerId": cid}, "")
	require.NoError(t, err)
	_, err = InsertOrderEvent(ctx, pool, OrderPaid, map[string]string{"customerId": "not-a-uuid"}, "")
	require.NoError(t, err)
	id, err := InsertOrderEvent(ctx, pool, OrderPaid, map[string]string{"customerId": cid}, "order")
	require.NoError(t, err)
	time.Sleep(20 * time.Millisecond)

	b, err := src.PollPaid(ctx, nil, 10)
	require.NoError(t, err)
	require.Equal(t, 2, b.Count)
	require.Len(t, b.Releases, 1)
	// the admission's remaining lifetime (≈ 10 min): the rv:{jti} ttl when e:{cid} no longer holds the jti
	require.Greater(t, b.Releases[0].TtlMs, int64(590_000))
	require.LessOrEqual(t, b.Releases[0].TtlMs, int64(600_000))
	b.Releases[0].TtlMs = 0
	// no admissionJti in the payload: the customer match, slot only (End false)
	require.Equal(t, []OrderRelease{{CustomerID: cid, Jti: jti, QueueID: "main"}}, b.Releases)
	require.NotNil(t, b.Last)
	require.Equal(t, id, b.Last.ID)
	require.NotEmpty(t, b.Last.CreatedAt)

	// the overlap window re-reads the paid event after the cursor moved; the batch itself is empty
	again, err := src.PollPaid(ctx, b.Last, 10)
	require.NoError(t, err)
	require.Equal(t, 0, again.Count)
	require.Nil(t, again.Last)
	require.Len(t, again.Releases, 1)
	again.Releases[0].TtlMs = 0
	require.Equal(t, b.Releases, again.Releases)

	// a released admission is not released again
	_, err = pool.Exec(ctx, `UPDATE waiting_room_admission SET released_at = now() WHERE jti = $1`, jti)
	require.NoError(t, err)
	done, err := src.PollPaid(ctx, b.Last, 10)
	require.NoError(t, err)
	require.Empty(t, done.Releases)

	// an ENDED session's admissions are out of reach (its queue's Redis no longer holds them)
	_, err = pool.Exec(ctx, `UPDATE waiting_room_admission SET released_at = NULL WHERE jti = $1`, jti)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, sid)
	require.NoError(t, err)
	ended, err := src.PollPaid(ctx, b.Last, 10)
	require.NoError(t, err)
	require.Empty(t, ended.Releases)
}
