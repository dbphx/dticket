//go:build int

package adapters

import (
	"testing"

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
