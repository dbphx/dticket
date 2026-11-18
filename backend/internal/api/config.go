// Package api is the HTTP API process (cmd/api): config, router skeleton and, in later tasks, the guard,
// identity, catalog and order modules mounted on it.
package api

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Config is the api process configuration, read from the environment by LoadConfig.
type Config struct {
	Port         int    // API_PORT, legacy API_STUB_PORT, default 4020
	DatabaseURL  string // DATABASE_URL
	RedisURL     string // REDIS_URL
	WrJwksURL    string // WR_JWKS_URL (admission tokens), default http://localhost:$QUEUE_HTTP_PORT/wr/v1/.well-known/jwks.json
	ApiTaskCount int    // API_TASK_COUNT, api tasks sharing holdRate when Redis is down

	// Buyer access tokens (Authorization: Bearer) as the queue verifies them (wr/adapters): IDENTITY_MODE
	// mock (default; refused in production) = tools/mock-identity's iss/aud, real = IDENTITY_ISSUER /
	// IDENTITY_AUDIENCE. Moving to the Go identity is an env change only.
	IdentityMode  string // IDENTITY_MODE: mock | real
	BuyerIssuer   string // mock: mock-identity; real: IdentityIssuer
	BuyerAudience string // mock: dticket; real: IdentityAudience
	BuyerJwksURL  string // IDENTITY_JWKS_URL, else MOCK_IDENTITY_JWKS, default http://localhost:4010/.well-known/jwks.json

	IdentityIssuer   string // IDENTITY_ISSUER, default dticket-identity
	IdentityAudience string // IDENTITY_AUDIENCE, default web
	OtpMode          string // OTP_MODE: log (real is refused until a provider exists)
	OtpPepper        string // OTP_PEPPER
	IdentityDev      bool   // IDENTITY_DEV=1: /dev/token, /dev/otp/last; refused in production
	CookieInsecure   bool   // COOKIE_INSECURE=1: dt_rt without Secure (dev)
	PrivateJWK       string // IDENTITY_PRIVATE_JWK, else MOCK_IDENTITY_PRIVATE_JWK (Ed25519 JWK JSON)
	Kid              string // IDENTITY_KID, else MOCK_IDENTITY_KID

	LogLevel string // LOG_LEVEL
	AppEnv   string // APP_ENV, else NODE_ENV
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
	c.AppEnv = get("APP_ENV", "NODE_ENV")
	prod := c.AppEnv == "production"
	c.IdentityDev = get("IDENTITY_DEV") == "1"
	if c.IdentityDev && prod {
		return Config{}, errors.New("IDENTITY_DEV=1 is refused when APP_ENV=production")
	}
	c.CookieInsecure = get("COOKIE_INSECURE") == "1"
	c.IdentityMode = get("IDENTITY_MODE")
	switch c.IdentityMode {
	case "", "mock":
		if prod {
			return Config{}, errors.New("IDENTITY_MODE must be real when APP_ENV=production")
		}
		c.IdentityMode, c.BuyerIssuer, c.BuyerAudience = "mock", "mock-identity", "dticket"
	case "real":
		c.BuyerIssuer, c.BuyerAudience = c.IdentityIssuer, c.IdentityAudience
	default:
		return Config{}, fmt.Errorf("IDENTITY_MODE: unknown %q (mock | real)", c.IdentityMode)
	}
	c.BuyerJwksURL = get("IDENTITY_JWKS_URL", "MOCK_IDENTITY_JWKS")
	if c.BuyerJwksURL == "" {
		c.BuyerJwksURL = "http://localhost:4010/.well-known/jwks.json"
	}
	c.OtpPepper = get("OTP_PEPPER")
	if c.OtpPepper == "" {
		if prod {
			return Config{}, errors.New("OTP_PEPPER is required when APP_ENV=production")
		}
		c.OtpPepper = devPepper
	}
	c.PrivateJWK = get("IDENTITY_PRIVATE_JWK", "MOCK_IDENTITY_PRIVATE_JWK")
	c.Kid = get("IDENTITY_KID", "MOCK_IDENTITY_KID")
	c.LogLevel = get("LOG_LEVEL")
	return c, nil
}
