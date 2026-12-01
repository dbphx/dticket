package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
)

// STAFF_AUTH_MODE picks the check-in backoffice routes' staff auth: real (default) or mock (X-Dev-Staff), mock
// only in development / test.
func TestStaffAuthMode(t *testing.T) {
	base := func(kv ...string) map[string]string {
		m := map[string]string{"DATABASE_URL": "postgres://u:p@h:5432/d"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	c, err := loadConfig(base())
	require.NoError(t, err)
	require.IsType(t, adapters.RealStaffAuth{}, c.staffAuth())
	c, err = loadConfig(base("STAFF_AUTH_MODE", "real", "APP_ENV", "development"))
	require.NoError(t, err)
	require.IsType(t, adapters.RealStaffAuth{}, c.staffAuth())
	c, err = loadConfig(base("STAFF_AUTH_MODE", "mock", "APP_ENV", "development"))
	require.NoError(t, err)
	require.IsType(t, adapters.MockStaffAuth{}, c.staffAuth())
	_, err = loadConfig(base("STAFF_AUTH_MODE", "mock", "APP_ENV", "production"))
	require.ErrorContains(t, err, "STAFF_AUTH_MODE=mock is only accepted with APP_ENV=development or test")
	_, err = loadConfig(base("STAFF_AUTH_MODE", "nope", "APP_ENV", "development"))
	require.ErrorContains(t, err, "STAFF_AUTH_MODE: unknown")
}
