package identity

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

// parseWithJWKS verifies a token against a JWKS document, as the queue does.
func parseWithJWKS(t *testing.T, jwks []byte, token, iss, aud string) jwt.MapClaims {
	t.Helper()
	var set struct {
		Keys []struct{ Kty, Crv, X, Kid, Alg, Use string }
	}
	require.NoError(t, json.Unmarshal(jwks, &set))
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(token, claims, func(tk *jwt.Token) (any, error) {
		for _, k := range set.Keys {
			if k.Kid == tk.Header["kid"] {
				require.Equal(t, "OKP", k.Kty)
				require.Equal(t, "Ed25519", k.Crv)
				require.Equal(t, "EdDSA", k.Alg)
				require.Equal(t, "sig", k.Use)
				x, err := base64.RawURLEncoding.DecodeString(k.X)
				require.NoError(t, err)
				return ed25519.PublicKey(x), nil
			}
		}
		t.Fatalf("no key for kid %v", tk.Header["kid"])
		return nil, nil
	}, jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithIssuer(iss), jwt.WithAudience(aud))
	require.NoError(t, err)
	return claims
}

func TestSignerMintAndJWKS(t *testing.T) {
	s, err := GenerateSigner("k1", "dticket-identity", "web")
	require.NoError(t, err)
	now := time.Now()
	at := int64(1700000000)
	tok, err := s.Mint(AccessClaims{Sub: "c1", Sid: "s1", PhoneVerified: true, AccountCreatedAt: &at}, now, AccessTokenTTL)
	require.NoError(t, err)
	c := parseWithJWKS(t, s.JWKS(), tok, "dticket-identity", "web")
	require.Equal(t, "c1", c["sub"])
	require.Equal(t, "s1", c["sid"])
	require.Equal(t, "web", c["aud"], "aud is a plain string, as jose setAudience('x')")
	require.Equal(t, true, c["phone_verified"])
	require.Equal(t, false, c["blocked"])
	require.EqualValues(t, at, c["account_created_at"])
	require.EqualValues(t, now.Unix()+900, c["exp"])
	require.EqualValues(t, now.Unix(), c["iat"])

	pub, err := s.PublicKey("k1")
	require.NoError(t, err)
	require.NotNil(t, pub)
	pub, _ = s.PublicKey("k2")
	require.Nil(t, pub)

	tok, err = s.Mint(AccessClaims{Sub: "c1", Sid: "s1"}, now, AccessTokenTTL)
	require.NoError(t, err)
	c = parseWithJWKS(t, s.JWKS(), tok, "dticket-identity", "web")
	_, has := c["account_created_at"]
	require.False(t, has)
}

func TestNewSignerFromJWK(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	b := base64.RawURLEncoding
	j, _ := json.Marshal(map[string]string{"kty": "OKP", "crv": "Ed25519", "x": b.EncodeToString(pub), "d": b.EncodeToString(priv.Seed())})
	s, err := NewSigner(string(j), "k1", "i", "a")
	require.NoError(t, err)
	got, _ := s.PublicKey("k1")
	require.Equal(t, pub, got)

	other, _, _ := ed25519.GenerateKey(nil)
	bad, _ := json.Marshal(map[string]string{"kty": "OKP", "crv": "Ed25519", "x": b.EncodeToString(other), "d": b.EncodeToString(priv.Seed())})
	_, err = NewSigner(string(bad), "k1", "i", "a")
	require.Error(t, err)
	_, err = NewSigner(`{"kty":"EC"}`, "k1", "i", "a")
	require.Error(t, err)
	_, err = NewSigner(`nope`, "k1", "i", "a")
	require.Error(t, err)
}
