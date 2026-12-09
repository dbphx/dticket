package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// GO-API-147: notification requires its own NOTIFICATION_DATABASE_URL; DATABASE_URL is never read.
func TestLoadConfig_NoDatabaseURLFallback(t *testing.T) {
	_, err := loadConfig(map[string]string{"APP_ENV": "test", "DATABASE_URL": "postgres://u:p@h:5432/dticket"})
	require.ErrorContains(t, err, "NOTIFICATION_DATABASE_URL is required")
}
