//go:build int

package main

import (
	"context"
	"log/slog"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/testkit"
)

// TestServicesRefuseForeignDatabase (catalog): the sale-lock DSN goes to Postgres directly, so it is the easiest
// one to point at the wrong database of instance B. CATALOG_SALE_LOCK_DATABASE_URL on the waiting room's
// database (svc_catalog granted CONNECT on it for the test) is refused at pool start with catalog's constant,
// after the request and worker pools on catalog's own database passed.
func TestServicesRefuseForeignDatabase(t *testing.T) {
	// a refusal regression must fail, not hang serving on the foreign database until go test's timeout
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	dbs := testkit.StartServiceDBs(t)
	owner, err := pgx.Connect(ctx, dbs.Owner("waitingroom"))
	require.NoError(t, err)
	_, err = owner.Exec(ctx, `GRANT CONNECT ON DATABASE waitingroom TO svc_catalog`)
	require.NoError(t, err)
	require.NoError(t, owner.Close(ctx))

	own := dbs.Service(t, "catalog")
	u, err := url.Parse(own)
	require.NoError(t, err)
	u.Path = "/waitingroom"
	cfg, err := api.LoadCatalogConfig(map[string]string{"CATALOG_DATABASE_URL": own,
		"CATALOG_SALE_LOCK_DATABASE_URL": u.String(), "APP_ENV": "test", "KAFKA_BROKERS": "127.0.0.1:1"})
	require.NoError(t, err)
	err = run(ctx, cfg, slog.New(slog.DiscardHandler), nil)
	require.ErrorContains(t, err, `pg database is "waitingroom", want "catalog"`)
	require.ErrorContains(t, err, "sale locks, CATALOG_SALE_LOCK_DATABASE_URL")
}
