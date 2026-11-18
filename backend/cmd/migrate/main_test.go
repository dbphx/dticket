package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// T1-M3: -seed refuses to run when APP_ENV (or NODE_ENV) is production.
func TestSeedRefusedInProduction(t *testing.T) {
	require.Error(t, seedAllowed(map[string]string{"APP_ENV": "production"}))
	require.Error(t, seedAllowed(map[string]string{"NODE_ENV": "production"}))
	require.Error(t, seedAllowed(map[string]string{"APP_ENV": " production "}))
	require.NoError(t, seedAllowed(map[string]string{"APP_ENV": "development"}))
	require.NoError(t, seedAllowed(map[string]string{}))
}
