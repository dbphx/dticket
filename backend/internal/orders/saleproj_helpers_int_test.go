//go:build int

package orders

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/orders/saleproj"
)

// project copies catalog's rows of an event into commerce's sale projection, as the admin routes' push after
// their commit (or the backfill) does: the event's current snapshot, applied by ApplyEventState. A change
// made to catalog's rows by hand needs a state_version bump first (bumpAndProject).
func project(t *testing.T, pool *pgxpool.Pool, eventID string) {
	t.Helper()
	require.NoError(t, pgx.BeginTxFunc(bg, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		func(tx pgx.Tx) error {
			st, err := catalog.BuildEventState(bg, tx, eventID)
			if err != nil {
				return err
			}
			_, err = saleproj.ApplyEventState(bg, pool, st)
			return err
		}))
}

// bumpAndProject projects a hand-made change of catalog's rows (a new snapshot version).
func bumpAndProject(t *testing.T, pool *pgxpool.Pool, eventID string) {
	t.Helper()
	_, err := pool.Exec(bg, `UPDATE event SET state_version = state_version + 1 WHERE id = $1`, eventID)
	require.NoError(t, err)
	project(t, pool, eventID)
}

// cancelShowRows marks a show CANCELLED in both stores, as a show cancel leaves them (commerce's command,
// then catalog's row), without queueing the cancel job.
func cancelShowRows(t *testing.T, pool *pgxpool.Pool, showID string) {
	t.Helper()
	_, err := pool.Exec(bg, `UPDATE commerce.sale_show SET status = 'CANCELLED' WHERE id = $1`, showID)
	require.NoError(t, err)
	_, err = pool.Exec(bg, `UPDATE show SET status = 'CANCELLED' WHERE id = $1`, showID)
	require.NoError(t, err)
}
