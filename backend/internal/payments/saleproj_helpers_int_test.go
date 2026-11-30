//go:build int

package payments

import (
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/orders/saleproj"
)

// project copies catalog's rows of an event into commerce's sale projection, as the admin routes' push after
// their commit (or the backfill) does: the event's current snapshot, applied by ApplyEventState.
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

// cancelShow is an admin show cancel as it reaches commerce and catalog: commerce's CancelShow command (it
// queues orders.cancel_show), catalog's row, then the job.
func (e *env) cancelShow(t *testing.T, s seededShow) {
	t.Helper()
	_, err := (&saleproj.Commands{Pool: e.pool, Log: slog.New(slog.DiscardHandler)}).CancelShow(bg, s.EventID, s.ShowID, false)
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `UPDATE show SET status = 'CANCELLED' WHERE id = $1`, s.ShowID)
	require.NoError(t, err)
	e.runCancelJob(t, s)
}

// runCancelJob runs the show's orders.cancel_show job handler.
func (e *env) runCancelJob(t *testing.T, s seededShow) {
	t.Helper()
	p, err := json.Marshal(map[string]string{"showId": s.ShowID, "eventId": s.EventID})
	require.NoError(t, err)
	require.NoError(t, e.osvc.HandleCancelShow(bg, p))
}
