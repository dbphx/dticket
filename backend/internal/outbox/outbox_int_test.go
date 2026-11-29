//go:build int

package outbox_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/outbox"
	"github.com/dticket/backend/internal/testkit"
)

func TestOutboxAdd(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testkit.StartPG(t))
	require.NoError(t, err)
	defer pool.Close()

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, outbox.Add(ctx, tx, "order:1", "o1", "order.paid", map[string]any{"customerId": "c1", "orderId": "o1"}))
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox`).Scan(&n))
	require.Equal(t, 0, n, "not visible before commit")
	require.NoError(t, tx.Commit(ctx))

	var agg, typ, cid, ver string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT aggregate, type, payload->>'customerId', substr(id::text,15,1) FROM outbox`).Scan(&agg, &typ, &cid, &ver))
	require.Equal(t, "order:1", agg)
	require.Equal(t, "order.paid", typ)
	require.Equal(t, "c1", cid)
	require.Equal(t, "7", ver, "uuid v7")
	var key string
	var pending bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT key, published_at IS NULL FROM outbox`).Scan(&key, &pending))
	require.Equal(t, "o1", key)
	require.True(t, pending, "the relay publishes it later")

	tx, err = pool.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, outbox.Add(ctx, tx, "order:2", "o2", "order.paid", map[string]any{"customerId": "c2"}))
	require.NoError(t, tx.Rollback(ctx))
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox`).Scan(&n))
	require.Equal(t, 1, n)
}
