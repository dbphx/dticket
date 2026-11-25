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
	require.Equal(t, 10, c.PGMaxConns)
	require.Equal(t, 4, c.WorkerPGMaxConns)
	require.Equal(t, "dticket-identity", c.IdentityIssuer)
	require.Equal(t, "web", c.IdentityAudience)
	require.Equal(t, "log", c.OtpMode)
	require.False(t, c.IdentityDev)
	require.True(t, c.DevEnv)
	require.Equal(t, devPepper, c.OtpPepper)
	require.Equal(t, "dticket-identity-1", c.Kid)
	require.Equal(t, "http://localhost:3000/wr/v1/.well-known/jwks.json", c.WrJwksURL)

	c, err = LoadConfig(with(map[string]string{"PG_MAX_CONNS": "40", "WORKER_PG_MAX_CONNS": "6"}))
	require.NoError(t, err)
	require.Equal(t, 40, c.PGMaxConns)
	require.Equal(t, 6, c.WorkerPGMaxConns)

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
		"pg conns":       with(map[string]string{"PG_MAX_CONNS": "0"}),
		"worker conns":   with(map[string]string{"WORKER_PG_MAX_CONNS": "1"}),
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

	// I1: OTP_MODE=log (codes in the log) only in a dev env; with no provider yet a non-dev api does not boot
	for _, e := range []map[string]string{
		{"APP_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}"},
		{"APP_ENV": "staging", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}", "OTP_MODE": "log"},
		{"OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}", "OTP_MODE": "log"},
	} {
		_, err = LoadConfig(e)
		require.ErrorContains(t, err, "OTP_MODE=log", e)
	}
	c, err = LoadConfig(map[string]string{"APP_ENV": "development", "OTP_MODE": "log"})
	require.NoError(t, err)
	require.Equal(t, "log", c.OtpMode)
}

func TestLoadConfigTrustProxy(t *testing.T) {
	c, err := LoadConfig(testEnv)
	require.NoError(t, err)
	require.Equal(t, 0, c.TrustProxyHops, "the api trusts no proxy unless told")
	require.Nil(t, c.TrustProxyCIDRs)
	c, err = LoadConfig(with(map[string]string{"TRUST_PROXY_HOPS": "1", "TRUST_PROXY_CIDRS": "10.0.0.0/8, loopback"}))
	require.NoError(t, err)
	require.Equal(t, 1, c.TrustProxyHops)
	require.Equal(t, []string{"10.0.0.0/8", "loopback"}, c.TrustProxyCIDRs)
	for _, bad := range []map[string]string{{"TRUST_PROXY_HOPS": "-1"}, {"TRUST_PROXY_HOPS": "x"}, {"TRUST_PROXY_CIDRS": "nope/99"}} {
		_, err = LoadConfig(with(bad))
		require.Error(t, err, bad)
	}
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

// Admin catalog (event management) authenticates staff: STAFF_AUTH_MODE=mock (X-Dev-Staff) only in a dev
// environment; the default is real (spec 04 not built yet: every staff request is 401).
func TestLoadConfigStaffAuthMode(t *testing.T) {
	c, err := LoadConfig(testEnv)
	require.NoError(t, err)
	require.Equal(t, "real", c.StaffAuthMode)
	c, err = LoadConfig(with(map[string]string{"STAFF_AUTH_MODE": "mock"}))
	require.NoError(t, err)
	require.Equal(t, "mock", c.StaffAuthMode)
	_, err = LoadConfig(map[string]string{"APP_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}", "OTP_MODE": "", "STAFF_AUTH_MODE": "mock"})
	require.ErrorContains(t, err, "STAFF_AUTH_MODE=mock is only accepted with APP_ENV=development or test")
	_, err = LoadConfig(with(map[string]string{"STAFF_AUTH_MODE": "nope"}))
	require.ErrorContains(t, err, "STAFF_AUTH_MODE")
}

// Round 5 / M2: the api reads the same normalised switch as the queue (platform.IsDevelopment).
func TestLoadConfigSharedProductionSwitch(t *testing.T) {
	c, err := LoadConfig(map[string]string{"APP_ENV": " Development ", "IDENTITY_DEV": "1"})
	require.NoError(t, err)
	require.True(t, c.DevEnv)
	_, err = LoadConfig(map[string]string{"APP_ENV": "TEST", "STAFF_AUTH_MODE": "mock"})
	require.NoError(t, err)
	_, err = LoadConfig(map[string]string{"APP_ENV": "development", "NODE_ENV": "Production", "IDENTITY_DEV": "1"})
	require.ErrorContains(t, err, "IDENTITY_DEV=1 is only accepted")
}
