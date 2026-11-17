package adapters

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

// jwksKey is one signing key the controllable JWKS server can publish.
type jwksKey struct {
	kid  string
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newJwksKey(t *testing.T, kid string) jwksKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return jwksKey{kid: kid, pub: pub, priv: priv}
}

func (k jwksKey) mint(t *testing.T) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"iss": "mock-identity", "aud": "dticket", "sub": "cust-" + k.kid,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	})
	tok.Header["kid"] = k.kid
	s, err := tok.SignedString(k.priv)
	require.NoError(t, err)
	return s
}

// jwksServer publishes a swappable key set and can be told to fail (503) or hang until released.
type jwksServer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	keys    []jwksKey
	fail    bool
	hang    chan struct{} // non-nil: requests block until it is closed
	hits    atomic.Int32
	arrived chan struct{} // receives once per request (buffered)
}

func newJwksServer(t *testing.T, keys ...jwksKey) *jwksServer {
	t.Helper()
	s := &jwksServer{keys: keys, arrived: make(chan struct{}, 1024)}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		s.arrived <- struct{}{}
		s.mu.Lock()
		hang, fail, keys := s.hang, s.fail, s.keys
		s.mu.Unlock()
		if hang != nil {
			select {
			case <-hang:
			case <-r.Context().Done():
				return
			}
		}
		if fail {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		out := []map[string]string{}
		for _, k := range keys {
			out = append(out, map[string]string{"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(k.pub), "kid": k.kid})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": out})
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *jwksServer) set(f func(s *jwksServer)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// fakeClock is a goroutine-safe injectable clock.
type fakeClock struct{ ns atomic.Int64 }

func newFakeClock() *fakeClock {
	c := &fakeClock{}
	c.ns.Store(time.Unix(1_000_000, 0).UnixNano())
	return c
}
func (c *fakeClock) Now() time.Time          { return time.Unix(0, c.ns.Load()) }
func (c *fakeClock) Advance(d time.Duration) { c.ns.Add(int64(d)) }

func TestJwksVerifier_CachedKidIsNotBlockedByAHangingRefresh(t *testing.T) {
	known, other := newJwksKey(t, "k1"), newJwksKey(t, "k2")
	s := newJwksServer(t, known)
	clk := newFakeClock()
	v := NewJwksAccessTokenVerifier(s.srv.URL, JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket", Now: clk.Now, OnError: func(error) {}})
	_, err := v.Verify(ctx, "Bearer "+known.mint(t))
	require.NoError(t, err)
	<-s.arrived

	release := make(chan struct{})
	s.set(func(s *jwksServer) { s.hang = release })
	defer close(release)
	clk.Advance(31 * time.Second) // past the unknown-kid cooldown
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = v.Verify(ctx, "Bearer "+other.mint(t)) // unknown kid → refresh that hangs
	}()
	select {
	case <-s.arrived:
	case <-time.After(2 * time.Second):
		t.Fatal("unknown kid did not trigger a refresh")
	}

	start := time.Now()
	_, err = v.Verify(ctx, "Bearer "+known.mint(t))
	require.NoError(t, err)
	require.Less(t, time.Since(start), 100*time.Millisecond, "a cached kid must not wait behind the JWKS fetch")
}

func TestJwksVerifier_ConcurrentUnknownKidsShareOneFetch(t *testing.T) {
	key := newJwksKey(t, "k1")
	s := newJwksServer(t, key)
	release := make(chan struct{})
	s.set(func(s *jwksServer) { s.hang, s.fail = release, true })
	clk := newFakeClock()
	var reported atomic.Int32
	v := NewJwksAccessTokenVerifier(s.srv.URL, JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket", Now: clk.Now, OnError: func(error) { reported.Add(1) }})
	tok := key.mint(t)

	const n = 20
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := v.Verify(ctx, "Bearer "+tok)
			requireAuth401(t, err)
		}()
	}
	<-s.arrived
	time.Sleep(100 * time.Millisecond) // let the others pile up behind the pending fetch
	close(release)
	wg.Wait()
	require.EqualValues(t, 1, s.hits.Load(), "concurrent unknown-kid requests share one fetch")
}

func TestJwksVerifier_FailedFetchIsNegativelyCachedForAFewSeconds(t *testing.T) {
	key := newJwksKey(t, "k1")
	s := newJwksServer(t, key)
	s.set(func(s *jwksServer) { s.fail = true })
	clk := newFakeClock()
	var reported atomic.Int32
	v := NewJwksAccessTokenVerifier(s.srv.URL, JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket", Now: clk.Now, OnError: func(error) { reported.Add(1) }})
	tok := key.mint(t)
	for range 3 {
		_, err := v.Verify(ctx, "Bearer "+tok)
		requireAuth401(t, err)
	}
	require.EqualValues(t, 1, s.hits.Load(), "no refetch inside the failure backoff")
	require.EqualValues(t, 1, reported.Load())
	clk.Advance(JWKSFailureBackoff)
	s.set(func(s *jwksServer) { s.fail = false })
	_, err := v.Verify(ctx, "Bearer "+tok)
	require.NoError(t, err, "after the backoff the next request refetches")
	require.EqualValues(t, 2, s.hits.Load())
}

func TestJwksVerifier_CacheExpiresAfterMaxAge(t *testing.T) {
	a, b := newJwksKey(t, "a"), newJwksKey(t, "b")
	s := newJwksServer(t, a)
	clk := newFakeClock()
	v := NewJwksAccessTokenVerifier(s.srv.URL, JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket", Now: clk.Now})
	tokA := a.mint(t)
	_, err := v.Verify(ctx, "Bearer "+tokA)
	require.NoError(t, err)
	s.set(func(s *jwksServer) { s.keys = []jwksKey{b} }) // a rotated out (e.g. compromised)

	clk.Advance(JWKSCacheMaxAge - time.Second)
	_, err = v.Verify(ctx, "Bearer "+tokA)
	require.NoError(t, err, "still inside the max age: served from the cache")
	require.EqualValues(t, 1, s.hits.Load())

	clk.Advance(time.Second)
	_, err = v.Verify(ctx, "Bearer "+tokA)
	requireAuth401(t, err)
	require.EqualValues(t, 2, s.hits.Load(), "a cache older than the max age is refetched")
	_, err = v.Verify(ctx, "Bearer "+b.mint(t))
	require.NoError(t, err)
	require.EqualValues(t, 2, s.hits.Load())
}

func TestJwksVerifier_StaleCacheIsServedWhenTheRefreshFails(t *testing.T) {
	a := newJwksKey(t, "a")
	s := newJwksServer(t, a)
	clk := newFakeClock()
	var reported atomic.Int32
	v := NewJwksAccessTokenVerifier(s.srv.URL, JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket", Now: clk.Now, OnError: func(error) { reported.Add(1) }})
	tokA := a.mint(t)
	_, err := v.Verify(ctx, "Bearer "+tokA)
	require.NoError(t, err)
	s.set(func(s *jwksServer) { s.fail = true })
	clk.Advance(JWKSCacheMaxAge + time.Minute)
	_, err = v.Verify(ctx, "Bearer "+tokA)
	require.NoError(t, err, "identity down: keep serving the stale key set")
	require.EqualValues(t, 2, s.hits.Load())
	require.EqualValues(t, 1, reported.Load(), "the failed refresh is still reported")
	_, err = v.Verify(ctx, "Bearer "+tokA)
	require.NoError(t, err)
	require.EqualValues(t, 2, s.hits.Load(), "inside the failure backoff: no refetch")
}

func TestJwksVerifier_FetchFailureIsLoggedAsSlogJSON(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	v := NewJwksAccessTokenVerifier("http://127.0.0.1:1/jwks.json", JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket", Logger: log})
	_, err := v.Verify(ctx, "Bearer "+newJwksKey(t, "k").mint(t))
	requireAuth401(t, err)
	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line), "one JSON log line: %q", buf.String())
	require.Equal(t, "ERROR", line["level"])
	require.Equal(t, "JWKS fetch failure", line["msg"])
	require.NotEmpty(t, line["err"])
}

func TestJwksVerifier_FetchFailureDefaultsToSlogDefault(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	v := NewJwksAccessTokenVerifier("http://127.0.0.1:1/jwks.json", JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket"})
	_, err := v.Verify(ctx, "Bearer "+newJwksKey(t, "k").mint(t))
	requireAuth401(t, err)
	require.Contains(t, buf.String(), `"msg":"JWKS fetch failure"`)
}
