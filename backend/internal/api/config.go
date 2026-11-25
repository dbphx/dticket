// Package api is the HTTP API process (cmd/api): config, router skeleton and, in later tasks, the guard,
// identity, catalog and order modules mounted on it.
package api

import (
	"errors"
	"fmt"
	"github.com/dticket/backend/internal/platform"
	"net/url"
	"strconv"
	"strings"

	"github.com/dticket/backend/internal/platform/proxyaddr"
)

// Config is the api process configuration, read from the environment by LoadConfig.
type Config struct {
	Port         int    // API_PORT, legacy API_STUB_PORT, default 4020
	DatabaseURL  string // DATABASE_URL
	RedisURL     string // REDIS_URL
	WrJwksURL    string // WR_JWKS_URL (admission tokens), default http://localhost:$QUEUE_HTTP_PORT/wr/v1/.well-known/jwks.json
	ApiTaskCount int    // API_TASK_COUNT, api tasks sharing holdRate when Redis is down
	// Pools (07 §2): requests and background workers (job queue, sweeper) never share connections.
	PGMaxConns       int // PG_MAX_CONNS, request pool, default 10
	WorkerPGMaxConns int // WORKER_PG_MAX_CONNS, worker pool, default 4 (>= 2: a periodic task holds one)

	// Buyer access tokens are issued by the identity module in this process (iss/aud below) and verified
	// against its own key; the queue verifies them through IDENTITY_JWKS_URL (this api's JWKS route).
	IdentityIssuer   string // IDENTITY_ISSUER, default dticket-identity
	IdentityAudience string // IDENTITY_AUDIENCE, default web
	OtpMode          string // OTP_MODE: log (real is refused until a provider exists)
	OtpPepper        string // OTP_PEPPER; required unless DevEnv (then a public dev default)
	IdentityDev      bool   // IDENTITY_DEV=1: /dev/token, /dev/otp/last, /dev/login; only when DevEnv
	CookieInsecure   bool   // COOKIE_INSECURE=1: dt_rt without Secure; only when DevEnv
	PrivateJWK       string // IDENTITY_PRIVATE_JWK (Ed25519 private JWK JSON); required unless DevEnv (then ephemeral)
	Kid              string // IDENTITY_KID, default dticket-identity-1

	// Client IP for per-IP limits (proxyaddr, the queue's semantics): TRUST_PROXY_HOPS (default 0: the
	// socket address; dev sets 1 for nginx :8080), or TRUST_PROXY_CIDRS (comma list, wins when set).
	TrustProxyHops  int
	TrustProxyCIDRs []string

	// StaffAuthMode: STAFF_AUTH_MODE for the admin catalog routes: "real" (default; spec 04 not built, so
	// every staff request is 401) or "mock" (X-Dev-Staff: <uuid>, only when DevEnv).
	StaffAuthMode string

	// Payments (internal/payments, 02 §8). PaymentMethods: PAYMENT_METHODS comma list of MOCK | VNPAY | MOMO
	// (default MOCK in a dev environment, none elsewhere; MOCK is refused outside development / test).
	// PaymentPublicBaseURL: PAYMENT_PUBLIC_BASE_URL, our public origin for gateway return / IPN URLs and the
	// mock pay URL (https outside dev; dev default http://localhost:8080, the buyer edge).
	PaymentMethods       []string
	PaymentPublicBaseURL string
	MockSecret           string // MOCK_SECRET: HMAC key of the mock gateway's IPN form (dev default)
	VNPayTmnCode         string // VNPAY_TMN_CODE
	VNPayHashSecret      string // VNPAY_HASH_SECRET
	VNPayPayURL          string // VNPAY_PAY_URL  (…/paymentv2/vpcpay.html)
	VNPayAPIURL          string // VNPAY_API_URL  (…/merchant_webapi/api/transaction: querydr, refund)
	MoMoPartnerCode      string // MOMO_PARTNER_CODE
	MoMoAccessKey        string // MOMO_ACCESS_KEY
	MoMoSecretKey        string // MOMO_SECRET_KEY
	MoMoEndpoint         string // MOMO_ENDPOINT (https://test-payment.momo.vn; /v2/gateway/api/… appended)

	LogLevel string // LOG_LEVEL
	AppEnv   string // APP_ENV
	// DevEnv: APP_ENV is development or test (and NODE_ENV is not production). Only then are the dev
	// conveniences (IDENTITY_DEV, COOKIE_INSECURE, the dev OTP pepper, an ephemeral signing key) accepted.
	DevEnv bool
}

const devPepper = "dev-otp-pepper-change-me"

// LoadConfig builds a Config from env; it applies defaults and rejects unsafe combinations.
func LoadConfig(env map[string]string) (Config, error) {
	get := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(env[k]); v != "" {
				return v
			}
		}
		return ""
	}
	atoi := func(def int, name string, keys ...string) (int, error) {
		v := get(keys...)
		if v == "" {
			return def, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return 0, fmt.Errorf("%s: %q is not an integer", name, v)
		}
		return n, nil
	}
	var c Config
	var err error
	if c.Port, err = atoi(4020, "API_PORT", "API_PORT", "API_STUB_PORT"); err != nil {
		return Config{}, err
	}
	if c.Port < 1 || c.Port > 65535 {
		return Config{}, fmt.Errorf("API_PORT: %d out of range", c.Port)
	}
	if c.ApiTaskCount, err = atoi(1, "API_TASK_COUNT", "API_TASK_COUNT"); err != nil {
		return Config{}, err
	}
	if c.ApiTaskCount < 1 {
		return Config{}, errors.New("API_TASK_COUNT must be >= 1")
	}
	if c.PGMaxConns, err = atoi(10, "PG_MAX_CONNS", "PG_MAX_CONNS"); err != nil {
		return Config{}, err
	}
	if c.PGMaxConns < 1 {
		return Config{}, errors.New("PG_MAX_CONNS must be >= 1")
	}
	if c.WorkerPGMaxConns, err = atoi(4, "WORKER_PG_MAX_CONNS", "WORKER_PG_MAX_CONNS"); err != nil {
		return Config{}, err
	}
	if c.WorkerPGMaxConns < 2 {
		return Config{}, errors.New("WORKER_PG_MAX_CONNS must be >= 2")
	}
	c.DatabaseURL = get("DATABASE_URL")
	if c.DatabaseURL == "" {
		c.DatabaseURL = "postgres://dticket:dticket@localhost:5432/dticket"
	}
	c.RedisURL = get("REDIS_URL")
	if c.RedisURL == "" {
		c.RedisURL = "redis://localhost:6379"
	}
	c.WrJwksURL = get("WR_JWKS_URL")
	if c.WrJwksURL == "" {
		qp := get("QUEUE_HTTP_PORT")
		if qp == "" {
			qp = "3000"
		}
		c.WrJwksURL = "http://localhost:" + qp + "/wr/v1/.well-known/jwks.json"
	}
	c.IdentityIssuer = get("IDENTITY_ISSUER")
	if c.IdentityIssuer == "" {
		c.IdentityIssuer = "dticket-identity"
	}
	c.IdentityAudience = get("IDENTITY_AUDIENCE")
	if c.IdentityAudience == "" {
		c.IdentityAudience = "web"
	}
	c.OtpMode = get("OTP_MODE")
	switch c.OtpMode {
	case "":
		c.OtpMode = "log"
	case "log":
	case "real":
		return Config{}, errors.New("OTP_MODE=real: no SMS/email provider yet; use OTP_MODE=log")
	default:
		return Config{}, fmt.Errorf("OTP_MODE: unknown %q", c.OtpMode)
	}
	c.AppEnv = get("APP_ENV")
	c.DevEnv = platform.IsDevelopment(env) // one switch for api and queue (round 5 M2)
	switch c.StaffAuthMode = get("STAFF_AUTH_MODE"); c.StaffAuthMode {
	case "", "real":
		c.StaffAuthMode = "real"
	case "mock":
		if !c.DevEnv {
			return Config{}, fmt.Errorf("STAFF_AUTH_MODE=mock is only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
		}
	default:
		return Config{}, fmt.Errorf("STAFF_AUTH_MODE: unknown %q (mock | real)", c.StaffAuthMode)
	}
	if err := loadPayments(&c, get); err != nil {
		return Config{}, err
	}
	c.IdentityDev = get("IDENTITY_DEV") == "1"
	if c.IdentityDev && !c.DevEnv {
		return Config{}, fmt.Errorf("IDENTITY_DEV=1 is only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
	}
	c.CookieInsecure = get("COOKIE_INSECURE") == "1"
	if c.CookieInsecure && !c.DevEnv {
		return Config{}, fmt.Errorf("COOKIE_INSECURE=1 is only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
	}
	c.OtpPepper = get("OTP_PEPPER")
	if c.OtpPepper == "" {
		if !c.DevEnv {
			return Config{}, errors.New("OTP_PEPPER is required unless APP_ENV=development or test")
		}
		c.OtpPepper = devPepper
	}
	c.PrivateJWK = get("IDENTITY_PRIVATE_JWK")
	if c.PrivateJWK == "" && !c.DevEnv {
		return Config{}, errors.New("IDENTITY_PRIVATE_JWK is required unless APP_ENV=development or test")
	}
	if c.OtpMode == "log" && !c.DevEnv {
		return Config{}, fmt.Errorf("OTP_MODE=log prints OTP codes to the log: only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
	}
	if c.TrustProxyHops, err = atoi(0, "TRUST_PROXY_HOPS", "TRUST_PROXY_HOPS"); err != nil {
		return Config{}, err
	}
	if c.TrustProxyHops < 0 {
		return Config{}, errors.New("TRUST_PROXY_HOPS must be >= 0")
	}
	if v := get("TRUST_PROXY_CIDRS"); v != "" {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				c.TrustProxyCIDRs = append(c.TrustProxyCIDRs, p)
			}
		}
		if _, err := proxyaddr.New(nil, c.TrustProxyCIDRs); err != nil {
			return Config{}, fmt.Errorf("TRUST_PROXY_CIDRS: %w", err)
		}
	}
	c.Kid = get("IDENTITY_KID")
	if c.Kid == "" {
		c.Kid = "dticket-identity-1"
	}
	c.LogLevel = get("LOG_LEVEL")
	return c, nil
}

const devMockSecret = "dev-mock-payment-secret"

// loadPayments reads the payment gateway settings (see Config). A gateway listed in PAYMENT_METHODS must
// have all of its credentials; MOCK only runs in a dev environment.
func loadPayments(c *Config, get func(...string) string) error {
	list := get("PAYMENT_METHODS")
	if list == "" && c.DevEnv {
		list = "MOCK"
	}
	seen := map[string]bool{}
	for _, m := range strings.Split(list, ",") {
		m = strings.ToUpper(strings.TrimSpace(m))
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		need := map[string][]string{
			"MOCK":  nil,
			"VNPAY": {"VNPAY_TMN_CODE", "VNPAY_HASH_SECRET", "VNPAY_PAY_URL", "VNPAY_API_URL"},
			"MOMO":  {"MOMO_PARTNER_CODE", "MOMO_ACCESS_KEY", "MOMO_SECRET_KEY", "MOMO_ENDPOINT"},
		}
		keys, ok := need[m]
		if !ok {
			return fmt.Errorf("PAYMENT_METHODS: unknown method %q (MOCK | VNPAY | MOMO)", m)
		}
		if m == "MOCK" && !c.DevEnv {
			return fmt.Errorf("PAYMENT_METHODS=MOCK is only accepted with APP_ENV=development or test (APP_ENV=%q)", c.AppEnv)
		}
		for _, k := range keys {
			if get(k) == "" {
				return fmt.Errorf("PAYMENT_METHODS has %s: %s is required", m, k)
			}
		}
		c.PaymentMethods = append(c.PaymentMethods, m)
	}
	c.VNPayTmnCode, c.VNPayHashSecret = get("VNPAY_TMN_CODE"), get("VNPAY_HASH_SECRET")
	c.VNPayPayURL, c.VNPayAPIURL = get("VNPAY_PAY_URL"), get("VNPAY_API_URL")
	c.MoMoPartnerCode, c.MoMoAccessKey = get("MOMO_PARTNER_CODE"), get("MOMO_ACCESS_KEY")
	c.MoMoSecretKey, c.MoMoEndpoint = get("MOMO_SECRET_KEY"), get("MOMO_ENDPOINT")
	c.MockSecret = get("MOCK_SECRET")
	if c.MockSecret == "" && c.DevEnv {
		c.MockSecret = devMockSecret
	}
	base := strings.TrimRight(get("PAYMENT_PUBLIC_BASE_URL"), "/")
	if base == "" && c.DevEnv {
		base = "http://localhost:8080"
	}
	if base == "" {
		if len(c.PaymentMethods) > 0 {
			return errors.New("PAYMENT_PUBLIC_BASE_URL is required when PAYMENT_METHODS is set")
		}
		return nil
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return fmt.Errorf("PAYMENT_PUBLIC_BASE_URL: %q is not an http(s) origin", base)
	}
	if u.Scheme != "https" && !c.DevEnv {
		return errors.New("PAYMENT_PUBLIC_BASE_URL must be https outside development / test")
	}
	c.PaymentPublicBaseURL = base
	return nil
}
