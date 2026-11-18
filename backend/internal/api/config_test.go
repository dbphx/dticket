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
	// buyer tokens: mock-identity until Task 4 (IDENTITY_MODE=real switches by env only)
	require.Equal(t, "mock", c.IdentityMode)
	require.Equal(t, "mock-identity", c.BuyerIssuer)
	require.Equal(t, "dticket", c.BuyerAudience)
	require.Equal(t, "http://localhost:4010/.well-known/jwks.json", c.BuyerJwksURL)
	require.Equal(t, "http://localhost:3000/wr/v1/.well-known/jwks.json", c.WrJwksURL)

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

func TestLoadConfigBuyerTokens(t *testing.T) {
	c, err := LoadConfig(map[string]string{"MOCK_IDENTITY_JWKS": "http://m/jwks", "QUEUE_HTTP_PORT": "3005"})
	require.NoError(t, err)
	require.Equal(t, "http://m/jwks", c.BuyerJwksURL)
	require.Equal(t, "http://localhost:3005/wr/v1/.well-known/jwks.json", c.WrJwksURL)

	c, err = LoadConfig(map[string]string{"IDENTITY_JWKS_URL": "http://i/jwks", "MOCK_IDENTITY_JWKS": "http://m/jwks", "WR_JWKS_URL": "http://q/jwks"})
	require.NoError(t, err)
	require.Equal(t, "http://i/jwks", c.BuyerJwksURL, "IDENTITY_JWKS_URL wins (the queue reads it too)")
	require.Equal(t, "http://q/jwks", c.WrJwksURL)

	c, err = LoadConfig(map[string]string{"IDENTITY_MODE": "real"})
	require.NoError(t, err)
	require.Equal(t, "dticket-identity", c.BuyerIssuer)
	require.Equal(t, "web", c.BuyerAudience)
	c, err = LoadConfig(map[string]string{"IDENTITY_MODE": "real", "IDENTITY_ISSUER": "iss-x", "IDENTITY_AUDIENCE": "aud-x"})
	require.NoError(t, err)
	require.Equal(t, "iss-x", c.BuyerIssuer)
	require.Equal(t, "aud-x", c.BuyerAudience)

	_, err = LoadConfig(map[string]string{"IDENTITY_MODE": "fake"})
	require.Error(t, err)
	_, err = LoadConfig(map[string]string{"APP_ENV": "production", "OTP_PEPPER": "p"})
	require.Error(t, err, "mock buyer tokens are refused in production")
	_, err = LoadConfig(map[string]string{"APP_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_MODE": "real"})
	require.NoError(t, err)
}
