package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

var testEnv = map[string]string{"APP_ENV": "test"}

func with(extra map[string]string) map[string]string {
	m := map[string]string{}
	for k, v := range testEnv {
		m[k] = v
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestLoadConfigDefaults(t *testing.T) {
	c, err := LoadConfig(with(map[string]string{"API_STUB_PORT": "4020"}))
	require.NoError(t, err)
	require.Equal(t, 4020, c.Port)

	c, err = LoadConfig(testEnv)
	require.NoError(t, err)
	require.Equal(t, 4020, c.Port)
	require.Equal(t, 1, c.ApiTaskCount)
	require.Equal(t, "dticket-identity", c.IdentityIssuer)
	require.Equal(t, "web", c.IdentityAudience)
	require.Equal(t, "log", c.OtpMode)
	require.False(t, c.IdentityDev)
	require.True(t, c.DevEnv)
	require.Equal(t, devPepper, c.OtpPepper)
	require.Equal(t, "dticket-identity-1", c.Kid)
	require.Equal(t, "http://localhost:3000/wr/v1/.well-known/jwks.json", c.WrJwksURL)

	c, err = LoadConfig(with(map[string]string{"API_PORT": "5000", "API_STUB_PORT": "4020"}))
	require.NoError(t, err)
	require.Equal(t, 5000, c.Port, "API_PORT wins over the legacy name")

	c, err = LoadConfig(with(map[string]string{"QUEUE_HTTP_PORT": "3005", "IDENTITY_ISSUER": "iss-x", "IDENTITY_AUDIENCE": "aud-x", "IDENTITY_KID": "k9"}))
	require.NoError(t, err)
	require.Equal(t, "http://localhost:3005/wr/v1/.well-known/jwks.json", c.WrJwksURL)
	require.Equal(t, "iss-x", c.IdentityIssuer)
	require.Equal(t, "aud-x", c.IdentityAudience)
	require.Equal(t, "k9", c.Kid)
}

func TestLoadConfigRejects(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"otp real":       with(map[string]string{"OTP_MODE": "real"}),
		"port":           with(map[string]string{"API_PORT": "abc"}),
		"task count":     with(map[string]string{"API_TASK_COUNT": "0"}),
		"dev in prod":    {"IDENTITY_DEV": "1", "APP_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}"},
		"dev node prod":  {"IDENTITY_DEV": "1", "APP_ENV": "development", "NODE_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}"},
		"insecure prod":  {"COOKIE_INSECURE": "1", "APP_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}"},
		"pepper in prod": {"APP_ENV": "production", "IDENTITY_PRIVATE_JWK": "{}"},
		"jwk in prod":    {"APP_ENV": "production", "OTP_PEPPER": "p"},
	} {
		_, err := LoadConfig(env)
		require.Error(t, err, name)
	}

	c, err := LoadConfig(with(map[string]string{"IDENTITY_DEV": "1", "COOKIE_INSECURE": "1"}))
	require.NoError(t, err)
	require.True(t, c.IdentityDev)
	require.True(t, c.CookieInsecure)
	c, err = LoadConfig(map[string]string{"APP_ENV": "development", "IDENTITY_DEV": "1"})
	require.NoError(t, err)
	require.True(t, c.IdentityDev)

	c, err = LoadConfig(map[string]string{"APP_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}"})
	require.NoError(t, err)
	require.False(t, c.DevEnv)
	require.Equal(t, "p", c.OtpPepper)
}

// T1-M2: with no explicit dev environment (APP_ENV and NODE_ENV unset, or anything but development/test)
// there is no dev default: IDENTITY_DEV is refused and OTP_PEPPER (and the signing key) are required.
func TestLoadConfigNoDevDefaultsWithoutDevEnv(t *testing.T) {
	for _, appEnv := range []string{"", "staging", "production", "dev"} {
		base := map[string]string{}
		if appEnv != "" {
			base["APP_ENV"] = appEnv
		}
		_, err := LoadConfig(base)
		require.ErrorContains(t, err, "OTP_PEPPER", "APP_ENV=%q", appEnv)

		e := map[string]string{"IDENTITY_DEV": "1", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}"}
		if appEnv != "" {
			e["APP_ENV"] = appEnv
		}
		_, err = LoadConfig(e)
		require.ErrorContains(t, err, "IDENTITY_DEV", "APP_ENV=%q", appEnv)

		_, err = LoadConfig(map[string]string{"APP_ENV": appEnv, "NODE_ENV": "development", "OTP_PEPPER": "p"})
		require.ErrorContains(t, err, "IDENTITY_PRIVATE_JWK", "NODE_ENV alone is not a dev env (APP_ENV=%q)", appEnv)
	}
}
