//go:build int

package app

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
)

// -check-projection on the real topology: the owner DSNs carry no search_path (as cmd/migrate's), so
// runCheckProjection must force catalog / commerce on each pool; exit 0 without drift, 1 with a catalog
// event commerce has never projected.
func TestRunCheckProjection(t *testing.T) {
	ctx := context.Background()
	dbs := testkit.StartServiceDBs(t)
	env := map[string]string{"CATALOG_OWNER_DATABASE_URL": dbs.Owner("catalog"), "COMMERCE_OWNER_DATABASE_URL": dbs.Owner("commerce")}
	log := slog.New(slog.DiscardHandler)
	require.Equal(t, 0, runCheckProjection(ctx, env, log), "empty databases: no drift")

	cat, venue, ev := uuid.NewString(), uuid.NewString(), uuid.NewString()
	owner, err := pgxpool.New(ctx, dbs.Owner("catalog"))
	require.NoError(t, err)
	t.Cleanup(owner.Close)
	for _, q := range []string{
		`INSERT INTO catalog.category (id, name) VALUES ('` + cat + `', 'Nhạc')`,
		`INSERT INTO catalog.venue (id, name, province_code) VALUES ('` + venue + `', 'Nhà hát', '01')`,
		`INSERT INTO catalog.event (id, slug, title, category_id, organizer_name, status, updated_at)
		   VALUES ('` + ev + `', 'ev-check', 'Đêm nhạc', '` + cat + `', 'dticket', 'ON_SALE', now() - interval '1 hour')`,
	} {
		_, err := owner.Exec(ctx, q)
		require.NoError(t, err, q)
	}
	require.Equal(t, 1, runCheckProjection(ctx, env, log), "a catalog event commerce has no row for")
}
