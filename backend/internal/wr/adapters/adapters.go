package adapters

import (
	"errors"
	"fmt"
	"github.com/dticket/backend/internal/platform"
	"strings"
)

// Adapters is the set picked by *_MODE env.
type Adapters struct {
	AccessToken AccessTokenVerifier
	Customers   CustomerDirectory
	Turnstile   TurnstileVerifier
	Metrics     MetricsProvider
	StaffAuth   StaffAuth
}

// defaultJWKSURL is the api's identity JWKS (cmd/api, :4020); another JWKS only by env.
const defaultJWKSURL = "http://localhost:4020/v1/auth/.well-known/jwks.json"

func modeOf(env map[string]string, k string) (string, error) {
	v, ok := env[k]
	if !ok {
		return "mock", nil
	}
	if v != "mock" && v != "real" {
		return "", fmt.Errorf("%s must be \"mock\" or \"real\"", k)
	}
	return v, nil
}

// IsDevelopment / IsProduction: the shared switch (platform.IsDevelopment), kept here for the queue's callers.
func IsDevelopment(env map[string]string) bool { return platform.IsDevelopment(env) }

// IsProduction is the production switch for every production-only check of the queue (mock adapters,
// INTERNAL_TOKEN, admin routes default, /internal/dev/*, the dev events file): fail closed.
func IsProduction(env map[string]string) bool { return platform.IsProduction(env) }

// New picks the mock or real implementation of each adapter by *_MODE env. Defaults to mock. Mock modes
// are accepted only with APP_ENV=development or test; in production (IsProduction) every mode must be set
// to real.
func New(env map[string]string) (Adapters, error) {
	var zero Adapters
	modes := map[string]string{}
	var bad []string
	for _, k := range []string{"IDENTITY_MODE", "TURNSTILE_MODE", "METRICS_MODE", "STAFF_AUTH_MODE"} {
		m, err := modeOf(env, k)
		if err != nil {
			bad = append(bad, err.Error())
		}
		modes[k] = m
	}
	if len(bad) > 0 {
		return zero, errors.New(strings.Join(bad, "; "))
	}
	jwksURL := env["IDENTITY_JWKS_URL"]
	if jwksURL == "" {
		jwksURL = defaultJWKSURL
	}

	if IsProduction(env) {
		var problems []string
		for _, k := range []string{"IDENTITY_MODE", "TURNSTILE_MODE", "METRICS_MODE", "STAFF_AUTH_MODE"} {
			switch env[k] {
			case "":
				problems = append(problems, k+" is unset")
			case "mock":
				problems = append(problems, k+"=mock")
			}
		}
		if env["IDENTITY_JWKS_URL"] == "" {
			problems = append(problems, "IDENTITY_JWKS_URL is unset")
		}
		if len(problems) > 0 {
			return zero, fmt.Errorf("refusing to start in production with mock/unset adapters: %s (production unless APP_ENV is development or test)",
				strings.Join(problems, ", "))
		}
	}

	var a Adapters
	if modes["IDENTITY_MODE"] == "mock" {
		// mock mode: issuer / audience default to mock-identity / dticket (test key servers) unless IDENTITY_ISSUER / IDENTITY_AUDIENCE
		// name another dev issuer (the api's identity module: dticket-identity / web)
		iss, aud := env["IDENTITY_ISSUER"], env["IDENTITY_AUDIENCE"]
		if iss == "" {
			iss = "mock-identity"
		}
		if aud == "" {
			aud = "dticket"
		}
		a.AccessToken = NewJwksAccessTokenVerifier(jwksURL, JwksVerifierOptions{Issuer: iss, Audience: aud})
		a.Customers = MockCustomerDirectory{}
	} else {
		if env["IDENTITY_ISSUER"] == "" || env["IDENTITY_AUDIENCE"] == "" {
			return zero, errors.New("IDENTITY_ISSUER and IDENTITY_AUDIENCE are required when IDENTITY_MODE=real")
		}
		a.AccessToken = NewJwksAccessTokenVerifier(jwksURL, JwksVerifierOptions{Issuer: env["IDENTITY_ISSUER"], Audience: env["IDENTITY_AUDIENCE"]})
		a.Customers = RealCustomerDirectory{}
	}

	if modes["TURNSTILE_MODE"] == "mock" {
		a.Turnstile = MockTurnstileVerifier{}
	} else {
		if env["TURNSTILE_SECRET"] == "" {
			return zero, errors.New("TURNSTILE_SECRET is required when TURNSTILE_MODE=real")
		}
		prod := IsProduction(env)
		if prod && IsTurnstileTestSecret(env["TURNSTILE_SECRET"]) {
			return zero, errors.New("TURNSTILE_SECRET is a Cloudflare test secret: refused in production")
		}
		a.Turnstile = NewRealTurnstileVerifierWith(env["TURNSTILE_SECRET"], nil, TurnstileOptions{
			Hostnames: TurnstileHostnames(env, prod), MaxAge: TurnstileTokenMaxAge, TestSecretsOK: !prod,
		})
	}

	// real: no external pipeline yet; the controller reads the api's published health (apihealth, cmd/queue)
	if modes["METRICS_MODE"] == "mock" {
		a.Metrics = &DevMetrics{}
	}
	if modes["STAFF_AUTH_MODE"] == "mock" {
		a.StaffAuth = MockStaffAuth{}
	} else {
		a.StaffAuth = RealStaffAuth{}
	}
	return a, nil
}

// DevTurnstileHostnames: the hostnames a dev / test queue accepts in a siteverify answer when TURNSTILE_HOSTNAMES
// is unset (the compose stack and the dev tunnel).
var DevTurnstileHostnames = []string{"localhost", "127.0.0.1", "dticket-dev.dcompa.online"}

// ProdTurnstileHostnames: the production default when TURNSTILE_HOSTNAMES is unset. A placeholder for the
// production domain (05 names dticket.vn): set TURNSTILE_HOSTNAMES to the real site hostnames at launch.
var ProdTurnstileHostnames = []string{"dticket.vn", "www.dticket.vn"}

// TurnstileHostnames is TURNSTILE_HOSTNAMES (comma list): the hostnames the widget may have been solved on (the
// siteverify answer's hostname). Unset: DevTurnstileHostnames, or ProdTurnstileHostnames in production.
func TurnstileHostnames(env map[string]string, prod bool) []string {
	var out []string
	for _, h := range strings.Split(env["TURNSTILE_HOSTNAMES"], ",") {
		if h = strings.ToLower(strings.TrimSpace(h)); h != "" {
			out = append(out, h)
		}
	}
	if len(out) > 0 {
		return out
	}
	if prod {
		return append([]string(nil), ProdTurnstileHostnames...)
	}
	return append([]string(nil), DevTurnstileHostnames...)
}
