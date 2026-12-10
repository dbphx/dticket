//go:build int

package saga_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
)

// After UpService(commerce) the service role may read and write both saga tables (the baseline's default
// privileges, no GRANT in 00005), and refund.call_budget defaults to 5.
func TestSagaTablesGranted(t *testing.T) {
	dbs := testkit.StartServiceDBs(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dbs.Owner("commerce"))
	require.NoError(t, err)
	defer conn.Close(ctx)
	for _, tbl := range []string{"commerce.saga", "commerce.saga_step"} {
		for _, priv := range []string{"SELECT", "INSERT", "UPDATE"} {
			var ok bool
			require.NoError(t, conn.QueryRow(ctx, `SELECT has_table_privilege('svc_commerce', $1, $2)`, tbl, priv).Scan(&ok))
			require.True(t, ok, "%s on %s", priv, tbl)
		}
	}
	var def, nullable string
	require.NoError(t, conn.QueryRow(ctx, `SELECT column_default, is_nullable FROM information_schema.columns
      WHERE table_schema = 'commerce' AND table_name = 'refund' AND column_name = 'call_budget'`).Scan(&def, &nullable))
	require.Equal(t, "5", def)
	require.Equal(t, "NO", nullable)
}
