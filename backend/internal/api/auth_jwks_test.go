package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform/jwks"
)

// rotatingIdentity is identity's JWKS route with keys that can be added (rotation) and an outage switch; it
// counts the fetches.
type rotatingIdentity struct {
	mu      sync.Mutex
	keys    map[string]ed25519.PrivateKey
	down    atomic.Bool
	fetches atomic.Int64
	srv     *httptest.Server
}

func newRotatingIdentity(t *testing.T, kids ...string) *rotatingIdentity {
	t.Helper()
	r := &rotatingIdentity{keys: map[string]ed25519.PrivateKey{}}
	for _, k := range kids {
		r.add(t, k)
	}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.fetches.Add(1)
		if r.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		r.mu.Lock()
		var keys []map[string]string
		for kid, priv := range r.keys {
			pub := priv.Public().(ed25519.PublicKey)
			keys = append(keys, map[string]string{"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(pub), "kid": kid})
		}
		r.mu.Unlock()
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *rotatingIdentity) add(t *testing.T, kid string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	r.mu.Lock()
	r.keys[kid] = priv
	r.mu.Unlock()
}

func (r *rotatingIdentity) mint(t *testing.T, kid string) string {
	t.Helper()
	r.mu.Lock()
	priv := r.keys[kid]
	r.mu.Unlock()
	if priv == nil { // a kid identity never published: signed by a stranger's key
		_, priv, _ = ed25519.GenerateKey(rand.Reader)
	}
	now := time.Now().Unix()
	tk := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"iss": "dticket-identity", "aud": "web",
		"sub": "0190a1b2-0000-7000-8000-000000000001", "iat": now, "exp": now + 900})
	tk.Header["kid"] = kid
	s, err := tk.SignedString(priv)
	require.NoError(t, err)
	return s
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func buyerAuthOn(r *rotatingIdentity, clk *fakeClock) *BuyerAuth {
	o := jwks.BuyerOptions()
	o.Now = clk.now
	return NewJWKSBuyerAuth(jwks.New(r.srv.URL+"/v1/auth/.well-known/jwks.json", o), "dticket-identity", "web", nil)
}

// Identity rotates its signing key: a token with the new kid makes the verifier refetch the JWKS once and
// verify; further unknown kids within the cooldown (30 s) do not refetch (one fetch per 30 s at most), and
// the old kid keeps verifying from the cache without any fetch.
func TestBuyerAuthJWKSRotation(t *testing.T) {
	id := newRotatingIdentity(t, "idk-1")
	clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	a := buyerAuthOn(id, clk)

	_, err := a.Verify(id.mint(t, "idk-1"))
	require.NoError(t, err)
	require.EqualValues(t, 1, id.fetches.Load(), "first use fetches the set")
	for range 5 {
		_, err = a.Verify(id.mint(t, "idk-1"))
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, id.fetches.Load(), "a known kid is served from the cache: no per-request call to identity")

	id.add(t, "idk-2") // rotation: identity publishes the new key and signs with it
	clk.add(jwks.BuyerCooldown)
	_, err = a.Verify(id.mint(t, "idk-2"))
	require.NoError(t, err, "a new kid refetches the set once and verifies")
	require.EqualValues(t, 2, id.fetches.Load())
	_, err = a.Verify(id.mint(t, "idk-2"))
	require.NoError(t, err)
	require.EqualValues(t, 2, id.fetches.Load(), "the new kid is now cached")

	// a kid identity does not publish: one refetch per cooldown at most (no fetch storm from forged kids)
	clk.add(jwks.BuyerCooldown)
	for range 10 {
		_, err = a.Verify(id.mint(t, "forged"))
		require.Error(t, err)
	}
	require.EqualValues(t, 3, id.fetches.Load(), "ten unknown-kid tokens within 30 s: one refetch")
	clk.add(jwks.BuyerCooldown / 2)
	_, err = a.Verify(id.mint(t, "forged"))
	require.Error(t, err)
	require.EqualValues(t, 3, id.fetches.Load(), "still inside the cooldown")
	clk.add(jwks.BuyerCooldown / 2)
	_, err = a.Verify(id.mint(t, "forged"))
	require.Error(t, err)
	require.EqualValues(t, 4, id.fetches.Load(), "the cooldown is over: one more refetch")
	_, err = a.Verify(id.mint(t, "idk-1"))
	require.NoError(t, err, "the old kid still verifies")
}

// Identity goes down: the cached keys keep verifying for 1 h past the cache max-age (stale-if-error), with no
// fetch storm (one retry per failure backoff); after that no token verifies until identity answers again.
func TestBuyerAuthJWKSStaleIfError(t *testing.T) {
	id := newRotatingIdentity(t, "idk-1")
	clk := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	a := buyerAuthOn(id, clk)
	_, err := a.Verify(id.mint(t, "idk-1"))
	require.NoError(t, err)

	id.down.Store(true)
	clk.add(jwks.BuyerMaxAge) // the set is stale: the next use tries a refetch, which fails
	_, err = a.Verify(id.mint(t, "idk-1"))
	require.NoError(t, err, "identity down: the cached key still verifies")
	fetches := id.fetches.Load()
	require.EqualValues(t, 2, fetches)
	for range 20 {
		_, err = a.Verify(id.mint(t, "idk-1"))
		require.NoError(t, err)
	}
	require.EqualValues(t, fetches, id.fetches.Load(), "within the failure backoff: no new fetch")

	clk.add(jwks.BuyerStaleIfError - time.Minute) // 59 min into the outage
	_, err = a.Verify(id.mint(t, "idk-1"))
	require.NoError(t, err, "still within stale-if-error (1 h)")

	clk.add(2 * time.Minute) // past max-age + 1 h
	_, err = a.Verify(id.mint(t, "idk-1"))
	require.Error(t, err, "past stale-if-error the cached keys no longer verify")

	id.down.Store(false)
	clk.add(jwks.DefaultFailureBackoff)
	_, err = a.Verify(id.mint(t, "idk-1"))
	require.NoError(t, err, "identity back: a refetch restores verification")
}
