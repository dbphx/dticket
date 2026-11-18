package api

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/golang-jwt/jwt/v5"

	"github.com/dticket/backend/internal/platform/jwks"
)

// BuyerAuthOptions configure buyer access-token verification (port of apps/api-stub authenticate).
type BuyerAuthOptions struct {
	Issuer   string
	Audience string
	// Keys returns the Ed25519 key for a kid (nil = unknown kid). Remote: a JWKS (NewRemoteBuyerAuth);
	// in process: the identity module's own keys.
	Keys func(kid string) (ed25519.PublicKey, error)
	Log  *slog.Logger
}

// BuyerAuth verifies `Authorization: Bearer <access token>` (EdDSA) and puts the buyer (sub) in the
// request context. Any failure is 401 UNAUTHENTICATED.
type BuyerAuth struct {
	o BuyerAuthOptions
}

func NewBuyerAuth(o BuyerAuthOptions) *BuyerAuth {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &BuyerAuth{o: o}
}

// NewRemoteBuyerAuth verifies against a remote JWKS (e.g. tools/mock-identity in tests); JWKS fetch
// failures are logged through log (nil = slog.Default()).
func NewRemoteBuyerAuth(jwksURL, issuer, audience string, log *slog.Logger) *BuyerAuth {
	set := jwks.New(jwksURL, jwks.Options{})
	return NewBuyerAuth(BuyerAuthOptions{Issuer: issuer, Audience: audience, Keys: set.Key, Log: log})
}

// Verify returns the token's sub, or an error when the token is not a valid buyer token.
func (a *BuyerAuth) Verify(token string) (string, error) {
	if token == "" {
		return "", errors.New("missing bearer")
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
		return "", err
	}
	sub, _ := claims["sub"].(string)
	if sub == "" {
		return "", errors.New("no sub")
	}
	return sub, nil
}

type customerKey struct{}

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
		sub, err := a.Verify(token)
		if err != nil {
			RenderError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Authentication required.", nil)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), customerKey{}, sub)))
	})
}
