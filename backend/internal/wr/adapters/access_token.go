// Package adapters holds the replaceable edges of the waiting room: identity, bot check, metrics,
// staff auth, event availability, order events and Redis failover events. Each has a mock and a real
// implementation selected by *_MODE (see New).
package adapters

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/dticket/backend/internal/platform/jwks"
)

// AuthError is a 401: the caller is not (or no longer) authenticated.
type AuthError struct{ Message string }

func (e *AuthError) Error() string { return e.Message }

// Status is always 401.
func (e *AuthError) Status() int { return 401 }

func newAuthError(msg string) *AuthError { return &AuthError{Message: msg} }

// AccessIdentity is a verified access token.
type AccessIdentity struct {
	CustomerID string
	Claims     map[string]any
}

type AccessTokenVerifier interface {
	// Verify takes the raw Authorization header value, e.g. "Bearer abc".
	Verify(ctx context.Context, bearer string) (AccessIdentity, error)
}

// JWKSCooldown is the minimum gap between JWKS refreshes triggered by an unknown kid.
const JWKSCooldown = jwks.BuyerCooldown

// JWKSFetchTimeout bounds one JWKS fetch.
const JWKSFetchTimeout = jwks.DefaultFetchTimeout

// JWKSCacheMaxAge: a key set older than this is refetched before use (the buyer-token rule, 5 min).
const JWKSCacheMaxAge = jwks.BuyerMaxAge

// JWKSStaleIfError: identity down, the cached keys keep verifying this long past JWKSCacheMaxAge (1 h).
const JWKSStaleIfError = jwks.BuyerStaleIfError

// JWKSFailureBackoff: after a failed fetch no new fetch starts for this long (negative cache).
const JWKSFailureBackoff = jwks.DefaultFailureBackoff

type JwksVerifierOptions struct {
	Issuer   string
	Audience string
	// OnError receives JWKS fetch/network failures (never ordinary token rejections).
	OnError func(error)
	// Logger receives JWKS fetch failures when OnError is nil; nil = slog.Default().
	Logger *slog.Logger
	// HTTPClient overrides the JWKS fetch client (tests).
	HTTPClient *http.Client
	// Now overrides the clock for the refresh cooldown (tests).
	Now func() time.Time
}

// JwksAccessTokenVerifier verifies an EdDSA access token against a remote JWKS (port of jose
// createRemoteJWKSet, see package jwks): keys cached by kid, one shared pending fetch, an unknown kid
// refreshes at most once per JWKSCooldown, a set older than JWKSCacheMaxAge is refetched before use (if
// that fails the stale set keeps being served for up to JWKSStaleIfError), and no fetch starts within
// JWKSFailureBackoff of a failed one.
type JwksAccessTokenVerifier struct {
	opts JwksVerifierOptions
	set  *jwks.Set
}

var _ AccessTokenVerifier = (*JwksAccessTokenVerifier)(nil)

func NewJwksAccessTokenVerifier(jwksURL string, opts JwksVerifierOptions) *JwksAccessTokenVerifier {
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: JWKSFetchTimeout}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	o := jwks.BuyerOptions() // the buyer-token rules every service shares (plan services-split "gRPC rules")
	o.HTTPClient, o.Now = opts.HTTPClient, opts.Now
	set := jwks.New(jwksURL, o)
	return &JwksAccessTokenVerifier{opts: opts, set: set}
}

var bearerRe = regexp.MustCompile(`(?i)^Bearer\s+(\S+)$`)

func (v *JwksAccessTokenVerifier) Verify(ctx context.Context, bearer string) (AccessIdentity, error) {
	m := bearerRe.FindStringSubmatch(strings.TrimSpace(bearer))
	if m == nil {
		return AccessIdentity{}, newAuthError("missing bearer token")
	}
	claims := jwt.MapClaims{}
	var infra error
	_, err := jwt.ParseWithClaims(m[1], claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		k, err := v.set.Key(kid)
		if err != nil {
			infra = err
		}
		if k == nil {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("no matching key for kid %q", kid)
		}
		return k, nil
	}, jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithIssuer(v.opts.Issuer), jwt.WithAudience(v.opts.Audience))
	// Infrastructure failures (JWKS fetch/timeout) must not look like plain bad tokens; a failed refresh
	// is reported even when the stale key set still verified the token.
	if infra != nil {
		v.report(infra)
	}
	if err != nil {
		return AccessIdentity{}, newAuthError("invalid or expired token")
	}
	sub, _ := claims["sub"].(string)
	if sub == "" {
		return AccessIdentity{}, newAuthError("token has no sub")
	}
	return AccessIdentity{CustomerID: sub, Claims: claims}, nil
}

func (v *JwksAccessTokenVerifier) report(e error) {
	defer func() { _ = recover() }() // a faulty logger must not turn a 401 into a 500
	if v.opts.OnError != nil {
		v.opts.OnError(e)
		return
	}
	log := v.opts.Logger
	if log == nil {
		log = slog.Default()
	}
	log.Error("JWKS fetch failure", "err", e.Error())
}
