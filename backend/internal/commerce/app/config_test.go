package app

import (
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
