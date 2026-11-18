package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadConfigDefaults(t *testing.T) {
	c, err := LoadConfig(map[string]string{"API_STUB_PORT": "4020"})
	require.NoError(t, err)
	require.Equal(t, 4020, c.Port)

	c, err = LoadConfig(map[string]string{})
	require.NoError(t, err)
	require.Equal(t, 4020, c.Port)
	require.Equal(t, 1, c.ApiTaskCount)
	require.Equal(t, "dticket-identity", c.IdentityIssuer)
	require.Equal(t, "web", c.IdentityAudience)
	require.Equal(t, "log", c.OtpMode)
	require.False(t, c.IdentityDev)

	c, err = LoadConfig(map[string]string{"API_PORT": "5000", "API_STUB_PORT": "4020"})
	require.NoError(t, err)
	require.Equal(t, 5000, c.Port, "API_PORT wins over the legacy name")
}

func TestLoadConfigRejects(t *testing.T) {
	_, err := LoadConfig(map[string]string{"IDENTITY_DEV": "1", "APP_ENV": "production"})
	require.Error(t, err)
	_, err = LoadConfig(map[string]string{"IDENTITY_DEV": "1", "NODE_ENV": "production"})
	require.Error(t, err)
	_, err = LoadConfig(map[string]string{"OTP_MODE": "real"})
	require.Error(t, err)
	_, err = LoadConfig(map[string]string{"API_PORT": "abc"})
	require.Error(t, err)
	_, err = LoadConfig(map[string]string{"API_TASK_COUNT": "0"})
	require.Error(t, err)

	c, err := LoadConfig(map[string]string{"IDENTITY_DEV": "1", "COOKIE_INSECURE": "1"})
	require.NoError(t, err)
	require.True(t, c.IdentityDev)
	require.True(t, c.CookieInsecure)
}
