package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// T1-M3 / review Minor 8: -seed runs only with APP_ENV=development or test (the api's explicit dev env),
// and never when NODE_ENV=production.
func TestSeedOnlyInDevEnv(t *testing.T) {
	for _, env := range []map[string]string{
		{"APP_ENV": "production"}, {"APP_ENV": "staging"}, {}, {"NODE_ENV": "development"},
		{"APP_ENV": "development", "NODE_ENV": "production"},
	} {
		require.Error(t, seedAllowed(env), env)
	}
	for _, env := range []map[string]string{{"APP_ENV": "development"}, {"APP_ENV": " test "}} {
		require.NoError(t, seedAllowed(env), env)
	}
}

// -down-to given explicitly must be ≥ 0 and alone; a negative value used to fall through to UpAll (final review M6).
func TestCheckDownTo(t *testing.T) {
	require.NoError(t, checkDownTo(false, 0, true), "not given: nothing to check")
	require.NoError(t, checkDownTo(true, 0, false))
	require.NoError(t, checkDownTo(true, 25, false))
	require.ErrorContains(t, checkDownTo(true, -1, false), "0 or more")
	require.ErrorContains(t, checkDownTo(true, 3, true), "cannot be combined")
}
