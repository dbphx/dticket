//go:build int

package saleproj

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
)

// Drift on the real topology (GO-API-147): catalog's rows in database catalog, commerce's projection in
// database commerce, each read with its service's own role, compared in Go.
func TestDriftAcrossDatabases(t *testing.T) {
	dbs := testkit.StartServiceDBs(t)
	pool := func(svc string) *pgxpool.Pool {
		p, err := platform.NewPGPool(bg, dbs.Service(t, svc), 4, 3*time.Second)
		require.NoError(t, err)
		t.Cleanup(p.Close)
		return p
	}
	cat, com := pool("catalog"), pool("commerce")
	exec := func(p *pgxpool.Pool, sql string, args ...any) {
		t.Helper()
		_, err := p.Exec(bg, sql, args...)
		require.NoError(t, err)
	}
	event := func() (string, []string) {
		c, venue, ev := uuid.NewString(), uuid.NewString(), uuid.NewString()
		exec(cat, `INSERT INTO category (id, name) VALUES ($1, 'Nhạc')`, c)
		exec(cat, `INSERT INTO venue (id, name, province_code) VALUES ($1, 'Nhà hát lớn', '01')`, venue)
		exec(cat, `INSERT INTO event (id, slug, title, category_id, organizer_name, status, updated_at)
		  VALUES ($1, $3, 'Đêm nhạc', $2, 'dticket', 'ON_SALE', now() - interval '1 hour')`, ev, c, "ev-"+ev[:8])
		var shows []string
		for i := 0; i < 2; i++ {
			sh := uuid.NewString()
			exec(cat, `INSERT INTO show (id, event_id, venue_id, starts_at, ends_at, max_tickets_per_customer)
			  VALUES ($1, $2, $3, now() + interval '10 days', now() + interval '10 days 3 hours', $4)`, sh, ev, venue, []any{nil, 4}[i])
			shows = append(shows, sh)
		}
		return ev, shows
	}
	zero := map[string]int{DriftMissing: 0, DriftVersion: 0, DriftDescriptive: 0, DriftSaleState: 0}

	ev, shows := event()
	ev2, _ := event()
	exec(cat, `UPDATE event SET status = 'SOLD_OUT', sale_stopped_at = now() WHERE id = $1`, ev2)

	d, err := Drift(bg, cat, com)
	require.NoError(t, err)
	require.Equal(t, 2, d[DriftMissing], "nothing projected yet")

	n, err := catalog.BackfillEventState(bg, cat, 1, func(ctx context.Context, st *eventsv1.EventState) error {
		_, err := ApplyEventState(ctx, com, st)
		return err
	}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	d, err = Drift(bg, cat, com)
	require.NoError(t, err)
	require.Equal(t, zero, d)
	var stopped bool
	require.NoError(t, com.QueryRow(bg, `SELECT sale_stopped FROM sale_event WHERE id = $1`, ev2).Scan(&stopped))
	require.True(t, stopped)

	// a catalog change not applied (an old enough version gap) is version drift
	exec(cat, `UPDATE event SET state_version = state_version + 1, title = 'Đổi tên', updated_at = now() - interval '1 minute' WHERE id = $1`, ev)
	d, err = Drift(bg, cat, com)
	require.NoError(t, err)
	require.Equal(t, 1, d[DriftVersion])
	// a sale state that disagrees (catalog stopped without the command), a show column that differs
	exec(cat, `UPDATE event SET sale_stopped_at = now(), updated_at = now() - interval '1 minute' WHERE id = $1`, ev)
	exec(com, `UPDATE sale_show SET venue_name = 'khác' WHERE id = $1`, shows[1])
	var v int64
	require.NoError(t, cat.QueryRow(bg, `SELECT state_version FROM event WHERE id = $1`, ev).Scan(&v))
	exec(com, `UPDATE sale_event SET version = $2 WHERE id = $1`, ev, v)
	d, err = Drift(bg, cat, com)
	require.NoError(t, err)
	require.Equal(t, 0, d[DriftVersion])
	require.Equal(t, 1, d[DriftSaleState])
	require.Equal(t, 2, d[DriftDescriptive], "the event's title and a show's venue")
	// a show catalog has and commerce lacks is descriptive drift; a cancelled show commerce has not recorded is
	// sale-state drift
	exec(com, `DELETE FROM sale_show WHERE id = $1`, shows[1])
	exec(cat, `UPDATE show SET status = 'CANCELLED' WHERE id = $1`, shows[0])
	d, err = Drift(bg, cat, com)
	require.NoError(t, err)
	require.Equal(t, 2, d[DriftSaleState], "the event's stop and show 0's cancel")
	require.Equal(t, 2, d[DriftDescriptive], "the event's title and the missing show")
	// a change younger than the settle window is not drift yet
	exec(cat, `UPDATE event SET updated_at = now() WHERE id = $1`, ev)
	d, err = Drift(bg, cat, com)
	require.NoError(t, err)
	require.Equal(t, zero, d)
}
