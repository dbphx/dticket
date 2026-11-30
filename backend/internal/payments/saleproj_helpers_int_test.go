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
	"github.com/dticket/backend/internal/testkit"
)

// syncDefinitions gives the event's ticket types seeded straight into ticket_type their catalog definition
// (catalog.ticket_type, Task 11), as the admin API would have written it: a snapshot carries only defined
// ticket types, and commerce hides an undefined one.
const syncDefinitions = `INSERT INTO catalog.ticket_type (id, show_id, seq_no, code, name, description, price, mode, zone_code, status,
      sale_starts_at, sale_ends_at, sort_order, min_per_order, max_per_order, initial_capacity, inventory_buckets)
    SELECT t.id, t.show_id, t.seq_no, t.code, t.name, t.description, t.price, t.mode::text::catalog.inventory_mode, t.zone_code, t.status, t.sale_starts_at,
           t.sale_ends_at, t.sort_order, t.min_per_order, t.max_per_order, t.capacity, t.inventory_buckets
      FROM ticket_type t JOIN show s ON s.id = t.show_id WHERE s.event_id = $1
    ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name, description = EXCLUDED.description, price = EXCLUDED.price,
      zone_code = EXCLUDED.zone_code, status = EXCLUDED.status, sale_starts_at = EXCLUDED.sale_starts_at,
      sale_ends_at = EXCLUDED.sale_ends_at, sort_order = EXCLUDED.sort_order, min_per_order = EXCLUDED.min_per_order,
      max_per_order = EXCLUDED.max_per_order, initial_capacity = EXCLUDED.initial_capacity,
      inventory_buckets = EXCLUDED.inventory_buckets`

// project copies catalog's rows of an event into commerce's sale projection, as the admin routes' push after
// their commit (or the backfill) does: the event's current snapshot, applied by ApplyEventState.
func project(t *testing.T, pool *pgxpool.Pool, eventID string) {
	t.Helper()
	_, err := pool.Exec(bg, syncDefinitions, eventID)
	require.NoError(t, err)
	require.NoError(t, pgx.BeginTxFunc(bg, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		func(tx pgx.Tx) error {
			testkit.OnCatalogPath(t, tx)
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
