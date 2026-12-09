//go:build int

package app

import (
	"context"
	"log/slog"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
)

// TestServicesRefuseForeignDatabase (commerce): a COMMERCE_DATABASE_URL that names another service's database
// (here catalog's, svc_commerce granted CONNECT on it for the test, search_path commerce as the DSN says) passes
// the search_path check but is refused at pool start by VerifyDatabase with commerce's own constant.
func TestServicesRefuseForeignDatabase(t *testing.T) {
	// a refusal regression must fail, not hang serving on the foreign database until go test's timeout
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	dbs := testkit.StartServiceDBs(t)
	owner, err := pgx.Connect(ctx, dbs.Owner("catalog"))
	require.NoError(t, err)
	_, err = owner.Exec(ctx, `GRANT CONNECT ON DATABASE catalog TO svc_commerce`)
	require.NoError(t, err)
	require.NoError(t, owner.Close(ctx))

	u, err := url.Parse(dbs.Service(t, "commerce"))
	require.NoError(t, err)
	u.Path = "/catalog"
	cfg, err := LoadConfig(map[string]string{"COMMERCE_DATABASE_URL": u.String(), "REDIS_URL": "redis://127.0.0.1:1/0",
		"APP_ENV": "test", "KAFKA_BROKERS": "127.0.0.1:1"})
	require.NoError(t, err)
	err = Run(ctx, cfg, slog.New(slog.DiscardHandler), nil)
	require.ErrorContains(t, err, `pg database is "catalog", want "commerce"`)
}
