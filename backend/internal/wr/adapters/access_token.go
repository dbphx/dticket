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
	"log/slog"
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

// JWKSCacheMaxAge: a key set older than this is refetched before use (jose cacheMaxAge).
const JWKSCacheMaxAge = 10 * time.Minute

// JWKSFailureBackoff: after a failed fetch no new fetch starts for this long (negative cache).
const JWKSFailureBackoff = 5 * time.Second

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
// createRemoteJWKSet). Keys are cached by kid and read without blocking on a fetch; all callers that need
// a refresh share one pending fetch. An unknown kid refreshes at most once per JWKSCooldown, a key set
// older than JWKSCacheMaxAge is refetched before use (if that fails the stale set keeps being served), and
// no fetch starts within JWKSFailureBackoff of a failed one.
type JwksAccessTokenVerifier struct {
	url  string
	opts JwksVerifierOptions

	mu        sync.RWMutex
	keys      map[string]ed25519.PublicKey
	fetchedAt time.Time   // last successful fetch; zero = never
	failedAt  time.Time   // last failed fetch; zero = none
	flight    *jwksFlight // the pending fetch, if any
}

// jwksFlight is one shared fetch; err is valid once done is closed.
type jwksFlight struct {
	done chan struct{}
	err  error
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

func pickKey(keys map[string]ed25519.PublicKey, kid string) ed25519.PublicKey {
	if k, ok := keys[kid]; ok {
		return k
	}
	if kid == "" && len(keys) == 1 {
		for _, k := range keys {
			return k
		}
	}
	return nil
}

// lookup picks the key for kid from the current set and says whether a fetch is due. Callers hold v.mu.
func (v *JwksAccessTokenVerifier) lookup(now time.Time, kid string) (ed25519.PublicKey, bool) {
	k := pickKey(v.keys, kid)
	if !v.failedAt.IsZero() && now.Sub(v.failedAt) < JWKSFailureBackoff {
		return k, false
	}
	never := v.fetchedAt.IsZero()
	if never || now.Sub(v.fetchedAt) >= JWKSCacheMaxAge {
		return k, true
	}
	return k, k == nil && now.Sub(v.fetchedAt) >= JWKSCooldown
}

// keyFor returns the key for kid (nil when there is none) and the JWKS infrastructure failure, if a fetch
// this call waited for failed. Both can be set: a failed refresh of a stale set still serves the stale key.
func (v *JwksAccessTokenVerifier) keyFor(kid string) (ed25519.PublicKey, error) {
	v.mu.RLock()
	k, due := v.lookup(v.opts.Now(), kid)
	v.mu.RUnlock()
	if !due {
		return k, nil
	}

	v.mu.Lock()
	f := v.flight
	if f == nil {
		// re-check: a fetch may have completed between the two locks
		if k, due = v.lookup(v.opts.Now(), kid); !due {
			v.mu.Unlock()
			return k, nil
		}
		f = &jwksFlight{done: make(chan struct{})}
		v.flight = f
		go v.runFlight(f)
	}
	v.mu.Unlock()

	// Waiters do not abandon on their own context: the fetch is bounded by JWKSFetchTimeout, and a
	// cancelled request must not turn into a spurious "no key" (the result is shared).
	<-f.done
	v.mu.RLock()
	k = pickKey(v.keys, kid)
	v.mu.RUnlock()
	return k, f.err
}

// runFlight performs one fetch on behalf of every waiter. It never depends on a caller's context.
func (v *JwksAccessTokenVerifier) runFlight(f *jwksFlight) {
	keys, err := v.fetch(context.Background())
	v.mu.Lock()
	if err == nil {
		v.keys, v.fetchedAt, v.failedAt = keys, v.opts.Now(), time.Time{}
	} else {
		v.failedAt = v.opts.Now()
	}
	v.flight = nil
	f.err = err
	v.mu.Unlock()
	close(f.done)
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
		k, err := v.keyFor(kid)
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
