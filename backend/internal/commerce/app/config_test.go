package app

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

// GO-API-147: commerce requires its own COMMERCE_DATABASE_URL; DATABASE_URL (the shared monolith DSN) is
// never read.
func TestLoadConfig_NoDatabaseURLFallback(t *testing.T) {
	_, err := LoadConfig(map[string]string{"APP_ENV": "test", "DATABASE_URL": "postgres://u:p@h:5432/dticket"})
	require.ErrorContains(t, err, "COMMERCE_DATABASE_URL is required")
	c, err := LoadConfig(map[string]string{"APP_ENV": "test", "COMMERCE_DATABASE_URL": "postgres://u:p@h:5432/commerce"})
	require.NoError(t, err)
	require.Equal(t, "postgres://u:p@h:5432/commerce?search_path=commerce", c.DatabaseURL)
}

// -check-projection needs both owner DSNs (GO-API-147: catalog's and commerce's databases are separate):
// either missing is exit 2, before any connection.
func TestRunCheckProjection_MissingDSN(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	for _, env := range []map[string]string{
		{},
		{"COMMERCE_OWNER_DATABASE_URL": "postgres://u:p@127.0.0.1:1/commerce"},
		{"CATALOG_OWNER_DATABASE_URL": "postgres://u:p@127.0.0.1:1/catalog"},
		{"DATABASE_URL": "postgres://u:p@127.0.0.1:1/dticket"},
	} {
		require.Equal(t, 2, runCheckProjection(context.Background(), env, log), "%v", env)
	}
}
