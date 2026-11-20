package platform

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Round 5 / M2: one production switch for every binary (api, queue): only an explicit APP_ENV=development or
// test (trimmed, any case), with NODE_ENV not production, is a development environment.
func TestIsDevelopment(t *testing.T) {
	for _, env := range []map[string]string{{"APP_ENV": "development"}, {"APP_ENV": " Development "}, {"APP_ENV": "TEST"}} {
		require.True(t, IsDevelopment(env), env)
		require.False(t, IsProduction(env), env)
	}
	for _, env := range []map[string]string{{}, {"APP_ENV": "production"}, {"APP_ENV": "prod"}, {"APP_ENV": "staging"},
		{"NODE_ENV": "development"}, {"APP_ENV": "development", "NODE_ENV": " Production"}} {
		require.False(t, IsDevelopment(env), env)
		require.True(t, IsProduction(env), env)
	}
}
