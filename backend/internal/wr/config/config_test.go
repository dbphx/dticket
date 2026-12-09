package config

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func admissionEnv(t *testing.T) map[string]string {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	k := []map[string]any{{"kid": "a1", "privateJwk": map[string]string{
		"kty": "OKP", "crv": "Ed25519",
		"x": base64.RawURLEncoding.EncodeToString(pub), "d": base64.RawURLEncoding.EncodeToString(priv.Seed()),
	}}}
	raw, err := json.Marshal(k)
	require.NoError(t, err)
	return map[string]string{"WR_ADMISSION_KEYS": string(raw), "WR_ADMISSION_ACTIVE_KID": "a1"}
}

func merge(ms ...map[string]string) map[string]string {
	out := map[string]string{}
	for _, m := range ms {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func base(t *testing.T) map[string]string {
	t.Helper()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	keys, _ := json.Marshal(map[string]string{"t1": base64.StdEncoding.EncodeToString(b)})
	return map[string]string{
		"WAITINGROOM_DATABASE_URL": "postgres://u:p@localhost:5432/d", "REDIS_URL": "redis://localhost:6379",
		"WR_TICKET_KEYS": string(keys), "WR_TICKET_ACTIVE_KID": "t1", "APP_ENV": "test",
	}
}

var prodAdapters = map[string]string{
	"IDENTITY_MODE": "real", "TURNSTILE_MODE": "real", "METRICS_MODE": "real", "STAFF_AUTH_MODE": "real",
	"IDENTITY_JWKS_URL": "http://x/j", "IDENTITY_ISSUER": "i", "IDENTITY_AUDIENCE": "a", "TURNSTILE_SECRET": "s", "TURNSTILE_HOSTNAMES": "tickets.example.vn",
	// production: mTLS to identity's CustomerAdminService (plan services-split Task 8)
	"GRPC_TLS_CERT": "/tls/queue.pem", "GRPC_TLS_KEY": "/tls/queue-key.pem", "GRPC_TLS_CA": "/tls/ca.pem",
}

func ctl(t *testing.T) map[string]string {
	b := base(t)
	return map[string]string{"WAITINGROOM_DATABASE_URL": b["WAITINGROOM_DATABASE_URL"], "REDIS_URL": b["REDIS_URL"], "WR_ROLE": "controller", "APP_ENV": "test"}
}

func TestHTTPRoleParsesEnvAndBuildsKeys(t *testing.T) {
	c, err := Load(merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http"}))
	require.NoError(t, err)
	require.Equal(t, "http", c.Role)
	require.Equal(t, 3000, c.Port)
	require.Equal(t, "0.0.0.0", c.Host)
	require.Equal(t, "main", c.Qid)
	require.Equal(t, "a1", c.Signer.ActiveKid)
	require.Equal(t, "t1", c.Ring.ActiveKid)
	require.NotNil(t, c.Adapters.AccessToken)
}

func TestAdminEnabledDefaults(t *testing.T) {
	env := merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http"})
	c, err := Load(env)
	require.NoError(t, err)
	require.True(t, c.AdminEnabled)
	c, err = Load(merge(env, map[string]string{"ADMIN_ENABLED": "false"}))
	require.NoError(t, err)
	require.False(t, c.AdminEnabled)

	prod := merge(ctl(t), map[string]string{"NODE_ENV": "production"}, prodAdapters)
	c, err = Load(prod)
	require.NoError(t, err)
	require.False(t, c.AdminEnabled)
	c, err = Load(merge(prod, map[string]string{"ADMIN_ENABLED": "true"}))
	require.NoError(t, err)
	require.True(t, c.AdminEnabled)
	_, err = Load(merge(env, map[string]string{"ADMIN_ENABLED": "yes"}))
	require.ErrorContains(t, err, "ADMIN_ENABLED")
}

func TestControllerRoleDoesNotNeedSigningKeys(t *testing.T) {
	c, err := Load(ctl(t))
	require.NoError(t, err)
	require.Equal(t, "controller", c.Role)
	require.Nil(t, c.Signer)
	require.Nil(t, c.Ring)
}

func TestFailsWithMessageNamingEveryProblem(t *testing.T) {
	_, err := Load(map[string]string{"WR_ROLE": "nope"})
	require.Error(t, err)
	require.Regexp(t, `(?s)WR_ROLE.*DATABASE_URL.*REDIS_URL`, err.Error())
	require.Contains(t, err.Error(), "invalid configuration:")
	_, err = Load(merge(base(t), map[string]string{"WR_ROLE": "http"}))
	require.ErrorContains(t, err, "WR_ADMISSION_KEYS")
	_, err = Load(merge(base(t), map[string]string{"WR_ROLE": "http", "PORT": "abc"}))
	require.ErrorContains(t, err, "PORT")
}

func TestProductionRequiresInternalTokenAndRealAdapters(t *testing.T) {
	env := merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http", "NODE_ENV": "production"})
	_, err := Load(env)
	require.ErrorContains(t, err, "INTERNAL_TOKEN")
	_, err = Load(merge(env, map[string]string{"INTERNAL_TOKEN": "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"}))
	require.ErrorContains(t, err, "mock")
	_, err = Load(merge(env, prodAdapters, map[string]string{"INTERNAL_TOKEN": "short"}))
	require.ErrorContains(t, err, "INTERNAL_TOKEN")
	_, err = Load(merge(env, prodAdapters, map[string]string{"INTERNAL_TOKEN": "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"}))
	require.NoError(t, err)
}

func intp(n int) *int { return &n }

func TestPGPoolAndConnectTimeout(t *testing.T) {
	http := merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http"})
	c, err := Load(http)
	require.NoError(t, err)
	require.Equal(t, 25, c.PgPoolMax)
	require.Equal(t, intp(3000), c.PgConnectTimeoutMs)
	c, err = Load(merge(http, map[string]string{"PG_POOL_MAX": "40", "PG_CONNECT_TIMEOUT_MS": "1500"}))
	require.NoError(t, err)
	require.Equal(t, 40, c.PgPoolMax)
	require.Equal(t, intp(1500), c.PgConnectTimeoutMs)

	c, err = Load(ctl(t))
	require.NoError(t, err)
	require.Equal(t, 10, c.PgPoolMax)
	require.Nil(t, c.PgConnectTimeoutMs)
	c, err = Load(merge(ctl(t), map[string]string{"PG_POOL_MAX": "5"}))
	require.NoError(t, err)
	require.Equal(t, 5, c.PgPoolMax)
	_, err = Load(merge(ctl(t), map[string]string{"PG_POOL_MAX": "0"}))
	require.ErrorContains(t, err, "PG_POOL_MAX")
	_, err = Load(merge(ctl(t), map[string]string{"PG_CONNECT_TIMEOUT_MS": "x"}))
	require.ErrorContains(t, err, "PG_CONNECT_TIMEOUT_MS")
}

func TestTrustedProxy(t *testing.T) {
	c, err := Load(ctl(t))
	require.NoError(t, err)
	require.Equal(t, 1, c.TrustProxyHops)
	require.Nil(t, c.TrustProxyCIDRs)
	require.False(t, c.TrustCloudfrontHeader)
	c, err = Load(merge(ctl(t), map[string]string{"TRUST_PROXY_HOPS": "2"}))
	require.NoError(t, err)
	require.Equal(t, 2, c.TrustProxyHops)
	c, err = Load(merge(ctl(t), map[string]string{"TRUST_PROXY_CIDRS": "10.0.0.0/8, 172.16.0.0/12"}))
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.0/8", "172.16.0.0/12"}, c.TrustProxyCIDRs)
	c, err = Load(merge(ctl(t), map[string]string{"TRUST_CLOUDFRONT_HEADER": "true"}))
	require.NoError(t, err)
	require.True(t, c.TrustCloudfrontHeader)
	_, err = Load(merge(ctl(t), map[string]string{"TRUST_CLOUDFRONT_HEADER": "yes"}))
	require.ErrorContains(t, err, "TRUST_CLOUDFRONT_HEADER")
}

func TestPortFallbackAndBlankValues(t *testing.T) {
	c, err := Load(merge(ctl(t), map[string]string{"QUEUE_HTTP_PORT": "4001"}))
	require.NoError(t, err)
	require.Equal(t, 4001, c.Port)
	c, err = Load(merge(ctl(t), map[string]string{"PORT": "4002", "QUEUE_HTTP_PORT": "4001"}))
	require.NoError(t, err)
	require.Equal(t, 4002, c.Port)
	c, err = Load(merge(ctl(t), map[string]string{"PORT": "", "QUEUE_HTTP_PORT": "4001", "HOST": ""}))
	require.NoError(t, err)
	require.Equal(t, 4001, c.Port, "a blank PORT is unset")
	require.Equal(t, "0.0.0.0", c.Host)
	_, err = Load(merge(ctl(t), map[string]string{"PORT": "70000"}))
	require.ErrorContains(t, err, "PORT must be 1..65535")
}

// Round 3/4: one production switch for the queue, normalised (trimmed, lower-cased): only an explicit
// APP_ENV=development or test (and NODE_ENV not production) is non-production; anything else, or nothing,
// is production for every production-only check (mock adapters, INTERNAL_TOKEN, admin default, dev routes).
func TestProductionSwitchAndMockAdaptersFailClosed(t *testing.T) {
	noEnv := func(m map[string]string) map[string]string { delete(m, "APP_ENV"); return m }
	httpEnv := func(extra map[string]string) map[string]string {
		return merge(base(t), admissionEnv(t), prodAdapters, map[string]string{"WR_ROLE": "http"}, extra)
	}

	// production by APP_ENV alone, by an unknown value, or with no APP_ENV at all
	for _, v := range []string{"production", "Production", " prod ", "staging", ""} {
		env := httpEnv(map[string]string{"APP_ENV": v})
		if v == "" {
			env = noEnv(env)
		}
		_, err := Load(env)
		require.ErrorContains(t, err, "INTERNAL_TOKEN (>= 16 chars) is required in production", "APP_ENV=%q", v)
		c, err := Load(merge(env, map[string]string{"INTERNAL_TOKEN": "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"}))
		require.NoError(t, err, "APP_ENV=%q", v)
		require.False(t, c.AdminEnabled, "APP_ENV=%q", v)
		require.Equal(t, "production", c.NodeEnv, "the production switch the routes read")
		require.False(t, c.Dev, "APP_ENV=%q: no dev exception (VerifyDatabase)", v)
		_, err = Load(merge(env, map[string]string{"STAFF_AUTH_MODE": "mock", "INTERNAL_TOKEN": "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"}))
		require.ErrorContains(t, err, "refusing to start in production with mock/unset adapters: STAFF_AUTH_MODE=mock")
	}
	for _, mode := range []string{"IDENTITY_MODE", "TURNSTILE_MODE", "METRICS_MODE", "STAFF_AUTH_MODE"} {
		_, err := Load(merge(noEnv(ctl(t)), prodAdapters, map[string]string{mode: "mock"}))
		require.ErrorContains(t, err, mode+"=mock")
	}
	// development and test (normalised) boot with mocks, admin on, no INTERNAL_TOKEN needed
	for _, v := range []string{"development", "test", " Development ", "TEST"} {
		c, err := Load(merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http", "APP_ENV": v}))
		require.NoError(t, err, v)
		require.True(t, c.AdminEnabled, v)
		require.NotEqual(t, "production", c.NodeEnv, v)
		require.True(t, c.Dev, v)
	}
	// NODE_ENV=production wins over a dev APP_ENV, as in the api
	_, err := Load(merge(ctl(t), map[string]string{"APP_ENV": "development", "NODE_ENV": "production"}))
	require.ErrorContains(t, err, "refusing to start in production")
}

// The http role's internal listener (/readyz, /metrics): default :3090, never the public port.
func TestInternalAddr(t *testing.T) {
	c, err := Load(ctl(t))
	require.NoError(t, err)
	require.Equal(t, ":3090", c.InternalAddr)
	c, err = Load(merge(ctl(t), map[string]string{"WR_HTTP_INTERNAL_ADDR": "127.0.0.1:3091"}))
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:3091", c.InternalAddr)
	_, err = Load(merge(ctl(t), map[string]string{"WR_HTTP_INTERNAL_ADDR": "3091"}))
	require.ErrorContains(t, err, "WR_HTTP_INTERNAL_ADDR")
	_, err = Load(merge(ctl(t), map[string]string{"WR_HTTP_INTERNAL_ADDR": ":3000"}))
	require.ErrorContains(t, err, "must not use the public PORT")
}

// WR_ORDER_EVENTS (kafka only, the default), WR_AVAILABILITY_SOURCE (projection only, the default;
// AVAILABILITY_SOURCE when unset), WR_ORDER_EVENTS_LOOKBACK and KAFKA_BROKERS (default the compose host
// listener) of the controller (plan services-split Task 13).
func TestControllerOrderEventsAndAvailability(t *testing.T) {
	c, err := Load(ctl(t))
	require.NoError(t, err)
	require.Equal(t, []string{"127.0.0.1:19092"}, c.KafkaBrokers)
	require.Equal(t, 30*time.Minute, c.OrderEventsLookback)

	c, err = Load(merge(ctl(t), map[string]string{"WR_ORDER_EVENTS": "kafka", "WR_AVAILABILITY_SOURCE": "projection",
		"KAFKA_BROKERS": "kafka:9092, k2:9092", "WR_ORDER_EVENTS_LOOKBACK": "2h"}))
	require.NoError(t, err)
	require.Equal(t, 2*time.Hour, c.OrderEventsLookback)
	require.Equal(t, []string{"kafka:9092", "k2:9092"}, c.KafkaBrokers)

	// the older shared name is read when the queue's own is unset; the queue's own wins
	_, err = Load(merge(ctl(t), map[string]string{"AVAILABILITY_SOURCE": "tables", "WR_AVAILABILITY_SOURCE": "projection"}))
	require.NoError(t, err)

	_, err = Load(merge(ctl(t), map[string]string{"WR_ORDER_EVENTS": "poll", "WR_AVAILABILITY_SOURCE": "file", "KAFKA_BROKERS": "nohost"}))
	require.ErrorContains(t, err, "WR_ORDER_EVENTS")
	require.ErrorContains(t, err, "WR_AVAILABILITY_SOURCE")
	require.ErrorContains(t, err, "KAFKA_BROKERS")
	for _, bad := range []string{"soon", "5m"} {
		_, err = Load(merge(ctl(t), map[string]string{"WR_ORDER_EVENTS_LOOKBACK": bad}))
		require.ErrorContains(t, err, "WR_ORDER_EVENTS_LOOKBACK")
	}
}

// The queue's DSN (plan services-split Task 14): WAITINGROOM_DATABASE_URL, else DATABASE_URL, always on
// search_path=waitingroom (added when the URL names none; another schema is refused), so its unqualified SQL
// lands in the waiting room's tables only.
func TestWaitingRoomDatabaseURL(t *testing.T) {
	c, err := Load(ctl(t))
	require.NoError(t, err)
	require.Equal(t, "postgres://u:p@localhost:5432/d?search_path=waitingroom", c.DatabaseURL)
	c, err = Load(merge(ctl(t), map[string]string{
		"WAITINGROOM_DATABASE_URL": "postgres://svc_waitingroom:x@db:5432/d?search_path=waitingroom"}))
	require.NoError(t, err)
	require.Equal(t, "postgres://svc_waitingroom:x@db:5432/d?search_path=waitingroom", c.DatabaseURL)
	_, err = Load(merge(ctl(t), map[string]string{"WAITINGROOM_DATABASE_URL": "postgres://u:p@localhost:5432/d?search_path=public"}))
	require.ErrorContains(t, err, `search_path "public", want "waitingroom"`)
	_, err = Load(merge(ctl(t), map[string]string{"WAITINGROOM_DATABASE_URL": ""}))
	require.ErrorContains(t, err, "WAITINGROOM_DATABASE_URL is required")
}

// GO-API-124 F6: the per-account limits of /me, /redeem, /release from WR_RL_* ("N/window"); unset = zero
// (queue-http's defaults).
func TestAccountLimitsEnv(t *testing.T) {
	c, err := Load(merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http",
		"WR_RL_ME": "10/20s", "WR_RL_REDEEM": "120/1m", "WR_RL_RELEASE": "0/1m"}))
	require.NoError(t, err)
	require.Equal(t, RateLimit{N: 10, Window: 20 * time.Second}, c.RlMe)
	require.Equal(t, RateLimit{N: 120, Window: time.Minute}, c.RlRedeem)
	require.Equal(t, RateLimit{N: 0, Window: time.Minute}, c.RlRelease)
	c, err = Load(merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http"}))
	require.NoError(t, err)
	require.Equal(t, RateLimit{}, c.RlMe)
	_, err = Load(merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http", "WR_RL_ME": "ten"}))
	require.ErrorContains(t, err, "WR_RL_ME")
}

func TestFlagChallengeScoreEnv(t *testing.T) {
	c, err := Load(merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http", "WR_FLAG_CHALLENGE_SCORE": "70"}))
	require.NoError(t, err)
	require.Equal(t, 70, c.FlagChallengeScore)
	_, err = Load(merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http", "WR_FLAG_CHALLENGE_SCORE": "x"}))
	require.ErrorContains(t, err, "WR_FLAG_CHALLENGE_SCORE")
}

// Review round 1, item 1: the flag challenge is off unless configured. It is refused at start (config error)
// when on with a real Turnstile verifier and no WR_FLAG_CHALLENGE_PAGE_READY=true: the waiting page sends the
// mock token until it renders the widget, so every flagged buyer would be refused forever. Dev (APP_ENV
// development / test with TURNSTILE_MODE=mock, where the page's token passes) defaults it on (50).
func TestFlagChallengeDefaults(t *testing.T) {
	prod := merge(base(t), admissionEnv(t), prodAdapters, map[string]string{"WR_ROLE": "http", "NODE_ENV": "production",
		"APP_ENV": "production", "INTERNAL_TOKEN": "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"})
	c, err := Load(prod)
	require.NoError(t, err)
	require.Equal(t, 0, c.FlagChallengeScore, "production default: off")

	_, err = Load(merge(prod, map[string]string{"WR_FLAG_CHALLENGE_SCORE": "50"}))
	require.ErrorContains(t, err, "WR_FLAG_CHALLENGE_PAGE_READY")
	c, err = Load(merge(prod, map[string]string{"WR_FLAG_CHALLENGE_SCORE": "50", "WR_FLAG_CHALLENGE_PAGE_READY": "true"}))
	require.NoError(t, err)
	require.Equal(t, 50, c.FlagChallengeScore)

	c, err = Load(merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http", "APP_ENV": "development"}))
	require.NoError(t, err)
	require.Equal(t, 50, c.FlagChallengeScore, "dev with the mock verifier: on")
	c, err = Load(merge(base(t), admissionEnv(t), map[string]string{"WR_ROLE": "http", "APP_ENV": "development", "WR_FLAG_CHALLENGE_SCORE": "0"}))
	require.NoError(t, err)
	require.Equal(t, 0, c.FlagChallengeScore, "explicit 0 turns it off in dev")
}

// WR_AUTO_RESUME_HEALTHY_S (GO-API-136): default 60 s, 0 = auto-resume off, negative / non-integer refused.
func TestAutoResumeHealthy(t *testing.T) {
	c, err := Load(ctl(t))
	require.NoError(t, err)
	require.Equal(t, 60*time.Second, c.AutoResumeHealthy)
	c, err = Load(merge(ctl(t), map[string]string{"WR_AUTO_RESUME_HEALTHY_S": "0"}))
	require.NoError(t, err)
	require.Zero(t, c.AutoResumeHealthy)
	c, err = Load(merge(ctl(t), map[string]string{"WR_AUTO_RESUME_HEALTHY_S": "120"}))
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute, c.AutoResumeHealthy)
	_, err = Load(merge(ctl(t), map[string]string{"WR_AUTO_RESUME_HEALTHY_S": "-1"}))
	require.ErrorContains(t, err, "WR_AUTO_RESUME_HEALTHY_S")
	_, err = Load(merge(ctl(t), map[string]string{"WR_AUTO_RESUME_HEALTHY_S": "1.5"}))
	require.ErrorContains(t, err, "WR_AUTO_RESUME_HEALTHY_S")
}

// GO-API-147: the queue's cross-database rollbacks (the commerce.outbox poll, catalog's and commerce's tables
// for status.events) are startup errors naming the replacement (spec db-per-service §3.4).
func TestLoadConfig_RemovedRollbackModes(t *testing.T) {
	for _, kv := range [][2]string{
		{"WR_ORDER_EVENTS", "outbox"},
		{"WR_AVAILABILITY_SOURCE", "tables"},
		{"AVAILABILITY_SOURCE", "tables"},
	} {
		_, err := Load(merge(ctl(t), map[string]string{kv[0]: kv[1]}))
		require.ErrorContains(t, err, kv[0]+"="+kv[1]+" was removed with database-per-service", kv[0])
		require.ErrorContains(t, err, "docs/system/operations.md", kv[0])
	}
	_, err := Load(merge(ctl(t), map[string]string{"WR_ORDER_EVENTS": "kafka", "WR_AVAILABILITY_SOURCE": "projection"}))
	require.NoError(t, err)
}

// GO-API-147: the queue requires its own WAITINGROOM_DATABASE_URL; DATABASE_URL is never read.
func TestLoadConfig_NoDatabaseURLFallback(t *testing.T) {
	env := ctl(t)
	delete(env, "WAITINGROOM_DATABASE_URL")
	env["DATABASE_URL"] = "postgres://u:p@localhost:5432/dticket"
	_, err := Load(env)
	require.ErrorContains(t, err, "WAITINGROOM_DATABASE_URL is required")
}
