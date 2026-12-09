package api

import (
	"testing"
	"time"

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
	require.Equal(t, 4023, c.Port, "the gateway's facade owns 4020 (plan services-split Task 8)")
	require.Empty(t, c.DatabaseURL, "the caller's (COMMERCE_DATABASE_URL); DATABASE_URL is never read")
	c, err = LoadConfig(with(map[string]string{"DATABASE_URL": "postgres://u:p@h:5432/dticket"}))
	require.NoError(t, err)
	require.Empty(t, c.DatabaseURL)
	require.Equal(t, "localhost:9021", c.IdentityGRPCAddr)
	require.Equal(t, "identity", c.IdentityGRPCServerName)
	require.Equal(t, "http://localhost:4021/v1/auth/.well-known/jwks.json", c.IdentityJwksURL)
	require.Equal(t, 1, c.ApiTaskCount)
	require.Equal(t, 10, c.PGMaxConns)
	require.Equal(t, 8, c.WorkerPGMaxConns) // ≥ the busiest queue's batch (hold.expire, payment.query: 8)
	require.Equal(t, "dticket-identity", c.IdentityIssuer)
	require.Equal(t, "web", c.IdentityAudience)
	require.Equal(t, "log", c.OtpMode)
	require.False(t, c.IdentityDev)
	require.True(t, c.DevEnv)
	require.Equal(t, "dticket-identity-1", c.Kid)
	ic, err := LoadIdentityConfig(testEnv)
	require.NoError(t, err)
	require.Equal(t, devPepper, ic.OtpPepper, "the dev pepper: identity's (the api in remote mode has none)")
	require.Equal(t, "http://localhost:3000/wr/v1/.well-known/jwks.json", c.WrJwksURL)
	require.Equal(t, []string{"127.0.0.1:19092"}, c.KafkaBrokers)

	c, err = LoadConfig(with(map[string]string{"KAFKA_BROKERS": " kafka:9092, kafka2:9092 ,"}))
	require.NoError(t, err)
	require.Equal(t, []string{"kafka:9092", "kafka2:9092"}, c.KafkaBrokers)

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

// identityLoaders are the places identity's settings are checked: the identity service only (the api's
// IDENTITY_MODE=inprocess rollback was removed with database-per-service).
var identityLoaders = map[string]func(map[string]string) (Config, error){
	"identity": LoadIdentityConfig,
}

func TestLoadConfigRejects(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"otp real":      with(map[string]string{"OTP_MODE": "real"}),
		"port":          with(map[string]string{"API_PORT": "abc"}),
		"task count":    with(map[string]string{"API_TASK_COUNT": "0"}),
		"pg conns":      with(map[string]string{"PG_MAX_CONNS": "0"}),
		"worker conns":  with(map[string]string{"WORKER_PG_MAX_CONNS": "1"}),
		"kafka brokers": with(map[string]string{"KAFKA_BROKERS": "kafka"}),
		"identity mode": with(map[string]string{"IDENTITY_MODE": "bogus"}),
		"sale state":    with(map[string]string{"SALE_STATE_SOURCE": "bogus"}),
		"guard queues":  with(map[string]string{"GUARD_QUEUE_SOURCE": "redis"}),
		"identity grpc": with(map[string]string{"IDENTITY_GRPC": "identity"}),
		"jwks url":      with(map[string]string{"IDENTITY_JWKS_URL": "identity:4021"}),
	} {
		_, err := LoadConfig(env)
		require.Error(t, err, name)
	}
	for loader, load := range identityLoaders {
		for name, env := range map[string]map[string]string{
			"dev in prod":    {"IDENTITY_DEV": "1", "APP_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}"},
			"dev node prod":  {"IDENTITY_DEV": "1", "APP_ENV": "development", "NODE_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}"},
			"insecure prod":  {"COOKIE_INSECURE": "1", "APP_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}"},
			"pepper in prod": {"APP_ENV": "production", "IDENTITY_PRIVATE_JWK": "{}"},
			"jwk in prod":    {"APP_ENV": "production", "OTP_PEPPER": "p"},
		} {
			_, err := load(env)
			require.Error(t, err, "%s: %s", loader, name)
		}

		c, err := load(with(map[string]string{"IDENTITY_DEV": "1", "COOKIE_INSECURE": "1"}))
		require.NoError(t, err, loader)
		require.True(t, c.IdentityDev)
		require.True(t, c.CookieInsecure)
		c, err = load(map[string]string{"APP_ENV": "development", "IDENTITY_DEV": "1"})
		require.NoError(t, err, loader)
		require.True(t, c.IdentityDev)

		// I1: OTP_MODE=log (codes in the log) only in a dev env; with no provider yet a non-dev identity does not boot
		for _, e := range []map[string]string{
			{"APP_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}", "GRPC_TLS_CERT": "c", "GRPC_TLS_KEY": "k", "GRPC_TLS_CA": "a"},
			{"APP_ENV": "staging", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}", "OTP_MODE": "log"},
			{"OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}", "OTP_MODE": "log"},
		} {
			_, err = load(e)
			require.ErrorContains(t, err, "OTP_MODE=log", "%s %v", loader, e)
		}
		c, err = load(map[string]string{"APP_ENV": "development", "OTP_MODE": "log"})
		require.NoError(t, err, loader)
		require.Equal(t, "log", c.OtpMode)
	}

	// remote (the default): identity's secrets and dev switches are identity's; the api ignores them
	c, err := LoadConfig(with(map[string]string{"IDENTITY_DEV": "1"}))
	require.NoError(t, err)
	require.False(t, c.IdentityDev, "remote: the api mounts no identity route")
	for _, m := range []string{"mock", "real"} { // the queue's adapter mode from a shared env file
		_, err = LoadConfig(with(map[string]string{"IDENTITY_MODE": m}))
		require.NoError(t, err)
	}
	c, err = LoadConfig(with(map[string]string{"IDENTITY_GRPC": "id:9021", "IDENTITY_GRPC_ADDR": ":9999"}))
	require.NoError(t, err)
	require.Equal(t, "id:9021", c.IdentityGRPCAddr, "IDENTITY_GRPC_ADDR is identity's listener, never the api's client")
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
		_, err := LoadIdentityConfig(base)
		require.ErrorContains(t, err, "OTP_PEPPER", "APP_ENV=%q", appEnv)

		e := map[string]string{"IDENTITY_DEV": "1", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}"}
		if appEnv != "" {
			e["APP_ENV"] = appEnv
		}
		_, err = LoadIdentityConfig(e)
		require.ErrorContains(t, err, "IDENTITY_DEV", "APP_ENV=%q", appEnv)

		_, err = LoadIdentityConfig(map[string]string{"APP_ENV": appEnv, "NODE_ENV": "development", "OTP_PEPPER": "p"})
		require.ErrorContains(t, err, "IDENTITY_PRIVATE_JWK", "NODE_ENV alone is not a dev env (APP_ENV=%q)", appEnv)
		_, err = LoadIdentityConfig(map[string]string{"APP_ENV": appEnv, "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}", "OTP_MODE": "log"})
		require.Error(t, err, "no dev default anywhere (APP_ENV=%q)", appEnv)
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
	c, err := LoadIdentityConfig(map[string]string{"APP_ENV": " Development ", "IDENTITY_DEV": "1"})
	require.NoError(t, err)
	require.True(t, c.DevEnv)
	_, err = LoadConfig(map[string]string{"APP_ENV": "TEST", "STAFF_AUTH_MODE": "mock"})
	require.NoError(t, err)
	_, err = LoadIdentityConfig(map[string]string{"APP_ENV": "development", "NODE_ENV": "Production", "IDENTITY_DEV": "1"})
	require.ErrorContains(t, err, "IDENTITY_DEV=1 is only accepted")
}

// Payments (internal/payments): PAYMENT_METHODS picks the gateways; MOCK only in a dev environment (its
// default there); a real gateway needs all its credentials; the public base URL builds return / IPN URLs.
func TestLoadConfigPayments(t *testing.T) {
	c, err := LoadConfig(testEnv)
	require.NoError(t, err)
	require.Equal(t, []string{"MOCK"}, c.PaymentMethods)
	require.Equal(t, "http://localhost:8080", c.PaymentPublicBaseURL)
	require.NotEmpty(t, c.MockSecret)

	vnp := map[string]string{"VNPAY_TMN_CODE": "T1", "VNPAY_HASH_SECRET": "s", "VNPAY_PAY_URL": "https://sandbox.vnpayment.vn/paymentv2/vpcpay.html",
		"VNPAY_API_URL": "https://sandbox.vnpayment.vn/merchant_webapi/api/transaction"}
	momo := map[string]string{"MOMO_PARTNER_CODE": "P", "MOMO_ACCESS_KEY": "a", "MOMO_SECRET_KEY": "s", "MOMO_ENDPOINT": "https://test-payment.momo.vn"}
	e := with(map[string]string{"PAYMENT_METHODS": "vnpay, MOMO,MOCK", "PAYMENT_PUBLIC_BASE_URL": "https://tickets.example/"})
	for k, v := range vnp {
		e[k] = v
	}
	for k, v := range momo {
		e[k] = v
	}
	c, err = LoadConfig(e)
	require.NoError(t, err)
	require.Equal(t, []string{"VNPAY", "MOMO", "MOCK"}, c.PaymentMethods)
	require.Equal(t, "https://tickets.example", c.PaymentPublicBaseURL)
	require.Equal(t, "T1", c.VNPayTmnCode)
	require.Equal(t, "https://test-payment.momo.vn", c.MoMoEndpoint)

	_, err = LoadConfig(with(map[string]string{"PAYMENT_METHODS": "VNPAY"}))
	require.ErrorContains(t, err, "VNPAY_TMN_CODE")
	_, err = LoadConfig(with(map[string]string{"PAYMENT_METHODS": "MOMO"}))
	require.ErrorContains(t, err, "MOMO_PARTNER_CODE")
	_, err = LoadConfig(with(map[string]string{"PAYMENT_METHODS": "ZALOPAY"}))
	require.ErrorContains(t, err, "PAYMENT_METHODS")
	_, err = LoadConfig(with(map[string]string{"PAYMENT_PUBLIC_BASE_URL": "ftp://x"}))
	require.ErrorContains(t, err, "PAYMENT_PUBLIC_BASE_URL")

	prod := map[string]string{"APP_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}", "OTP_MODE": ""}
	_, err = LoadConfig(merge(prod, map[string]string{"PAYMENT_METHODS": "MOCK", "PAYMENT_PUBLIC_BASE_URL": "https://t.example"}))
	require.ErrorContains(t, err, "MOCK is only accepted with APP_ENV=development or test")
	_, err = LoadConfig(merge(prod, map[string]string{"PAYMENT_METHODS": "VNPAY", "PAYMENT_PUBLIC_BASE_URL": "http://t.example"}, vnp))
	require.ErrorContains(t, err, "PAYMENT_PUBLIC_BASE_URL must be https")
	_, err = LoadConfig(merge(prod, map[string]string{"PAYMENT_METHODS": "VNPAY"}, vnp))
	require.ErrorContains(t, err, "PAYMENT_PUBLIC_BASE_URL is required")
}

// PAYMENT_RETURN_ORIGINS: the browser origins a gateway may send the buyer back to (GO-API-139). Dev default:
// localhost / 127.0.0.1 :8080 and the public base; elsewhere unset = the public base only; https outside dev.
func TestLoadConfigPaymentReturnOrigins(t *testing.T) {
	c, err := LoadConfig(testEnv)
	require.NoError(t, err)
	require.Equal(t, []string{"http://localhost:8080", "http://127.0.0.1:8080"}, c.PaymentReturnOrigins)

	c, err = LoadConfig(with(map[string]string{"PAYMENT_PUBLIC_BASE_URL": "https://dticket-dev.dcompa.online/"}))
	require.NoError(t, err)
	require.Equal(t, []string{"http://localhost:8080", "http://127.0.0.1:8080", "https://dticket-dev.dcompa.online"},
		c.PaymentReturnOrigins)

	c, err = LoadConfig(with(map[string]string{"PAYMENT_RETURN_ORIGINS": " HTTP://LocalHost:8080/ , https://a.example:443,,https://a.example"}))
	require.NoError(t, err)
	require.Equal(t, []string{"http://localhost:8080", "https://a.example"}, c.PaymentReturnOrigins)

	for _, bad := range []string{"http://a.example/path", "*.example", "http://u@a.example", "null"} {
		_, err = LoadConfig(with(map[string]string{"PAYMENT_RETURN_ORIGINS": bad}))
		require.ErrorContains(t, err, "PAYMENT_RETURN_ORIGINS", bad)
	}

	vnp := map[string]string{"VNPAY_TMN_CODE": "T1", "VNPAY_HASH_SECRET": "s", "VNPAY_PAY_URL": "https://p.example", "VNPAY_API_URL": "https://p.example/api"}
	prod := map[string]string{"APP_ENV": "production", "OTP_PEPPER": "p", "IDENTITY_PRIVATE_JWK": "{}", "OTP_MODE": "", "TURNSTILE_SECRET": "t",
		"GRPC_TLS_CERT": "c", "GRPC_TLS_KEY": "k", "GRPC_TLS_CA": "a", "PAYMENT_METHODS": "VNPAY", "PAYMENT_PUBLIC_BASE_URL": "https://dticket.example"}
	c, err = LoadConfig(merge(prod, vnp))
	require.NoError(t, err)
	require.Empty(t, c.PaymentReturnOrigins) // the public base only
	c, err = LoadConfig(merge(prod, vnp, map[string]string{"PAYMENT_RETURN_ORIGINS": "https://dticket.example,https://www.dticket.example"}))
	require.NoError(t, err)
	require.Equal(t, []string{"https://dticket.example", "https://www.dticket.example"}, c.PaymentReturnOrigins)
	_, err = LoadConfig(merge(prod, vnp, map[string]string{"PAYMENT_RETURN_ORIGINS": "http://localhost:8080"}))
	require.ErrorContains(t, err, "PAYMENT_RETURN_ORIGINS")
}

// PAYMENT_UNCONFIRMED_AFTER: how long after its hold expired an attempt with no gateway result opens a
// PAYMENT_UNCONFIRMED incident (GO-API-127). Default 30 minutes; a Go duration ≥ 1 minute.
func TestLoadConfigPaymentUnconfirmedAfter(t *testing.T) {
	c, err := LoadConfig(testEnv)
	require.NoError(t, err)
	require.Equal(t, 30*time.Minute, c.PaymentUnconfirmedAfter)
	c, err = LoadConfig(with(map[string]string{"PAYMENT_UNCONFIRMED_AFTER": "45m"}))
	require.NoError(t, err)
	require.Equal(t, 45*time.Minute, c.PaymentUnconfirmedAfter)
	for _, bad := range []string{"soon", "30s", "-5m"} {
		_, err = LoadConfig(with(map[string]string{"PAYMENT_UNCONFIRMED_AFTER": bad}))
		require.ErrorContains(t, err, "PAYMENT_UNCONFIRMED_AFTER", bad)
	}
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

func TestLoadConfigMedia(t *testing.T) {
	dev := map[string]string{"S3_ENDPOINT": "localhost:9000", "S3_PUBLIC_ENDPOINT": "http://localhost:9000/", "S3_ACCESS_KEY": "k",
		"S3_SECRET_KEY": "s", "S3_BUCKET": "dticket-media-dev",
		"S3_UPLOAD_BUCKET": "dticket-uploads-dev", "MEDIA_PUBLIC_BASE_URL": "http://localhost:8090/"}
	c, err := LoadConfig(with(dev))
	require.NoError(t, err)
	require.True(t, c.MediaEnabled, c.MediaDisabledReason)
	require.False(t, c.S3UseSSL, "plain http by default in dev")
	require.Equal(t, "us-east-1", c.S3Region)
	require.Equal(t, "http://localhost:8090", c.MediaPublicBaseURL)
	require.Equal(t, "http://localhost:9000", c.S3PublicEndpoint)
	require.Equal(t, "dticket-uploads-dev", c.S3UploadBucket)

	// nothing set: the api still starts, media off with the reason
	c, err = LoadConfig(testEnv)
	require.NoError(t, err)
	require.False(t, c.MediaEnabled)
	require.Contains(t, c.MediaDisabledReason, "S3_ENDPOINT")

	bad := func(k, v, want string) {
		t.Helper()
		e := with(dev)
		e[k] = v
		c, err := LoadConfig(e)
		require.NoError(t, err, "media settings never stop the api")
		require.False(t, c.MediaEnabled)
		require.Contains(t, c.MediaDisabledReason, want)
	}
	bad("S3_USE_SSL", "maybe", "S3_USE_SSL")
	bad("S3_ENDPOINT", "http://s3:8333", "host[:port]")
	bad("MEDIA_PUBLIC_BASE_URL", "cdn.example", "origin")
	bad("S3_BUCKET", "", "S3_BUCKET")
	bad("S3_UPLOAD_BUCKET", "", "S3_UPLOAD_BUCKET")
	bad("S3_UPLOAD_BUCKET", "dticket-media-dev", "S3_UPLOAD_BUCKET")

	// an S3 mistake leaves the CDN base, so stored covers keep their URLs
	e := with(dev)
	e["S3_USE_SSL"] = "maybe"
	c, err = LoadConfig(e)
	require.NoError(t, err)
	require.False(t, c.MediaEnabled)
	require.Equal(t, "http://localhost:8090", c.MediaPublicBaseURL)
}

// Checkout anti-bot (07 §8.1): CHECKOUT_TURNSTILE off | log | enforce (off only in a dev env, which is its
// default there; enforce elsewhere); the verifier is TURNSTILE_MODE (mock only in a dev env) with
// TURNSTILE_SECRET; RISK_BLOCK_SCORE ≥ 1, default 80.
func TestLoadConfigAntiBot(t *testing.T) {
	c, err := LoadConfig(testEnv)
	require.NoError(t, err)
	require.Equal(t, "off", c.CheckoutTurnstile)
	require.Equal(t, "mock", c.TurnstileMode)
	require.Equal(t, 80, c.RiskBlockScore)
	require.Equal(t, 2, c.RiskPGMaxConns)

	c, err = LoadConfig(with(map[string]string{"CHECKOUT_TURNSTILE": "enforce", "RISK_BLOCK_SCORE": "120", "RISK_PG_MAX_CONNS": "3"}))
	require.NoError(t, err)
	require.Equal(t, "enforce", c.CheckoutTurnstile)
	require.Equal(t, 120, c.RiskBlockScore)
	require.Equal(t, 3, c.RiskPGMaxConns)
	c, err = LoadConfig(with(map[string]string{"CHECKOUT_TURNSTILE": "log", "TURNSTILE_MODE": "real", "TURNSTILE_SECRET": "s"}))
	require.NoError(t, err)
	require.Equal(t, "real", c.TurnstileMode)
	require.Equal(t, "s", c.TurnstileSecret)

	for _, bad := range []map[string]string{
		{"CHECKOUT_TURNSTILE": "on"},
		{"TURNSTILE_MODE": "fake"},
		{"RISK_BLOCK_SCORE": "0"},
		{"RISK_BLOCK_SCORE": "x"},
		{"RISK_PG_MAX_CONNS": "0"},
		{"CHECKOUT_TURNSTILE": "enforce", "TURNSTILE_MODE": "real"}, // no secret
	} {
		_, err := LoadConfig(with(bad))
		require.Error(t, err, bad)
	}

	// outside a dev environment (the production switch): enforce + real by default, off / mock refused
	prod := func(extra map[string]string) (Config, error) {
		c := Config{DevEnv: false, AppEnv: "production"}
		err := loadAntiBot(&c, func(keys ...string) string {
			for _, k := range keys {
				if v := extra[k]; v != "" {
					return v
				}
			}
			return ""
		})
		return c, err
	}
	_, err = prod(map[string]string{})
	require.ErrorContains(t, err, "TURNSTILE_SECRET")
	c, err = prod(map[string]string{"TURNSTILE_SECRET": "s"})
	require.NoError(t, err)
	require.Equal(t, "enforce", c.CheckoutTurnstile)
	require.Equal(t, "real", c.TurnstileMode)
	require.Equal(t, 80, c.RiskBlockScore)
	_, err = prod(map[string]string{"CHECKOUT_TURNSTILE": "off"})
	require.ErrorContains(t, err, "CHECKOUT_TURNSTILE=off")
	_, err = prod(map[string]string{"TURNSTILE_MODE": "mock", "TURNSTILE_SECRET": "s"})
	require.ErrorContains(t, err, "TURNSTILE_MODE=mock")
	_, err = prod(map[string]string{"CHECKOUT_TURNSTILE": "log", "TURNSTILE_SECRET": "s"})
	require.NoError(t, err)
	// GO-API-132: a Cloudflare test secret passes every token: refused in production, as the queue does
	_, err = prod(map[string]string{"TURNSTILE_SECRET": "1x0000000000000000000000000000000AA"})
	require.ErrorContains(t, err, "Cloudflare test secret")
}

// Ticket e-mail: SMTP_HOST unset means LOGGED; SMTP_PORT default 587; SMTP_FROM default and validated.
func TestLoadConfigSMTP(t *testing.T) {
	c, err := LoadConfig(testEnv)
	require.NoError(t, err)
	require.Equal(t, "", c.SMTPHost)
	require.Equal(t, 587, c.SMTPPort)
	require.Equal(t, "DTicket <no-reply@dticket.local>", c.SMTPFrom)

	c, err = LoadConfig(with(map[string]string{"SMTP_HOST": "smtp.example.com", "SMTP_PORT": "2525", "SMTP_USER": "u",
		"SMTP_PASSWORD": "p", "SMTP_FROM": "Vé <tickets@example.com>"}))
	require.NoError(t, err)
	require.Equal(t, "smtp.example.com", c.SMTPHost)
	require.Equal(t, 2525, c.SMTPPort)
	require.Equal(t, "u", c.SMTPUser)
	require.Equal(t, "p", c.SMTPPassword)
	require.Equal(t, "Vé <tickets@example.com>", c.SMTPFrom)

	for k, v := range map[string]string{"SMTP_PORT": "0", "SMTP_FROM": "not an address"} {
		_, err := LoadConfig(with(map[string]string{k: v}))
		require.ErrorContains(t, err, k)
	}
	_, err = LoadConfig(with(map[string]string{"SMTP_PORT": "x"}))
	require.ErrorContains(t, err, "SMTP_PORT")
	_, err = LoadConfig(with(map[string]string{"SMTP_FROM": "a@b.vn\r\nBcc: x@y.vn"}))
	require.ErrorContains(t, err, "SMTP_FROM")
}

// The internal listener (/readyz, /metrics): default :9020, never API_PORT.
func TestInternalAddr(t *testing.T) {
	c, err := LoadConfig(testEnv)
	require.NoError(t, err)
	require.Equal(t, ":9020", c.InternalAddr)
	c, err = LoadConfig(with(map[string]string{"API_INTERNAL_ADDR": "0.0.0.0:9030"}))
	require.NoError(t, err)
	require.Equal(t, "0.0.0.0:9030", c.InternalAddr)
	_, err = LoadConfig(with(map[string]string{"API_INTERNAL_ADDR": "9030"}))
	require.ErrorContains(t, err, "API_INTERNAL_ADDR")
	_, err = LoadConfig(with(map[string]string{"API_INTERNAL_ADDR": ":4023"}))
	require.ErrorContains(t, err, "uses API_PORT")
}

// GO-API-147: every mode that read or wrote another service's schema is a startup error naming the
// replacement (spec db-per-service §3.4).
func TestLoadConfig_RemovedRollbackModes(t *testing.T) {
	for _, kv := range [][2]string{
		{"CUSTOMER_SOURCE", "table"},
		{"SALE_STATE_SOURCE", "catalog"},
		{"GUARD_QUEUE_SOURCE", "wrpg"},
		{"IDENTITY_MODE", "inprocess"},
		{"TICKETING_MODE", "inprocess"},
		{"NOTIFICATION_MODE", "inprocess"},
	} {
		_, err := LoadConfig(with(map[string]string{kv[0]: kv[1]}))
		require.ErrorContains(t, err, kv[0]+"="+kv[1]+" was removed with database-per-service", kv[0])
		require.ErrorContains(t, err, "docs/system/operations.md", kv[0])
	}
	// the values that stay are still accepted
	for _, kv := range [][2]string{{"CUSTOMER_SOURCE", "projection"}, {"SALE_STATE_SOURCE", "projection"},
		{"GUARD_QUEUE_SOURCE", "projection"}, {"IDENTITY_MODE", "remote"}, {"IDENTITY_MODE", "mock"},
		{"TICKETING_MODE", "service"}, {"NOTIFICATION_MODE", "service"}, {"NOTIFICATION_MODE", "kafka"}} {
		_, err := LoadConfig(with(map[string]string{kv[0]: kv[1]}))
		require.NoError(t, err, kv[0]+"="+kv[1])
	}
}

// GO-API-147: catalog requires its own CATALOG_DATABASE_URL; DATABASE_URL (the shared monolith DSN) is never
// read.
func TestLoadConfig_NoDatabaseURLFallback(t *testing.T) {
	_, err := LoadCatalogConfig(map[string]string{"APP_ENV": "test", "DATABASE_URL": "postgres://u:p@db:5432/dticket"})
	require.ErrorContains(t, err, "CATALOG_DATABASE_URL")
	_, err = LoadCatalogConfig(map[string]string{"APP_ENV": "test"})
	require.ErrorContains(t, err, "CATALOG_DATABASE_URL", "no localhost default either")
}
