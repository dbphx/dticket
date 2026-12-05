package adapters

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

// mockIdentity stands in for the TS mock-identity service: a JWKS endpoint and a token mint.
type mockIdentity struct {
	srv  *httptest.Server
	priv ed25519.PrivateKey
	kid  string
	ttl  time.Duration
	hits atomic.Int32
}

func newMockIdentity(t *testing.T, kid string, ttl time.Duration) *mockIdentity {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	m := &mockIdentity{priv: priv, kid: kid, ttl: ttl}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		m.hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(pub), "kid": kid, "alg": "EdDSA", "use": "sig",
		}}})
	})
	m.srv = httptest.NewServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockIdentity) jwksURL() string { return m.srv.URL + "/.well-known/jwks.json" }

// mint mirrors POST /dev/token of mock-identity (phone_verified defaults true, blocked false).
func (m *mockIdentity) mint(t *testing.T, extra map[string]any) (token, customerID string) {
	t.Helper()
	customerID = "cust-1"
	claims := jwt.MapClaims{
		"iss": "mock-identity", "aud": "dticket", "sub": customerID,
		"phone_verified": true, "blocked": false,
		"iat": time.Now().Unix(), "exp": time.Now().Add(m.ttl).Unix(),
	}
	for k, v := range extra {
		if v == nil {
			delete(claims, k)
		} else {
			claims[k] = v
		}
	}
	if s, ok := claims["sub"].(string); ok {
		customerID = s
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = m.kid
	s, err := tok.SignedString(m.priv)
	require.NoError(t, err)
	return s, customerID
}

func verifier(m *mockIdentity) *JwksAccessTokenVerifier {
	return NewJwksAccessTokenVerifier(m.jwksURL(), JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket"})
}

func requireAuth401(t *testing.T, err error) {
	t.Helper()
	var ae *AuthError
	require.True(t, errors.As(err, &ae), "want *AuthError, got %v", err)
	require.Equal(t, 401, ae.Status())
}

func TestJwksVerifier_MockIdentityTokenVerifiesViaJWKSURL(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	tok, cid := m.mint(t, map[string]any{"phone_verified": false})
	r, err := verifier(m).Verify(ctx, "Bearer "+tok)
	require.NoError(t, err)
	require.Equal(t, cid, r.CustomerID)
	require.Equal(t, false, r.Claims["phone_verified"])
	require.Equal(t, false, r.Claims["blocked"])
}

func TestJwksVerifier_UsesGivenCustomerID(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	tok, _ := m.mint(t, map[string]any{"sub": "abc"})
	r, err := verifier(m).Verify(ctx, "Bearer "+tok)
	require.NoError(t, err)
	require.Equal(t, "abc", r.CustomerID)
}

func TestJwksVerifier_ExpiredTokenIs401(t *testing.T) {
	old := newMockIdentity(t, "k1", -60*time.Second)
	tok, _ := old.mint(t, nil)
	_, err := verifier(old).Verify(ctx, "Bearer "+tok)
	requireAuth401(t, err)
}

func TestJwksVerifier_ForeignKeyIs401(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	foreign := newMockIdentity(t, "x", time.Hour)
	tok, _ := foreign.mint(t, nil)
	_, err := verifier(m).Verify(ctx, "Bearer "+tok)
	requireAuth401(t, err)
}

func TestJwksVerifier_MissingGarbageMalformedHeaderIs401(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	for _, h := range []string{"", "Bearer", "Bearer garbage", "Basic abc"} {
		_, err := verifier(m).Verify(ctx, h)
		requireAuth401(t, err)
	}
}

func TestJwksVerifier_WrongAudienceIs401(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	tok, _ := m.mint(t, nil)
	v := NewJwksAccessTokenVerifier(m.jwksURL(), JwksVerifierOptions{Issuer: "mock-identity", Audience: "other"})
	_, err := v.Verify(ctx, "Bearer "+tok)
	requireAuth401(t, err)
}

func TestJwksVerifier_BlockedFlagIsCarried(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	tok, _ := m.mint(t, map[string]any{"blocked": true})
	r, err := verifier(m).Verify(ctx, "Bearer "+tok)
	require.NoError(t, err)
	info, err := MockCustomerDirectory{}.Get(ctx, r.CustomerID, r.Claims)
	require.NoError(t, err)
	require.Equal(t, CustomerInfo{PhoneVerified: true, Blocked: true}, info)
}

func TestJwksVerifier_CachesByKidAndRefreshesUnknownKidAtMostEvery30s(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	now := time.Unix(1_000_000, 0)
	v := NewJwksAccessTokenVerifier(m.jwksURL(), JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket", Now: func() time.Time { return now }})
	tok, _ := m.mint(t, nil)
	for i := 0; i < 3; i++ {
		_, err := v.Verify(ctx, "Bearer "+tok)
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, m.hits.Load(), "known kid is served from the cache")

	other := newMockIdentity(t, "unknown", time.Hour)
	foreign, _ := other.mint(t, nil)
	_, err := v.Verify(ctx, "Bearer "+foreign)
	requireAuth401(t, err)
	require.EqualValues(t, 1, m.hits.Load(), "unknown kid within 30 s of the last fetch does not refetch")
	now = now.Add(31 * time.Second)
	_, err = v.Verify(ctx, "Bearer "+foreign)
	requireAuth401(t, err)
	require.EqualValues(t, 2, m.hits.Load(), "first unknown kid refreshes")
	_, err = v.Verify(ctx, "Bearer "+foreign)
	requireAuth401(t, err)
	require.EqualValues(t, 2, m.hits.Load(), "second unknown kid within 30 s does not refetch")
	now = now.Add(31 * time.Second)
	_, err = v.Verify(ctx, "Bearer "+foreign)
	requireAuth401(t, err)
	require.EqualValues(t, 3, m.hits.Load(), "after the cooldown it refreshes again")
}

func TestCustomerDirectory_MockReadsClaimsDefaultsFalse(t *testing.T) {
	d := MockCustomerDirectory{}
	i, _ := d.Get(ctx, "c", map[string]any{"phone_verified": true, "blocked": false})
	require.Equal(t, CustomerInfo{PhoneVerified: true}, i)
	i, _ = d.Get(ctx, "c", map[string]any{})
	require.Equal(t, CustomerInfo{}, i)
}

func TestCustomerDirectory_RealNotImplemented(t *testing.T) {
	_, err := RealCustomerDirectory{}.Get(ctx, "c", nil)
	require.EqualError(t, err, "not implemented: identity customer lookup (spec 04)")
}

func TestTurnstile_MockPassOnly(t *testing.T) {
	tv := MockTurnstileVerifier{}
	require.True(t, tv.Verify(ctx, "pass", TurnstileJoin, "1.1.1.1"))
	// a page built with a Cloudflare test site key sends the dummy token: the dev mock accepts it too
	require.True(t, tv.Verify(ctx, "XXXX.DUMMY.TOKEN.XXXX", TurnstileJoin, "1.1.1.1"))
	require.False(t, tv.Verify(ctx, "nope", TurnstileJoin, "1.1.1.1"))
	require.False(t, tv.Verify(ctx, "", TurnstileJoin, "1.1.1.1"))
}

type fakeDoer struct {
	calls  []*http.Request
	bodies []string
	fn     func() (*http.Response, error)
}

func (f *fakeDoer) Do(r *http.Request) (*http.Response, error) {
	f.calls = append(f.calls, r)
	b, _ := io.ReadAll(r.Body)
	f.bodies = append(f.bodies, string(b))
	return f.fn()
}

func resp(status int, body string) func() (*http.Response, error) {
	return func() (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewBufferString(body))}, nil
	}
}

func TestTurnstile_RealPostsToSiteverifyAndChecksAction(t *testing.T) {
	f := &fakeDoer{fn: resp(200, `{"success":true,"action":"wr-join"}`)}
	tv := NewRealTurnstileVerifier("sec", f)
	require.True(t, tv.Verify(ctx, "tok", TurnstileJoin, "9.9.9.9"))
	require.Len(t, f.calls, 1)
	require.Equal(t, "https://challenges.cloudflare.com/turnstile/v0/siteverify", f.calls[0].URL.String())
	require.Equal(t, http.MethodPost, f.calls[0].Method)
	require.Equal(t, "application/x-www-form-urlencoded", f.calls[0].Header.Get("Content-Type"))
	form, err := url.ParseQuery(f.bodies[0])
	require.NoError(t, err)
	key := form.Get("idempotency_key")
	require.Len(t, key, 36, "a UUID idempotency_key per verification")
	form.Del("idempotency_key")
	require.Equal(t, url.Values{"secret": {"sec"}, "response": {"tok"}, "remoteip": {"9.9.9.9"}}, form)
}

func TestTurnstile_RealFailsClosed(t *testing.T) {
	mk := func(fn func() (*http.Response, error)) *RealTurnstileVerifier {
		return NewRealTurnstileVerifier("s", &fakeDoer{fn: fn})
	}
	require.False(t, mk(resp(200, `{"success":true,"action":"wr-redeem"}`)).Verify(ctx, "t", TurnstileJoin, "i"))
	require.False(t, mk(resp(200, `{"success":false}`)).Verify(ctx, "t", TurnstileJoin, "i"))
	require.False(t, mk(resp(500, "x")).Verify(ctx, "t", TurnstileJoin, "i"))
	require.False(t, mk(func() (*http.Response, error) { return nil, errors.New("net") }).Verify(ctx, "t", TurnstileJoin, "i"))
	f := &fakeDoer{fn: resp(200, `{}`)}
	require.False(t, NewRealTurnstileVerifier("s", f).Verify(ctx, "", TurnstileJoin, "i"))
	require.Empty(t, f.calls)
}

// Check (checkout, 07 §8.1): a definitive "no" from siteverify is FAIL; when siteverify cannot answer
// (network error, timeout, 5xx, unreadable body) the verdict is UNAVAILABLE, so the checkout can tell the
// two apart (enforce: 403 BOT_CHECK_FAILED vs 503 BOT_CHECK_UNAVAILABLE). Verify still fails closed on both.
func TestTurnstile_CheckVerdicts(t *testing.T) {
	mk := func(fn func() (*http.Response, error)) *RealTurnstileVerifier {
		return NewRealTurnstileVerifier("s", &fakeDoer{fn: fn})
	}
	require.Equal(t, TurnstilePass, mk(resp(200, `{"success":true,"action":"checkout"}`)).Check(ctx, "t", TurnstileCheckout, "i"))
	require.Equal(t, TurnstileFail, mk(resp(200, `{"success":true,"action":"wr-join"}`)).Check(ctx, "t", TurnstileCheckout, "i"))
	require.Equal(t, TurnstileFail, mk(resp(200, `{"success":false,"error-codes":["timeout-or-duplicate"]}`)).Check(ctx, "t", TurnstileCheckout, "i"))
	require.Equal(t, TurnstileUnavailable, mk(resp(500, "x")).Check(ctx, "t", TurnstileCheckout, "i"))
	require.Equal(t, TurnstileFail, mk(resp(200, "not json")).Check(ctx, "t", TurnstileCheckout, "i"), "review I1: not client-triggerable")
	require.Equal(t, TurnstileUnavailable, mk(func() (*http.Response, error) { return nil, errors.New("net") }).Check(ctx, "t", TurnstileCheckout, "i"))
	f := &fakeDoer{fn: resp(200, `{}`)}
	require.Equal(t, TurnstileFail, NewRealTurnstileVerifier("s", f).Check(ctx, "", TurnstileCheckout, "i"))
	require.Empty(t, f.calls)

	m := MockTurnstileVerifier{}
	require.Equal(t, TurnstilePass, m.Check(ctx, "pass", TurnstileCheckout, "i"))
	require.Equal(t, TurnstileFail, m.Check(ctx, "nope", TurnstileCheckout, "i"))
	require.Equal(t, TurnstileFail, m.Check(ctx, "", TurnstileCheckout, "i"))
}

func TestMetrics_DevMetricsHoldsValue(t *testing.T) {
	m := &DevMetrics{}
	h, err := m.Read(ctx)
	require.NoError(t, err)
	require.Nil(t, h)
	want := core.Health{HoldP95Ms: 1, PgCpu: 2, Api5xxPct: 3, Ts: 4}
	m.Set(want)
	h, err = m.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, &want, h)
}

// PreferFresh (chaos CH-09b): the dev route's health wins while it is fresh, else the api's own report.
func TestMetrics_PreferFresh(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	over, base := &DevMetrics{}, &DevMetrics{}
	m := &PreferFresh{Override: over, Base: base, MaxAge: 30 * time.Second, Now: func() time.Time { return now }}
	h, err := m.Read(ctx)
	require.NoError(t, err)
	require.Nil(t, h)

	api := core.Health{Api5xxPct: 100, Ts: now.UnixMilli()}
	base.Set(api)
	h, err = m.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, &api, h, "no override: the api's report")

	dev := core.Health{Api5xxPct: 0, Ts: now.Add(-29 * time.Second).UnixMilli()}
	over.Set(dev)
	h, err = m.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, &dev, h, "a fresh override wins")

	over.Set(core.Health{Api5xxPct: 0, Ts: now.Add(-31 * time.Second).UnixMilli()})
	h, err = m.Read(ctx)
	require.NoError(t, err)
	require.Equal(t, &api, h, "a stale override is ignored")
}

const staffID = "0190a6c2-1b2c-7d3e-8f40-123456789abc"

func TestStaffAuth_MockAcceptsUUIDHeader(t *testing.T) {
	id, err := MockStaffAuth{}.Verify(ctx, http.Header{"X-Dev-Staff": {staffID}})
	require.NoError(t, err)
	require.Equal(t, staffID, id)
}

func TestStaffAuth_MockRejectsMissingNonUUIDAndArray(t *testing.T) {
	for _, h := range []http.Header{{}, {"X-Dev-Staff": {"nope"}}, {"X-Dev-Staff": {staffID, staffID}}} {
		_, err := MockStaffAuth{}.Verify(ctx, h)
		requireAuth401(t, err)
	}
}

func TestStaffAuth_RealIsAuthErrorNever500(t *testing.T) {
	_, err := RealStaffAuth{}.Verify(ctx, http.Header{})
	requireAuth401(t, err)
}

func TestNew_PicksMockPerMode(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	a, err := New(map[string]string{"APP_ENV": "test", "IDENTITY_MODE": "mock", "TURNSTILE_MODE": "mock", "METRICS_MODE": "mock", "STAFF_AUTH_MODE": "mock", "IDENTITY_JWKS_URL": m.jwksURL()})
	require.NoError(t, err)
	require.IsType(t, MockTurnstileVerifier{}, a.Turnstile)
	require.IsType(t, &DevMetrics{}, a.Metrics)
	// METRICS_MODE=real has no external pipeline: cmd/queue reads the api's published health (apihealth)
	ar, err := New(map[string]string{"APP_ENV": "test", "IDENTITY_MODE": "mock", "TURNSTILE_MODE": "mock", "METRICS_MODE": "real", "STAFF_AUTH_MODE": "mock", "IDENTITY_JWKS_URL": m.jwksURL()})
	require.NoError(t, err)
	require.Nil(t, ar.Metrics)
	tok, _ := m.mint(t, nil)
	r, err := a.AccessToken.Verify(ctx, "Bearer "+tok)
	require.NoError(t, err)
	require.NotEmpty(t, r.CustomerID)
}

// IDENTITY_MODE=mock with IDENTITY_ISSUER / IDENTITY_AUDIENCE set verifies those (the api's Go identity
// issues dev tokens as dticket-identity / web); unset keeps mock-identity / dticket. The customer
// directory stays the claims-based mock.
func TestNew_MockIdentityHonoursIssuerAudienceEnv(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	a, err := New(map[string]string{"APP_ENV": "test", "IDENTITY_MODE": "mock", "IDENTITY_JWKS_URL": m.jwksURL(),
		"IDENTITY_ISSUER": "dticket-identity", "IDENTITY_AUDIENCE": "web"})
	require.NoError(t, err)
	require.IsType(t, MockCustomerDirectory{}, a.Customers)
	tok, _ := m.mint(t, map[string]any{"iss": "dticket-identity", "aud": "web"})
	_, err = a.AccessToken.Verify(ctx, "Bearer "+tok)
	require.NoError(t, err)
	tok, _ = m.mint(t, nil) // mock-identity / dticket
	_, err = a.AccessToken.Verify(ctx, "Bearer "+tok)
	requireAuth401(t, err)
}

func TestNew_RealTurnstileRequiresSecretRealModesSelected(t *testing.T) {
	_, err := New(map[string]string{"APP_ENV": "test", "TURNSTILE_MODE": "real"})
	require.ErrorContains(t, err, "TURNSTILE_SECRET")
	a, err := New(map[string]string{"IDENTITY_MODE": "real", "TURNSTILE_MODE": "real", "TURNSTILE_SECRET": "s", "TURNSTILE_HOSTNAMES": "tickets.example.vn", "METRICS_MODE": "real", "STAFF_AUTH_MODE": "real",
		"IDENTITY_JWKS_URL": "http://x/jwks", "IDENTITY_ISSUER": "i", "IDENTITY_AUDIENCE": "a"})
	require.NoError(t, err)
	require.IsType(t, &RealTurnstileVerifier{}, a.Turnstile)
	require.IsType(t, RealCustomerDirectory{}, a.Customers)
	_, err = New(map[string]string{"APP_ENV": "test", "IDENTITY_MODE": "real"})
	require.ErrorContains(t, err, "IDENTITY_ISSUER")
}

func TestNew_ProductionFailsClosed(t *testing.T) {
	_, err := New(map[string]string{"NODE_ENV": "production"})
	require.Error(t, err)
	require.Regexp(t, `(?s)IDENTITY_MODE is unset.*IDENTITY_JWKS_URL is unset`, err.Error())
	_, err = New(map[string]string{"NODE_ENV": "production", "IDENTITY_MODE": "real", "TURNSTILE_MODE": "real", "METRICS_MODE": "real", "STAFF_AUTH_MODE": "mock",
		"IDENTITY_JWKS_URL": "http://x/j", "IDENTITY_ISSUER": "i", "IDENTITY_AUDIENCE": "a", "TURNSTILE_SECRET": "s", "TURNSTILE_HOSTNAMES": "tickets.example.vn"})
	require.ErrorContains(t, err, "STAFF_AUTH_MODE=mock")
	_, err = New(map[string]string{"NODE_ENV": "production", "IDENTITY_MODE": "real", "TURNSTILE_MODE": "real", "METRICS_MODE": "real", "STAFF_AUTH_MODE": "real",
		"IDENTITY_ISSUER": "i", "IDENTITY_AUDIENCE": "a", "TURNSTILE_SECRET": "s", "TURNSTILE_HOSTNAMES": "tickets.example.vn"})
	require.ErrorContains(t, err, "IDENTITY_JWKS_URL is unset")
}

func TestNew_ProductionAllRealAccepted(t *testing.T) {
	_, err := New(map[string]string{"NODE_ENV": "production", "IDENTITY_MODE": "real", "TURNSTILE_MODE": "real", "METRICS_MODE": "real", "STAFF_AUTH_MODE": "real",
		"IDENTITY_JWKS_URL": "http://x/j", "IDENTITY_ISSUER": "i", "IDENTITY_AUDIENCE": "a", "TURNSTILE_SECRET": "s", "TURNSTILE_HOSTNAMES": "tickets.example.vn"})
	require.NoError(t, err)
}

func TestNew_MockDefaultsOnlyInDevelopmentOrTest(t *testing.T) {
	for _, v := range []string{"development", "test", " Development "} {
		_, err := New(map[string]string{"APP_ENV": v})
		require.NoError(t, err, v)
	}
	// anything that is not explicitly development / test is production
	for _, env := range []map[string]string{{"NODE_ENV": "development"}, {"APP_ENV": "staging"}, {"APP_ENV": "production"}, {}} {
		_, err := New(env)
		require.ErrorContains(t, err, "refusing to start in production", env)
	}
	require.False(t, IsProduction(map[string]string{"APP_ENV": " TEST "}))
	require.True(t, IsProduction(map[string]string{"APP_ENV": "prod"}))
	require.True(t, IsProduction(map[string]string{"APP_ENV": "test", "NODE_ENV": " Production"}))
}

func TestJwksVerifier_OutageCallsOnErrorBadTokenDoesNot(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	var n atomic.Int32
	onError := func(error) { n.Add(1) }
	down := NewJwksAccessTokenVerifier("http://127.0.0.1:1/jwks.json", JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket", OnError: onError})
	tok, _ := m.mint(t, nil)
	_, err := down.Verify(ctx, "Bearer "+tok)
	requireAuth401(t, err)
	require.EqualValues(t, 1, n.Load())
	ok := NewJwksAccessTokenVerifier(m.jwksURL(), JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket", OnError: onError})
	_, err = ok.Verify(ctx, "Bearer garbage")
	requireAuth401(t, err)
	require.EqualValues(t, 1, n.Load())
}

func TestJwksVerifier_NoSubIs401WithoutOnErrorAndThrowingOnErrorStill401(t *testing.T) {
	m := newMockIdentity(t, "k3", time.Hour)
	tok, _ := m.mint(t, map[string]any{"sub": nil})
	var n atomic.Int32
	v := NewJwksAccessTokenVerifier(m.jwksURL(), JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket", OnError: func(error) { n.Add(1) }})
	_, err := v.Verify(ctx, "Bearer "+tok)
	requireAuth401(t, err)
	require.EqualError(t, err, "token has no sub")
	require.EqualValues(t, 0, n.Load())
	throwing := NewJwksAccessTokenVerifier("http://127.0.0.1:1/j.json", JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket",
		OnError: func(error) { panic("logger down") }})
	_, err = throwing.Verify(ctx, "Bearer "+tok)
	requireAuth401(t, err)
}

func TestNew_RejectsInvalidMode(t *testing.T) {
	_, err := New(map[string]string{"APP_ENV": "test", "IDENTITY_MODE": "bogus"})
	require.Error(t, err)
}

// --- event availability / redis event sink (no TS counterpart in adapters.test.ts; covered by the ported behaviour) ---

func TestFileEventAvailability_CachesFiveSecondsKeepsLastGood(t *testing.T) {
	p := filepath.Join(t.TempDir(), "events.json")
	write := func(s string) { require.NoError(t, os.WriteFile(p, []byte(s), 0o600)) }
	write(`[{"eventId":"e1","slug":"s","title":"T","status":"LOW"}]`)
	var now int64 = 1000
	f := NewFileEventAvailability(p, func() int64 { return now })
	l, err := f.List(ctx)
	require.NoError(t, err)
	require.Equal(t, []EventAvailability{{EventID: "e1", Slug: "s", Title: "T", Status: "LOW"}}, l)
	write(`[]`)
	now += 4999
	l, _ = f.List(ctx)
	require.Len(t, l, 1, "cached")
	now += 1
	l, _ = f.List(ctx)
	require.Empty(t, l, "refreshed")
	write(`[{"eventId":"e1","slug":"s","title":"T","status":"BOGUS"}]`)
	now += 5000
	l, err = f.List(ctx)
	require.NoError(t, err)
	require.Empty(t, l, "invalid file keeps the last good list")
	require.NoError(t, os.Remove(p))
	now += 5000
	l, err = NewFileEventAvailability(p, func() int64 { return now }).List(ctx)
	require.NoError(t, err)
	require.NotNil(t, l)
	require.Empty(t, l)
}

func TestDevEventsPathPointsAtRepoFile(t *testing.T) {
	l, err := NewFileEventAvailability(DevEventsPath, nil).List(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, l, DevEventsPath)
}

func TestDevEventsPathFromEnvOverride(t *testing.T) {
	require.Equal(t, DevEventsPath, DevEventsPathFrom(map[string]string{}))
	require.Equal(t, DevEventsPath, DevEventsPathFrom(map[string]string{DevEventsPathEnv: "  "}))
	require.Equal(t, "/srv/events.json", DevEventsPathFrom(map[string]string{DevEventsPathEnv: "/srv/events.json"}))
}

func TestRedisEventSink(t *testing.T) {
	var s RedisEventSink
	require.False(t, s.Pending())
	s.OnEvent(RedisEvent{Type: "FAILOVER", At: 1})
	require.True(t, s.Pending())
	mark := s.Mark()
	s.OnEvent(RedisEvent{Type: "REBOOT", At: 2})
	s.Clear(mark)
	require.True(t, s.Pending(), "an event that arrived during recovery is not lost")
	require.Equal(t, RedisEvent{Type: "REBOOT", At: 2}, *s.Last())
	s.ClearAll()
	require.False(t, s.Pending())
}

func TestJwksVerifier_FailedFetchDoesNotStartCooldown(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	var fail atomic.Bool
	fail.Store(true)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		resp, err := http.Get(m.jwksURL())
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(w, resp.Body)
	}))
	defer front.Close()
	var n atomic.Int32
	now := time.Unix(1_000_000, 0)
	v := NewJwksAccessTokenVerifier(front.URL, JwksVerifierOptions{Issuer: "mock-identity", Audience: "dticket",
		OnError: func(error) { n.Add(1) }, Now: func() time.Time { return now }})
	tok, _ := m.mint(t, nil)
	_, err := v.Verify(ctx, "Bearer "+tok)
	requireAuth401(t, err)
	require.EqualValues(t, 1, n.Load())
	fail.Store(false)
	now = now.Add(JWKSFailureBackoff) // a failure starts only the short negative cache, not the 30 s cooldown
	_, err = v.Verify(ctx, "Bearer "+tok)
	require.NoError(t, err)
}

func TestJwksVerifier_CancelledRequestContextDoesNotPoisonFetch(t *testing.T) {
	m := newMockIdentity(t, "k1", time.Hour)
	v := verifier(m)
	tok, _ := m.mint(t, nil)
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err := v.Verify(cctx, "Bearer "+tok)
	require.NoError(t, err, "fetch is independent of the caller's context")
	_, err = v.Verify(ctx, "Bearer "+tok)
	require.NoError(t, err)
}

func TestDefaultJWKSURLIsTheApiIdentity(t *testing.T) {
	require.Equal(t, "http://localhost:4020/v1/auth/.well-known/jwks.json", defaultJWKSURL)
}

// status.events from the catalog: SOLD_OUT at nothing left (or the event says so), LOW at ≤ 10 % left.
func TestAvailabilityStatus(t *testing.T) {
	for _, c := range []struct {
		status      string
		left, total int64
		want        string
	}{
		{"ON_SALE", 500, 1000, "AVAILABLE"},
		{"ON_SALE", 100, 1000, "LOW"},
		{"ON_SALE", 1, 1000, "LOW"},
		{"ON_SALE", 0, 1000, "SOLD_OUT"},
		{"SOLD_OUT", 10, 1000, "SOLD_OUT"},
		{"ON_SALE", 0, 0, "AVAILABLE"}, // nothing priced yet: not "sold out"
	} {
		if got := AvailabilityStatus(c.status, c.left, c.total); got != c.want {
			t.Errorf("%s %d/%d: %s, want %s", c.status, c.left, c.total, got, c.want)
		}
	}
}

// GO-API-132: the waiting room's verifier (TurnstileOptions) checks success, action, hostname (allow-list) and
// challenge_ts freshness; a reused / expired token (timeout-or-duplicate) is a definitive Fail; only "cannot
// answer" (network, 5xx, unreadable, internal-error) is Unavailable.
func TestTurnstile_WaitingRoomChecks(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	opts := TurnstileOptions{Hostnames: []string{"localhost", " DTicket-dev.dcompa.online "}, MaxAge: TurnstileTokenMaxAge, Now: func() time.Time { return now }}
	ts := func(ago time.Duration) string { return now.Add(-ago).Format(time.RFC3339Nano) }
	body := func(action, host, at string) string {
		return `{"success":true,"action":"` + action + `","hostname":"` + host + `","challenge_ts":"` + at + `"}`
	}
	check := func(secret, b string) TurnstileVerdict {
		return NewRealTurnstileVerifierWith(secret, &fakeDoer{fn: resp(200, b)}, opts).Check(ctx, "tok", TurnstileJoin, "1.2.3.4")
	}
	require.Equal(t, TurnstilePass, check("s", body("wr-join", "localhost", ts(10*time.Second))))
	require.Equal(t, TurnstilePass, check("s", body("wr-join", "dticket-dev.dcompa.online", ts(time.Minute))), "allow-list is case-insensitive")
	require.Equal(t, TurnstileFail, check("s", body("wr-redeem", "localhost", ts(time.Second))), "wrong action")
	require.Equal(t, TurnstileFail, check("s", body("wr-join", "evil.example", ts(time.Second))), "hostname not allowed")
	require.Equal(t, TurnstileFail, check("s", body("wr-join", "localhost", ts(TurnstileTokenMaxAge+TurnstileClockSkew+time.Second))), "stale challenge_ts")
	require.Equal(t, TurnstileFail, check("s", body("wr-join", "localhost", ts(-time.Minute))), "challenge_ts from the future")
	require.Equal(t, TurnstileFail, check("s", body("wr-join", "localhost", "")), "no challenge_ts")
	require.Equal(t, TurnstileFail, check("s", `{"success":false,"error-codes":["timeout-or-duplicate"]}`), "reused or expired token")
	require.Equal(t, TurnstileFail, check("s", `{"success":false,"error-codes":["invalid-input-response"]}`))
	require.Equal(t, TurnstileUnavailable, check("s", `{"success":false,"error-codes":["internal-error"]}`), "Cloudflare's own failure")

	// a Cloudflare test secret answers hostname example.com without action: accepted only with TestSecretsOK
	testAns := `{"success":true,"hostname":"example.com","challenge_ts":"` + ts(time.Second) + `"}`
	require.Equal(t, TurnstileFail, check("1x0000000000000000000000000000000AA", testAns))
	opts.TestSecretsOK = true
	require.Equal(t, TurnstilePass, check("1x0000000000000000000000000000000AA", testAns))
	require.Equal(t, TurnstileFail, check("2x0000000000000000000000000000000AA", `{"success":false,"error-codes":["invalid-input-response"]}`))
	require.Equal(t, TurnstileFail, check("s", testAns), "a real secret never skips the checks")

	// an oversized token never reaches siteverify
	f := &fakeDoer{fn: resp(200, body("wr-join", "localhost", ts(0)))}
	require.Equal(t, TurnstileFail, NewRealTurnstileVerifierWith("s", f, opts).Check(ctx, string(make([]byte, 2049)), TurnstileJoin, "i"))
	require.Empty(t, f.calls)
}

// The caller's deadline bounds siteverify: a slow Cloudflare is Unavailable, never Fail.
func TestTurnstile_TimeoutIsUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer srv.Close()
	tv := NewRealTurnstileVerifierWith("s", srv.Client(), TurnstileOptions{URL: srv.URL})
	c, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.Equal(t, TurnstileUnavailable, tv.Check(c, "tok", TurnstileJoin, "i"))
	require.Less(t, time.Since(start), time.Second)
}

func TestTurnstile_NewRealOptions(t *testing.T) {
	real := map[string]string{"IDENTITY_MODE": "real", "TURNSTILE_MODE": "real", "METRICS_MODE": "real", "STAFF_AUTH_MODE": "real",
		"IDENTITY_JWKS_URL": "http://x/j", "IDENTITY_ISSUER": "i", "IDENTITY_AUDIENCE": "a", "NODE_ENV": "production"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range real {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	_, err := New(with("TURNSTILE_SECRET", "1x0000000000000000000000000000000AA"))
	require.ErrorContains(t, err, "test secret")
	_, err = New(with("TURNSTILE_SECRET", "real-secret"))
	require.ErrorContains(t, err, "TURNSTILE_HOSTNAMES is required in production", "review I4: no placeholder default")
	a, err := New(with("TURNSTILE_SECRET", "real-secret", "TURNSTILE_HOSTNAMES", "tickets.example.vn"))
	require.NoError(t, err)
	rv := a.Turnstile.(*RealTurnstileVerifier)
	require.Equal(t, []string{"tickets.example.vn"}, rv.opts.Hostnames)
	require.Equal(t, TurnstileTokenMaxAge, rv.opts.MaxAge)
	require.False(t, rv.opts.TestSecretsOK)
	a, err = New(with("TURNSTILE_SECRET", "real-secret", "TURNSTILE_HOSTNAMES", "Tickets.Example.vn, ,www.example.vn"))
	require.NoError(t, err)
	require.Equal(t, []string{"tickets.example.vn", "www.example.vn"}, a.Turnstile.(*RealTurnstileVerifier).opts.Hostnames)
	a, err = New(with("TURNSTILE_SECRET", "1x0000000000000000000000000000000AA", "NODE_ENV", "", "APP_ENV", "development"))
	require.NoError(t, err)
	rv = a.Turnstile.(*RealTurnstileVerifier)
	require.True(t, rv.opts.TestSecretsOK)
	require.Equal(t, DevTurnstileHostnames, rv.opts.Hostnames)
}

// Review I1: the body is read whatever the status. Only Cloudflare's side (5xx, 429, network, deadline,
// internal-error) is Unavailable; 4xx and junk are Fail; a refused secret is Misconfigured (Check: Unavailable).
func TestTurnstile_SiteverifyClassification(t *testing.T) {
	sv := func(status int, body string) TurnstileVerdict {
		return NewRealTurnstileVerifierWith("s", &fakeDoer{fn: resp(status, body)}, TurnstileOptions{}).Siteverify(ctx, "t", TurnstileJoin, "i")
	}
	require.Equal(t, TurnstileUnavailable, sv(500, ""))
	require.Equal(t, TurnstileUnavailable, sv(503, `{"success":false}`))
	require.Equal(t, TurnstileUnavailable, sv(429, ""))
	require.Equal(t, TurnstileFail, sv(400, `{"success":false,"error-codes":["bad-request"]}`))
	require.Equal(t, TurnstileFail, sv(403, "<html>blocked</html>"))
	require.Equal(t, TurnstileFail, sv(404, ""))
	require.Equal(t, TurnstileFail, sv(200, "<html>captive portal</html>"))
	require.Equal(t, TurnstileFail, sv(200, `{"success":false,"error-codes":["internal-error","invalid-input-response"]}`))
	require.Equal(t, TurnstileUnavailable, sv(200, `{"success":false,"error-codes":["internal-error"]}`))
	before := TurnstileMisconfiguredTotal.Load()
	require.Equal(t, TurnstileMisconfigured, sv(200, `{"success":false,"error-codes":["invalid-input-secret"]}`))
	require.Equal(t, TurnstileMisconfigured, sv(400, `{"success":false,"error-codes":["missing-input-secret"]}`))
	require.Equal(t, before+2, TurnstileMisconfiguredTotal.Load())
	c := NewRealTurnstileVerifierWith("s", &fakeDoer{fn: resp(200, `{"success":false,"error-codes":["invalid-input-secret"]}`)}, TurnstileOptions{})
	require.Equal(t, TurnstileUnavailable, c.Check(ctx, "t", TurnstileCheckout, "i"), "the checkout: 503, never a 403 for everyone")
}

// The breaker's probe: any JSON answer is "Cloudflare answers"; no answer / 5xx / 429 is not.
func TestTurnstile_Probe(t *testing.T) {
	probe := func(fn func() (*http.Response, error)) (bool, *fakeDoer) {
		f := &fakeDoer{fn: fn}
		return NewRealTurnstileVerifierWith("sec", f, TurnstileOptions{}).Probe(ctx), f
	}
	ok, f := probe(resp(200, `{"success":false,"error-codes":["invalid-input-response"]}`))
	require.True(t, ok)
	form, _ := url.ParseQuery(f.bodies[0])
	require.Equal(t, "sec", form.Get("secret"))
	require.Equal(t, TurnstileProbeToken, form.Get("response"))
	// review N1: any answer below 500 with a body is healthy (4xx and 429 included: Cloudflare is up)
	for _, fn := range []func() (*http.Response, error){resp(400, `{"success":false,"error-codes":["bad-request"]}`),
		resp(429, "slow down"), resp(200, "junk")} {
		ok, _ = probe(fn)
		require.True(t, ok)
	}
	for _, fn := range []func() (*http.Response, error){resp(502, "bad gateway"), resp(503, ""), resp(200, ""),
		func() (*http.Response, error) { return nil, errors.New("net") }} {
		ok, _ = probe(fn)
		require.False(t, ok)
	}
}

// Review N1: for the breaker, 429 and internal-error are answers (a client can drive them); only no answer
// (network, deadline, 5xx) is "not answered". The verdict of the call itself stays Unavailable (503).
func TestTurnstile_SiteverifyAnswered(t *testing.T) {
	sv := func(fn func() (*http.Response, error)) (TurnstileVerdict, bool) {
		return NewRealTurnstileVerifierWith("s", &fakeDoer{fn: fn}, TurnstileOptions{}).SiteverifyAnswered(ctx, "t", TurnstileJoin, "i")
	}
	v, ans := sv(resp(429, ""))
	require.Equal(t, TurnstileUnavailable, v)
	require.True(t, ans)
	v, ans = sv(resp(200, `{"success":false,"error-codes":["internal-error"]}`))
	require.Equal(t, TurnstileUnavailable, v)
	require.True(t, ans)
	v, ans = sv(resp(503, ""))
	require.Equal(t, TurnstileUnavailable, v)
	require.False(t, ans)
	v, ans = sv(func() (*http.Response, error) { return nil, context.DeadlineExceeded })
	require.Equal(t, TurnstileUnavailable, v)
	require.False(t, ans)
	v, ans = sv(resp(200, `{"success":false,"error-codes":["invalid-input-response"]}`))
	require.Equal(t, TurnstileFail, v)
	require.True(t, ans)
}

// Review N1: the probe has its own small pool, apart from the request pool.
func TestTurnstile_ProbeOwnPool(t *testing.T) {
	v := NewRealTurnstileVerifierWith("s", nil, TurnstileOptions{})
	req := v.client.(*http.Client).Transport.(*http.Transport)
	probe := v.probe.(*http.Client).Transport.(*http.Transport)
	require.NotSame(t, req, probe)
	require.Equal(t, 256, req.MaxIdleConnsPerHost)
	require.Equal(t, 2, probe.MaxIdleConnsPerHost)
}

// Review I1: the verifier's own pool keeps connections alive (one TLS handshake for many checks).
func TestTurnstile_TransportReuse(t *testing.T) {
	tr := NewTurnstileTransport()
	require.Equal(t, 256, tr.MaxIdleConnsPerHost)
	require.NotNil(t, tr.TLSClientConfig.ClientSessionCache)
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"action":"wr-join"}`))
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	tr.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	v := NewRealTurnstileVerifierWith("s", &http.Client{Transport: tr}, TurnstileOptions{URL: srv.URL})
	for range 50 {
		require.Equal(t, TurnstilePass, v.Check(ctx, "tok", TurnstileJoin, "i"))
	}
	require.EqualValues(t, 1, conns.Load(), "kept alive: one connection for 50 sequential checks")
}
