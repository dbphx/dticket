package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// GO-API-147: identity requires its own IDENTITY_DATABASE_URL; DATABASE_URL (the shared monolith DSN) is
// never read.
func TestLoadConfig_NoDatabaseURLFallback(t *testing.T) {
	_, err := loadConfig(map[string]string{"APP_ENV": "test", "DATABASE_URL": "postgres://u:p@h:5432/dticket"})
	require.ErrorContains(t, err, "IDENTITY_DATABASE_URL is required")
	c, err := loadConfig(map[string]string{"APP_ENV": "test", "IDENTITY_DATABASE_URL": "postgres://u:p@h:5432/identity"})
	require.NoError(t, err)
	require.Equal(t, "postgres://u:p@h:5432/identity?search_path=identity", c.DatabaseURL)
}
