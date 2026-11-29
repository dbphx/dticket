package api

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

// identityJWKS stands in for tools/mock-identity: a JWKS endpoint and a buyer-token minter for its key.
func identityJWKS(t *testing.T) (url string, mint func(c jwt.MapClaims) string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	body, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "x": base64.RawURLEncoding.EncodeToString(pub), "kid": "mid-1", "alg": "EdDSA", "use": "sig",
	}}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/.well-known/jwks.json", func(c jwt.MapClaims) string {
		now := time.Now().Unix()
		mc := jwt.MapClaims{"iss": "mock-identity", "aud": "dticket", "sub": "cid-1", "iat": now, "exp": now + 900}
		for k, v := range c {
			if v == nil {
				delete(mc, k)
			} else {
				mc[k] = v
			}
		}
		tk := jwt.NewWithClaims(jwt.SigningMethodEdDSA, mc)
		tk.Header["kid"] = "mid-1"
		s, err := tk.SignedString(priv)
		require.NoError(t, err)
		return s
	}
}

func TestBuyerAuth(t *testing.T) {
	url, mint := identityJWKS(t)
	a := NewRemoteBuyerAuth(url, "mock-identity", "dticket", nil)
	var seen string
	var pv bool
	var sid string
	h := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = CustomerID(r.Context())
		pv = PhoneVerifiedClaim(r.Context())
		sid = SessionID(r.Context())
		w.WriteHeader(204)
	}))
	call := func(auth string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/me/orders", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := call("Bearer " + mint(nil))
	require.Equal(t, 204, rec.Code)
	require.Equal(t, "cid-1", seen)
	// phone_verified claim: true / false / absent (false)
	for claim, want := range map[any]bool{true: true, false: false, nil: false} {
		require.Equal(t, 204, call("Bearer "+mint(jwt.MapClaims{"phone_verified": claim})).Code)
		require.Equal(t, want, pv, claim)
	}
	// sid claim: the session id, "" when absent (or not a string)
	for claim, want := range map[any]string{"0190a1b2-0000-7000-8000-000000000001": "0190a1b2-0000-7000-8000-000000000001", nil: "", 7: ""} {
		require.Equal(t, 204, call("Bearer "+mint(jwt.MapClaims{"sid": claim})).Code)
		require.Equal(t, want, sid, claim)
	}

	now := time.Now().Unix()
	for name, auth := range map[string]string{
		"none":         "",
		"not bearer":   "Basic " + mint(nil),
		"garbage":      "Bearer nope",
		"wrong iss":    "Bearer " + mint(jwt.MapClaims{"iss": "someone"}),
		"wrong aud":    "Bearer " + mint(jwt.MapClaims{"aud": "web"}),
		"expired":      "Bearer " + mint(jwt.MapClaims{"exp": now - 60}),
		"no sub":       "Bearer " + mint(jwt.MapClaims{"sub": nil}),
		"empty sub":    "Bearer " + mint(jwt.MapClaims{"sub": ""}),
		"empty bearer": "Bearer ",
	} {
		seen = ""
		rec := call(auth)
		require.Equal(t, 401, rec.Code, name)
		var body struct {
			Error struct {
				Code, Message string
				Details       map[string]any
			}
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), name)
		require.Equal(t, "UNAUTHENTICATED", body.Error.Code, name)
		require.Equal(t, "Authentication required.", body.Error.Message, name)
		require.NotNil(t, body.Error.Details, name)
		require.Empty(t, seen, name)
	}
}

func TestBuyerAuthKeysInProcess(t *testing.T) {
	// Task 4 (Go identity) verifies against its own keys without an HTTP JWKS fetch.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	a := NewBuyerAuth(BuyerAuthOptions{Issuer: "dticket-identity", Audience: "web", Keys: func(kid string) (ed25519.PublicKey, error) {
		if kid == "k1" {
			return pub, nil
		}
		return nil, nil
	}})
	now := time.Now().Unix()
	tk := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{"iss": "dticket-identity", "aud": "web", "sub": "c9", "iat": now, "exp": now + 900})
	tk.Header["kid"] = "k1"
	s, err := tk.SignedString(priv)
	require.NoError(t, err)
	sub, err := a.Verify(s)
	require.NoError(t, err)
	require.Equal(t, "c9", sub)
	tk.Header["kid"] = "k2"
	s, _ = tk.SignedString(priv)
	_, err = a.Verify(s)
	require.Error(t, err)
}

// round 4 / I2: a block holds at the api, with or without a waiting-room session: a token carrying
// blocked=true, or a customer the block marker names, is refused 403 ACCOUNT_BLOCKED; a marker lookup
// that cannot answer fails closed (503).
func TestBuyerAuthBlocked(t *testing.T) {
	url, mint := identityJWKS(t)
	blocked := map[string]bool{"cid-blocked": true}
	var lookupErr error
	a := NewRemoteBuyerAuth(url, "mock-identity", "dticket", nil)
	a.SetBlocked(func(_ context.Context, cid string) (bool, error) { return blocked[cid], lookupErr })
	h := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	call := func(tok string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/me/orders", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		h.ServeHTTP(rec, req)
		return rec
	}
	require.Equal(t, 204, call(mint(nil)).Code)
	rec := call(mint(jwt.MapClaims{"blocked": true}))
	require.Equal(t, 403, rec.Code)
	require.Contains(t, rec.Body.String(), "ACCOUNT_BLOCKED")
	rec = call(mint(jwt.MapClaims{"sub": "cid-blocked"}))
	require.Equal(t, 403, rec.Code)
	require.Contains(t, rec.Body.String(), "ACCOUNT_BLOCKED")
	lookupErr = errors.New("redis and pg down")
	rec = call(mint(nil))
	require.Equal(t, 503, rec.Code)
	require.NotEmpty(t, rec.Header().Get("Retry-After"))
}
