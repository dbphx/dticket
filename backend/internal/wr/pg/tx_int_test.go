//go:build int

package pg

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
)

// A panic inside the Tx callback must still roll back and release the connection (and any FOR UPDATE lock it
// holds); otherwise a one-connection pool is exhausted for good.
func TestTxPanicReleasesTheConnection(t *testing.T) {
	c := startPgCtx(t)
	pool, err := platform.NewPGPool(ctx, c.url, 1, 3*time.Second)
	require.NoError(t, err)
	// not t.Cleanup(pool.Close): Close waits for a leaked connection forever; close only once it came back
	repo := NewRepo(pool)

	require.Panics(t, func() {
		_ = repo.Tx(ctx, func(q Querier) error {
			_, err := q.Exec(ctx, `SELECT 1`)
			require.NoError(t, err)
			panic("boom")
		})
	})
	actx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var one int
	require.NoError(t, pool.QueryRow(actx, `SELECT 1`).Scan(&one), "the connection went back to the pool")
	require.Equal(t, 1, one)
	pool.Close()
}
