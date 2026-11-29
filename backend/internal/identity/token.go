package identity

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// AccessTokenTTL is the buyer access-token lifetime (spec 04 §4.2).
const AccessTokenTTL = 900 * time.Second

// Signer mints buyer access tokens (EdDSA / Ed25519) with one key and publishes its JWKS.
type Signer struct {
	Kid      string
	Issuer   string
	Audience string
	priv     ed25519.PrivateKey
	pub      ed25519.PublicKey
	jwks     []byte
}

type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	D   string `json:"d,omitempty"`
	Kid string `json:"kid,omitempty"`
	Alg string `json:"alg,omitempty"`
	Use string `json:"use,omitempty"`
}

var b64u = base64.RawURLEncoding

// NewSigner loads an Ed25519 private JWK ({"kty":"OKP","crv":"Ed25519","x","d"}, IDENTITY_PRIVATE_JWK).
func NewSigner(privateJWK, kid, issuer, audience string) (*Signer, error) {
	var k jwk
	if err := json.Unmarshal([]byte(privateJWK), &k); err != nil {
		return nil, fmt.Errorf("IDENTITY_PRIVATE_JWK: %w", err)
	}
	if k.Kty != "OKP" || k.Crv != "Ed25519" || k.D == "" {
		return nil, errors.New("IDENTITY_PRIVATE_JWK: want an OKP Ed25519 private JWK (kty, crv, x, d)")
	}
	seed, err := b64u.DecodeString(strings.TrimRight(k.D, "="))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New("IDENTITY_PRIVATE_JWK: d is not a 32-byte base64url seed")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	s := newSigner(priv, kid, issuer, audience)
	if k.X != "" && strings.TrimRight(k.X, "=") != b64u.EncodeToString(s.pub) {
		return nil, errors.New("IDENTITY_PRIVATE_JWK: x does not match d")
	}
	return s, nil
}

// GenerateSigner makes a signer with a fresh key (dev / tests when IDENTITY_PRIVATE_JWK is unset).
func GenerateSigner(kid, issuer, audience string) (*Signer, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return newSigner(priv, kid, issuer, audience), nil
}

func newSigner(priv ed25519.PrivateKey, kid, issuer, audience string) *Signer {
	pub := priv.Public().(ed25519.PublicKey)
	body, _ := json.Marshal(map[string][]jwk{"keys": {{
		Kty: "OKP", Crv: "Ed25519", X: b64u.EncodeToString(pub), Kid: kid, Alg: "EdDSA", Use: "sig",
	}}})
	return &Signer{Kid: kid, Issuer: issuer, Audience: audience, priv: priv, pub: pub, jwks: body}
}

// JWKS is the public key set as JSON ({"keys":[...]}).
func (s *Signer) JWKS() []byte { return s.jwks }

// PublicKey is the in-process key lookup for api.BuyerAuthOptions.Keys (nil for an unknown kid).
func (s *Signer) PublicKey(kid string) (ed25519.PublicKey, error) {
	if kid != s.Kid {
		return nil, nil
	}
	return s.pub, nil
}

// AccessClaims are the buyer access-token claims beyond iss/aud/iat/exp (spec 04 §4.2).
type AccessClaims struct {
	Sub              string
	Sid              string
	PhoneVerified    bool
	Blocked          bool
	AccountCreatedAt *int64 // unix seconds; nil = omitted (unknown)
	// CustomerVersion is the claim cv: customer.state_version when the token was minted (0 = omitted, as in
	// tokens minted before the claim existed; a reader takes an absent cv as 0). Commerce reads its customer
	// projection only when that row is at least this version (orders.ProjectionSource).
	CustomerVersion int64
}

// Mint signs an access token valid for ttl from now.
func (s *Signer) Mint(c AccessClaims, now time.Time, ttl time.Duration) (string, error) {
	mc := jwt.MapClaims{
		"iss": s.Issuer, "aud": s.Audience, "sub": c.Sub, "sid": c.Sid,
		"iat": now.Unix(), "exp": now.Add(ttl).Unix(),
		"phone_verified": c.PhoneVerified, "blocked": c.Blocked,
	}
	if c.AccountCreatedAt != nil {
		mc["account_created_at"] = *c.AccountCreatedAt
	}
	if c.CustomerVersion > 0 {
		mc["cv"] = c.CustomerVersion
	}
	tk := jwt.NewWithClaims(jwt.SigningMethodEdDSA, mc)
	tk.Header["kid"] = s.Kid
	return tk.SignedString(s.priv)
}
