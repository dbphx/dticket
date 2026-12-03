//go:build int

package migrations_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/migrations"
)

// GO-API-124 review round 1, item 2: commerce 00006 adds orders.admission_dup and marks old duplicates (in a
// transaction); 00007 builds orders_one_live_per_admission CONCURRENTLY (no transaction), dropping an INVALID
// leftover of a failed build first. A database where the first layout of 00006 already built the index (the dev
// DB) runs 00007 as a no-op.
func TestOrdersOneLivePerAdmissionIndex(t *testing.T) {
	ctx := context.Background()
	u := freshDB(t, "admission_index")
	require.NoError(t, migrations.UpAll(ctx, u))
	conn, err := pgx.Connect(ctx, u)
	require.NoError(t, err)
	defer conn.Close(ctx)

	index := func(t *testing.T) (n int, valid, unique bool) {
		t.Helper()
		require.NoError(t, conn.QueryRow(ctx, `SELECT count(*), coalesce(bool_and(i.indisvalid), false), coalesce(bool_and(i.indisunique), false)
		  FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_namespace ns ON ns.oid = c.relnamespace
		  WHERE ns.nspname = 'commerce' AND c.relname = 'orders_one_live_per_admission'`).Scan(&n, &valid, &unique))
		return
	}
	build := func(t *testing.T) { // what the first layout of 00006 built, in its transaction
		t.Helper()
		_, err := conn.Exec(ctx, `CREATE UNIQUE INDEX orders_one_live_per_admission ON commerce.orders (admission_jti)
		  WHERE admission_jti IS NOT NULL AND status NOT IN ('EXPIRED', 'CANCELLED') AND NOT admission_dup`)
		require.NoError(t, err)
	}

	t.Run("fresh database: the column and a valid unique index", func(t *testing.T) {
		n, valid, unique := index(t)
		require.Equal(t, 1, n)
		require.True(t, valid)
		require.True(t, unique)
		var col bool
		require.NoError(t, conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		  WHERE table_schema = 'commerce' AND table_name = 'orders' AND column_name = 'admission_dup')`).Scan(&col))
		require.True(t, col)
	})

	t.Run("the dev database (index built by the first 00006): 00007 is a no-op", func(t *testing.T) {
		require.NoError(t, migrations.DownTo(ctx, u, "commerce", 6, nil))
		n, _, _ := index(t)
		require.Equal(t, 0, n, "00007's down drops the index")
		build(t)
		require.NoError(t, migrations.UpAll(ctx, u))
		n, valid, _ := index(t)
		require.Equal(t, 1, n)
		require.True(t, valid)
	})

	t.Run("an INVALID index left by a failed concurrent build is dropped and rebuilt", func(t *testing.T) {
		require.NoError(t, migrations.DownTo(ctx, u, "commerce", 6, nil))
		build(t)
		_, err := conn.Exec(ctx, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'commerce.orders_one_live_per_admission'::regclass`)
		require.NoError(t, err)
		require.NoError(t, migrations.UpAll(ctx, u))
		n, valid, unique := index(t)
		require.Equal(t, 1, n)
		require.True(t, valid)
		require.True(t, unique)
	})
}
