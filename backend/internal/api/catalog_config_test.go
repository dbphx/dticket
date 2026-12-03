package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// AVAILABILITY_SOURCE=tables is refused (final review I5): under svc_catalog it fails 42501 on commerce's
// counters, so it would break /v1/events on the next restart. projection (and unset) load.
func TestCatalogConfigRefusesAvailabilityTables(t *testing.T) {
	c, err := LoadCatalogConfig(map[string]string{"APP_ENV": "test"})
	require.NoError(t, err)
	require.Equal(t, "projection", c.AvailabilitySource)
	c, err = LoadCatalogConfig(map[string]string{"APP_ENV": "test", "AVAILABILITY_SOURCE": "projection"})
	require.NoError(t, err)
	require.Equal(t, "projection", c.AvailabilitySource)
	_, err = LoadCatalogConfig(map[string]string{"APP_ENV": "test", "AVAILABILITY_SOURCE": "tables"})
	require.ErrorContains(t, err, "AVAILABILITY_SOURCE=tables")
	require.ErrorContains(t, err, "WR_AVAILABILITY_SOURCE")
	_, err = LoadCatalogConfig(map[string]string{"APP_ENV": "test", "AVAILABILITY_SOURCE": "file"})
	require.ErrorContains(t, err, "AVAILABILITY_SOURCE")
}

// CATALOG_SALE_LOCK_DATABASE_URL defaults to the catalog DSN and follows the same search_path rule.
func TestCatalogConfig_SaleLockURL(t *testing.T) {
	c, err := LoadCatalogConfig(map[string]string{"APP_ENV": "test"})
	require.NoError(t, err)
	require.Equal(t, c.DatabaseURL, c.SaleLockDatabaseURL)
	c, err = LoadCatalogConfig(map[string]string{"APP_ENV": "test", "CATALOG_DATABASE_URL": "postgres://u:p@db:5432/d"})
	require.NoError(t, err)
	require.Equal(t, c.DatabaseURL, c.SaleLockDatabaseURL)
	c, err = LoadCatalogConfig(map[string]string{"APP_ENV": "test", "CATALOG_SALE_LOCK_DATABASE_URL": "postgres://u:p@direct:5432/d"})
	require.NoError(t, err)
	require.Equal(t, "postgres://u:p@direct:5432/d?search_path=catalog", c.SaleLockDatabaseURL)
	_, err = LoadCatalogConfig(map[string]string{"APP_ENV": "test", "CATALOG_SALE_LOCK_DATABASE_URL": "postgres://u:p@direct:5432/d?search_path=public"})
	require.ErrorContains(t, err, "CATALOG_SALE_LOCK_DATABASE_URL")
}
