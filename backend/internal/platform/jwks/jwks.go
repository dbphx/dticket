// Package jwks is a remote Ed25519 JSON Web Key Set cache (port of jose createRemoteJWKSet), shared by the
// queue's access-token verifier and the api's admission guard.
//
// Keys are cached by kid and read without blocking on a fetch; all callers that need a refresh share one
// pending fetch. An unknown kid refreshes at most once per Cooldown, a key set older than MaxAge is
// refetched before use (if that fails the last good set keeps being served), and no fetch starts within
// FailureBackoff of a failed one. With StaleIfError set, a set that could not be refreshed is served for at
// most StaleIfError past MaxAge; after that no key verifies until a fetch succeeds.
package jwks

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// Defaults (jose: cacheMaxAge 10 min, cooldownDuration 30 s).
const (
	DefaultCooldown       = 30 * time.Second
	DefaultFetchTimeout   = 5 * time.Second
	DefaultMaxAge         = 10 * time.Minute
	DefaultFailureBackoff = 5 * time.Second
)

type Options struct {
	// FetchTimeout bounds one fetch (default DefaultFetchTimeout).
	FetchTimeout time.Duration
	// MaxAge: a set older than this is refetched before use (default DefaultMaxAge).
	MaxAge time.Duration
	// Cooldown: minimum gap between refreshes triggered by an unknown kid (default DefaultCooldown).
	Cooldown time.Duration
	// FailureBackoff: after a failed fetch no new fetch starts for this long (default DefaultFailureBackoff).
	FailureBackoff time.Duration
	// StaleIfError bounds how long past MaxAge a set that cannot be refreshed keeps being served (0 = no
	// bound: the last good set is served for ever). Buyer tokens use BuyerStaleIfError.
	StaleIfError time.Duration
	// HTTPClient overrides the fetch client (its Timeout is not used; FetchTimeout bounds each fetch).
	HTTPClient *http.Client
	// Now overrides the clock (tests).
	Now func() time.Time
}

// Buyer-token verification (plan services-split "gRPC rules": every service verifies identity's access tokens
// through its JWKS): cache max-age 5 min, an unknown kid refetches at most once per 30 s, and identity being
// down keeps the cached keys verifying for 1 h past their max-age (stale-if-error).
const (
	BuyerMaxAge       = 5 * time.Minute
	BuyerCooldown     = 30 * time.Second
	BuyerStaleIfError = time.Hour
)

// BuyerOptions are the Options of a buyer-token JWKS (BuyerMaxAge, BuyerCooldown, BuyerStaleIfError).
func BuyerOptions() Options {
	return Options{MaxAge: BuyerMaxAge, Cooldown: BuyerCooldown, StaleIfError: BuyerStaleIfError}
}

// Set is one remote JWKS.
type Set struct {
	url  string
	opts Options

	mu        sync.RWMutex
	keys      map[string]ed25519.PublicKey
	fetchedAt time.Time // last successful fetch; zero = never
	failedAt  time.Time // last failed fetch; zero = none
	flight    *flight   // the pending fetch, if any
}

// flight is one shared fetch; err is valid once done is closed.
type flight struct {
	done chan struct{}
	err  error
}

func New(url string, o Options) *Set {
	if o.FetchTimeout <= 0 {
		o.FetchTimeout = DefaultFetchTimeout
	}
	if o.MaxAge <= 0 {
		o.MaxAge = DefaultMaxAge
	}
	if o.Cooldown <= 0 {
		o.Cooldown = DefaultCooldown
	}
	if o.FailureBackoff <= 0 {
		o.FailureBackoff = DefaultFailureBackoff
	}
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Set{url: url, opts: o, keys: map[string]ed25519.PublicKey{}}
}

type jwkEntry struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Kid string `json:"kid"`
}

func (s *Set) fetch(ctx context.Context) (map[string]ed25519.PublicKey, error) {
	ctx, cancel := context.WithTimeout(ctx, s.opts.FetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return nil, err
	}
	res, err := s.opts.HTTPClient.Do(req)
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

// usable: the cached set may still be served at now (StaleIfError). Callers hold s.mu.
func (s *Set) usable(now time.Time) bool {
	return s.opts.StaleIfError <= 0 || s.fetchedAt.IsZero() || now.Sub(s.fetchedAt) < s.opts.MaxAge+s.opts.StaleIfError
}

// current is the key for kid from the cached set, nil once the set is past StaleIfError. Callers hold s.mu.
func (s *Set) current(now time.Time, kid string) ed25519.PublicKey {
	if !s.usable(now) {
		return nil
	}
	return pickKey(s.keys, kid)
}

// lookup picks the key for kid from the current set and says whether a fetch is due. Callers hold s.mu.
func (s *Set) lookup(now time.Time, kid string, ignoreBackoff bool) (ed25519.PublicKey, bool) {
	k := s.current(now, kid)
	if !ignoreBackoff && s.backingOff(now) {
		return k, false
	}
	never := s.fetchedAt.IsZero()
	if never || now.Sub(s.fetchedAt) >= s.opts.MaxAge {
		return k, true
	}
	return k, k == nil && now.Sub(s.fetchedAt) >= s.opts.Cooldown
}

func (s *Set) backingOff(now time.Time) bool {
	return !s.failedAt.IsZero() && now.Sub(s.failedAt) < s.opts.FailureBackoff
}

// Key returns the key for kid (nil when there is none) and the fetch failure, if a fetch this call waited
// for failed. Both can be set: a failed refresh of a stale set still serves the stale key.
func (s *Set) Key(kid string) (ed25519.PublicKey, error) { return s.key(kid, false) }

// RetryKey is Key ignoring FailureBackoff (MaxAge and Cooldown still apply): one more try against the
// remote set, e.g. for a kid the last good set does not have.
func (s *Set) RetryKey(kid string) (ed25519.PublicKey, error) { return s.key(kid, true) }

// BackingOff: a fetch failed less than FailureBackoff ago, so Key serves the cached set without fetching.
func (s *Set) BackingOff() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.backingOff(s.opts.Now())
}

// HasKeys: a fetch has succeeded at least once (there is a last good set).
func (s *Set) HasKeys() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return !s.fetchedAt.IsZero()
}

func (s *Set) key(kid string, ignoreBackoff bool) (ed25519.PublicKey, error) {
	s.mu.RLock()
	k, due := s.lookup(s.opts.Now(), kid, ignoreBackoff)
	s.mu.RUnlock()
	if !due {
		return k, nil
	}

	s.mu.Lock()
	f := s.flight
	if f == nil {
		// re-check: a fetch may have completed between the two locks
		if k, due = s.lookup(s.opts.Now(), kid, ignoreBackoff); !due {
			s.mu.Unlock()
			return k, nil
		}
		f = &flight{done: make(chan struct{})}
		s.flight = f
		go s.runFlight(f)
	}
	s.mu.Unlock()

	// Waiters do not abandon on their own context: the fetch is bounded by FetchTimeout, and a cancelled
	// request must not turn into a spurious "no key" (the result is shared).
	<-f.done
	s.mu.RLock()
	k = s.current(s.opts.Now(), kid)
	s.mu.RUnlock()
	return k, f.err
}

// runFlight performs one fetch on behalf of every waiter. It never depends on a caller's context.
func (s *Set) runFlight(f *flight) {
	keys, err := s.fetch(context.Background())
	s.mu.Lock()
	if err == nil {
		s.keys, s.fetchedAt, s.failedAt = keys, s.opts.Now(), time.Time{}
	} else {
		s.failedAt = s.opts.Now()
	}
	s.flight = nil
	f.err = err
	s.mu.Unlock()
	close(f.done)
}
