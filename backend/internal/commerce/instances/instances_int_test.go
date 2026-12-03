//go:build int

package instances

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
)

func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	p, err := pgxpool.New(context.Background(), testkit.StartPG(t))
	require.NoError(t, err)
	t.Cleanup(p.Close)
	return p
}

func TestCounter_CountsLiveInstances(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	a := New(pool, "a", Options{})
	b := New(pool, "b", Options{})
	require.NoError(t, a.beat(ctx))
	require.NoError(t, b.beat(ctx))
	require.NoError(t, a.beat(ctx))
	require.NoError(t, b.beat(ctx))
	require.Equal(t, 2, a.Count())
	require.Equal(t, 2, b.Count())
}

func TestCounter_ExpiresStale(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `INSERT INTO commerce.instance_heartbeat (instance_id, seen_at) VALUES ('old', now() - interval '20 seconds')`)
	require.NoError(t, err)
	a := New(pool, "a", Options{})
	require.NoError(t, a.beat(ctx))
	require.Equal(t, 1, a.Count())
}

func TestCounter_FallbackOnError(t *testing.T) {
	pool := newPool(t)
	pool.Close()
	c := New(pool, "a", Options{Fallback: 3})
	require.Error(t, c.beat(context.Background()))
	require.Equal(t, 3, c.Count())
}

func TestCounter_CountNeverQueries(t *testing.T) {
	pool := newPool(t)
	c := New(pool, "a", Options{})
	require.NoError(t, c.beat(context.Background()))
	pool.Close()
	start := time.Now()
	for i := 0; i < 1000; i++ {
		require.Equal(t, 1, c.Count())
	}
	require.Less(t, time.Since(start), 10*time.Millisecond)
}

func TestCounter_StaleCountFallsBack(t *testing.T) {
	pool := newPool(t)
	now := time.Now()
	c := New(pool, "a", Options{Fallback: 5, Now: func() time.Time { return now }})
	require.NoError(t, c.beat(context.Background()))
	require.Equal(t, 1, c.Count())
	now = now.Add(31 * time.Second) // > 2×Window since the last good count
	require.Equal(t, 5, c.Count())
}

func TestCounter_Cleanup(t *testing.T) {
	pool := newPool(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `INSERT INTO commerce.instance_heartbeat (instance_id, seen_at) VALUES ('ancient', now() - interval '2 hours')`)
	require.NoError(t, err)
	c := New(pool, "a", Options{})
	require.NoError(t, c.beat(ctx))
	require.NoError(t, c.Cleanup(ctx))
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM commerce.instance_heartbeat`).Scan(&n))
	require.Equal(t, 1, n)
}
