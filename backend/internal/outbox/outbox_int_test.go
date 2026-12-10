//go:build int

package outbox_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/outbox"
	"github.com/dticket/backend/internal/platform/kafkax"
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

func TestAddWithStoresHeaders(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testkit.StartPG(t))
	require.NoError(t, err)
	defer pool.Close()
	in := func(f func(tx pgx.Tx) error) error { return pgx.BeginFunc(ctx, pool, f) }

	require.NoError(t, in(func(tx pgx.Tx) error {
		return outbox.AddWith(ctx, tx, "order", "o1", "order.paid", map[string]any{"orderId": "o1"},
			map[string]string{kafkax.HeaderVertical: "merch", kafkax.HeaderIdempotencyKey: "saga-1:FULFIL:do"})
	}))
	var h string
	require.NoError(t, pool.QueryRow(ctx, `SELECT headers::text FROM outbox WHERE key = 'o1'`).Scan(&h))
	require.JSONEq(t, `{"dt-vertical":"merch","dt-idempotency-key":"saga-1:FULFIL:do"}`, h)

	require.NoError(t, in(func(tx pgx.Tx) error {
		return outbox.Add(ctx, tx, "order", "o2", "order.paid", map[string]any{"orderId": "o2"})
	}))
	var isNull bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT headers IS NULL FROM outbox WHERE key = 'o2'`).Scan(&isNull))
	require.True(t, isNull, "Add writes NULL")

	for i, hs := range []map[string]string{nil, {}} {
		key := fmt.Sprintf("n%d", i)
		require.NoError(t, in(func(tx pgx.Tx) error {
			return outbox.AddWith(ctx, tx, "order", key, "order.paid", map[string]any{}, hs)
		}))
		require.NoError(t, pool.QueryRow(ctx, `SELECT headers IS NULL FROM outbox WHERE key = $1`, key).Scan(&isNull))
		require.True(t, isNull, "nil / empty headers write NULL")
	}

	for name, hs := range map[string]map[string]string{
		"forbidden name": {"dt-event-id": "x"},
		"one bad of two": {kafkax.HeaderVertical: "merch", "traceparent": "x"},
		"empty value":    {kafkax.HeaderVertical: ""},
	} {
		err := in(func(tx pgx.Tx) error {
			return outbox.AddWith(ctx, tx, "order", "bad", "order.paid", map[string]any{}, hs)
		})
		require.Error(t, err, name)
	}
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE key = 'bad'`).Scan(&n))
	require.Zero(t, n, "an error inserts nothing")
}
