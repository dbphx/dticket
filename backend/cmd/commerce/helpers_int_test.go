//go:build int

package main

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
)

// commerceOwnerURL is the test database's owner with search_path commerce (the rollback wiring of these tests
// runs identity in commerce, which needs the owner; app.LoadConfig refuses any other search_path).
func commerceOwnerURL(t *testing.T, base string) string {
	t.Helper()
	u, err := platform.WithSearchPath(base, "commerce")
	require.NoError(t, err)
	return u
}

// project writes the catalog definition of ticket type ttID (what catalog's admin API writes, in catalog's
// schema) and applies the event's catalog.event.state snapshot to commerce's sale projection (what catalog's
// push or the deploy backfill does).
func project(t *testing.T, base string, pool *pgxpool.Pool, showID, ttID string) {
	t.Helper()
	ctx := context.Background()
	cpool, err := platform.NewPGPool(ctx, testkit.CatalogURL(t, base), 2, 3*time.Second)
	require.NoError(t, err)
	defer cpool.Close()
	_, err = pool.Exec(ctx, `INSERT INTO catalog.ticket_type (id, show_id, seq_no, code, name, price, mode, initial_capacity,
        sale_starts_at, sale_ends_at) SELECT id, show_id, seq_no, code, name, price, mode::text::catalog.inventory_mode, capacity,
        sale_starts_at, sale_ends_at FROM commerce.ticket_type WHERE id = $1`, ttID)
	require.NoError(t, err)
	require.NoError(t, pgx.BeginFunc(ctx, cpool, func(tx pgx.Tx) error {
		var eventID string
		if err := tx.QueryRow(ctx, `SELECT event_id::text FROM show WHERE id = $1`, showID).Scan(&eventID); err != nil {
			return err
		}
		st, err := catalog.BuildEventState(ctx, tx, eventID)
		if err != nil {
			return err
		}
		_, err = saleproj.ApplyEventState(ctx, pool, st)
		return err
	}))
}
