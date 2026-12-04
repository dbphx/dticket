package api

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/golang-jwt/jwt/v5"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/jwks"
)

// BuyerAuthOptions configure buyer access-token verification.
type BuyerAuthOptions struct {
	Issuer   string
	Audience string
	// Keys returns the Ed25519 key for a kid (nil = unknown kid). Remote: a JWKS (NewRemoteBuyerAuth);
	// in process: the identity module's own keys.
	Keys func(kid string) (ed25519.PublicKey, error)
	Log  *slog.Logger
	// Blocked reports a blocked customer (blocklist.Checker: Redis marker, PG fallback); nil = no check.
	Blocked func(ctx context.Context, cid string) (bool, error)
}

// ErrBlocked: the token is valid but its customer is blocked (claim blocked=true or the block marker).
var ErrBlocked = errors.New("account blocked")

// BuyerAuth verifies `Authorization: Bearer <access token>` (EdDSA) and puts the buyer (sub) in the
// request context. A token failure is 401 UNAUTHENTICATED; a blocked customer 403 ACCOUNT_BLOCKED.
type BuyerAuth struct {
	o BuyerAuthOptions
}

func NewBuyerAuth(o BuyerAuthOptions) *BuyerAuth {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &BuyerAuth{o: o}
}

// SetBlocked installs the block lookup (see BuyerAuthOptions.Blocked).
func (a *BuyerAuth) SetBlocked(fn func(ctx context.Context, cid string) (bool, error)) {
	a.o.Blocked = fn
}

// NewRemoteBuyerAuth verifies against identity's JWKS at jwksURL (IDENTITY_JWKS_URL) with the buyer-token
// cache rules (jwks.BuyerOptions: max-age 5 min, an unknown kid refetches at most once per 30 s, stale-if-error
// 1 h): no per-request call to identity. JWKS fetch failures are logged through log (nil = slog.Default()).
func NewRemoteBuyerAuth(jwksURL, issuer, audience string, log *slog.Logger) *BuyerAuth {
	return NewJWKSBuyerAuth(jwks.New(jwksURL, jwks.BuyerOptions()), issuer, audience, log)
}

// NewJWKSBuyerAuth is NewRemoteBuyerAuth over a given key set (tests pass one with their clock).
func NewJWKSBuyerAuth(set *jwks.Set, issuer, audience string, log *slog.Logger) *BuyerAuth {
	return NewBuyerAuth(BuyerAuthOptions{Issuer: issuer, Audience: audience, Keys: set.Key, Log: log})
}

// Verify returns the token's sub, or an error when the token is not a valid buyer token.
func (a *BuyerAuth) Verify(token string) (string, error) {
	sub, _, err := a.verify(token)
	return sub, err
}

// verify is Verify plus the token's claims.
func (a *BuyerAuth) verify(token string) (string, jwt.MapClaims, error) {
	if token == "" {
		return "", nil, errors.New("missing bearer")
	}
	claims := jwt.MapClaims{}
	var infra error
	_, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		k, err := a.o.Keys(kid)
		if err != nil {
			infra = err
		}
		if k == nil {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("no key for kid %q", kid)
		}
		return k, nil
	}, jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithIssuer(a.o.Issuer), jwt.WithAudience(a.o.Audience))
	if infra != nil {
		a.o.Log.Warn("buyer jwks fetch failed", "err", infra.Error())
	}
	if err != nil {
		return "", nil, err
	}
	sub, _ := claims["sub"].(string)
	if sub == "" {
		return "", nil, errors.New("no sub")
	}
	if b, _ := claims["blocked"].(bool); b {
		return sub, claims, ErrBlocked
	}
	return sub, claims, nil
}

type customerKey struct{}

type phoneVerifiedKey struct{}

type sessionKey struct{}

type customerVersionKey struct{}

// CustomerVersionClaim is the access token's cv claim: the customer's state version when identity minted the
// token (0 when absent: tokens minted before the claim existed, dev tokens without a customer row). Set by
// BuyerAuth.Middleware. Commerce trusts its customer projection only at this version or above.
func CustomerVersionClaim(ctx context.Context) int64 {
	v, _ := ctx.Value(customerVersionKey{}).(int64)
	return v
}

// claimVersion reads cv: a non-negative integer (a JSON number, float64 or json.Number); anything else is 0.
func claimVersion(v any) int64 {
	switch x := v.(type) {
	case float64:
		if x >= 1 && x <= 1<<53 && x == float64(int64(x)) {
			return int64(x)
		}
	case json.Number:
		if n, err := x.Int64(); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// SessionID is the access token's sid claim (the buyer session it was minted for; "" when absent), set by
// BuyerAuth.Middleware. Identity uses it to keep the current session on a password change.
func SessionID(ctx context.Context) string {
	s, _ := ctx.Value(sessionKey{}).(string)
	return s
}

// PhoneVerifiedClaim is the access token's phone_verified claim (false when absent), set by
// BuyerAuth.Middleware. A cheap hint only: the customer row is the source of truth.
func PhoneVerifiedClaim(ctx context.Context) bool {
	v, _ := ctx.Value(phoneVerifiedKey{}).(bool)
	return v
}

// CustomerID is the authenticated buyer set by BuyerAuth.Middleware ("" = none).
func CustomerID(ctx context.Context) string {
	s, _ := ctx.Value(customerKey{}).(string)
	return s
}

// Middleware answers 401 UNAUTHENTICATED unless the request carries a valid buyer token.
func (a *BuyerAuth) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		token := ""
		if rest, ok := strings.CutPrefix(h, "Bearer "); ok {
			token = strings.TrimSpace(rest)
		}
		sub, claims, err := a.verify(token)
		if err == nil || errors.Is(err, ErrBlocked) {
			auditlog.With(r.Context(), auditlog.KeyCustomerID, sub) // the verified token's subject (memory only)
		}
		if errors.Is(err, ErrBlocked) {
			RenderError(w, http.StatusForbidden, "ACCOUNT_BLOCKED", "This account is blocked.", nil)
			return
		}
		if err != nil {
			RenderError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required.", nil)
			return
		}
		// round 4 I2: a block holds at once, whatever the token says (it is minted for 15 min)
		if a.o.Blocked != nil {
			blocked, err := a.o.Blocked(r.Context(), sub)
			if err != nil {
				a.o.Log.Warn("block lookup failed", "err", err.Error())
				w.Header().Set("Retry-After", "2")
				RenderError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Temporarily unavailable, try again shortly.", nil)
				return
			}
			if blocked {
				RenderError(w, http.StatusForbidden, "ACCOUNT_BLOCKED", "This account is blocked.", nil)
				return
			}
		}
		pv, _ := claims["phone_verified"].(bool)
		sid, _ := claims["sid"].(string)
		ctx := context.WithValue(context.WithValue(r.Context(), customerKey{}, sub), phoneVerifiedKey{}, pv)
		ctx = context.WithValue(ctx, sessionKey{}, sid)
		ctx = context.WithValue(ctx, customerVersionKey{}, claimVersion(claims["cv"]))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
