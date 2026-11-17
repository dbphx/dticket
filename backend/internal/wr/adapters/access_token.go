// Package adapters holds the replaceable edges of the waiting room: identity, bot check, metrics,
// staff auth, event availability, order events and Redis failover events. Each has a mock and a real
// implementation selected by *_MODE (see New).
package adapters

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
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
const JWKSCooldown = 30 * time.Second

// JWKSFetchTimeout bounds one JWKS fetch.
const JWKSFetchTimeout = 5 * time.Second

type JwksVerifierOptions struct {
	Issuer   string
	Audience string
	// OnError receives JWKS fetch/network failures (never ordinary token rejections).
	OnError func(error)
	// HTTPClient overrides the JWKS fetch client (tests).
	HTTPClient *http.Client
	// Now overrides the clock for the refresh cooldown (tests).
	Now func() time.Time
}

// JwksAccessTokenVerifier verifies an EdDSA access token against a remote JWKS. Keys are cached by kid;
// an unknown kid triggers a refresh at most once per JWKSCooldown.
type JwksAccessTokenVerifier struct {
	url  string
	opts JwksVerifierOptions

	mu          sync.Mutex
	keys        map[string]ed25519.PublicKey
	lastAttempt time.Time
	attempted   bool
}

var _ AccessTokenVerifier = (*JwksAccessTokenVerifier)(nil)

func NewJwksAccessTokenVerifier(jwksURL string, opts JwksVerifierOptions) *JwksAccessTokenVerifier {
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: JWKSFetchTimeout}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &JwksAccessTokenVerifier{url: jwksURL, opts: opts, keys: map[string]ed25519.PublicKey{}}
}

var bearerRe = regexp.MustCompile(`(?i)^Bearer\s+(\S+)$`)

type jwkEntry struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Kid string `json:"kid"`
}

func (v *JwksAccessTokenVerifier) fetch(ctx context.Context) (map[string]ed25519.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, JWKSFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.url, nil)
	if err != nil {
		return nil, err
	}
	res, err := v.opts.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("jwks fetch: HTTP %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var doc struct {
		Keys []jwkEntry `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("jwks fetch: invalid JSON: %w", err)
	}
	out := map[string]ed25519.PublicKey{}
	for _, k := range doc.Keys {
		if k.Kty != "OKP" || k.Crv != "Ed25519" {
			continue
		}
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			continue
		}
		out[k.Kid] = ed25519.PublicKey(x)
	}
	return out, nil
}

// keyFor returns the key for kid, refreshing the set when the kid is unknown (cooldown permitting).
// The second result is a JWKS infrastructure failure, if one happened.
func (v *JwksAccessTokenVerifier) keyFor(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	pick := func() (ed25519.PublicKey, bool) {
		if k, ok := v.keys[kid]; ok {
			return k, true
		}
		if kid == "" && len(v.keys) == 1 {
			for _, k := range v.keys {
				return k, true
			}
		}
		return nil, false
	}
	if k, ok := pick(); ok {
		return k, nil
	}
	now := v.opts.Now()
	if v.attempted && now.Sub(v.lastAttempt) < JWKSCooldown {
		return nil, nil
	}
	// The fetch must not depend on one caller's request context; the cooldown starts only after a success.
	keys, err := v.fetch(context.WithoutCancel(ctx))
	if err != nil {
		return nil, err
	}
	v.attempted, v.lastAttempt = true, now
	v.keys = keys
	k, _ := pick()
	return k, nil
}

func (v *JwksAccessTokenVerifier) Verify(ctx context.Context, bearer string) (AccessIdentity, error) {
	m := bearerRe.FindStringSubmatch(strings.TrimSpace(bearer))
	if m == nil {
		return AccessIdentity{}, newAuthError("missing bearer token")
	}
	claims := jwt.MapClaims{}
	var infra error
	_, err := jwt.ParseWithClaims(m[1], claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		k, err := v.keyFor(ctx, kid)
		if err != nil {
			infra = err
			return nil, err
		}
		if k == nil {
			return nil, fmt.Errorf("no matching key for kid %q", kid)
		}
		return k, nil
	}, jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithIssuer(v.opts.Issuer), jwt.WithAudience(v.opts.Audience))
	if err != nil {
		// Infrastructure failures (JWKS fetch/timeout) must not look like plain bad tokens.
		if infra != nil {
			v.report(infra)
		}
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
	fmt.Println("JWKS fetch failure:", e)
}
