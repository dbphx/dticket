package keys

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/golang-jwt/jwt/v5"
)

const (
	AdmissionIssuer   = "dticket-wr"
	AdmissionAudience = "dticket-api"
)

// AdmissionClaims mirrors the TS interface; Qid is always "main".
type AdmissionClaims struct {
	Sub string
	Qid string
	Ep  int64
	Jti string
	Seq int64
	Iat int64
	Nbf int64
	Exp int64
	// IatMs is the issue time in Unix ms (claim "iatMs"; 0 = not sent). iat is whole seconds; the checkout's
	// SUPERHUMAN_CHECKOUT rule (07 §8.1) needs the sub-second time. Verifiers that do not know it ignore it.
	IatMs int64
}

// JWK is the subset of an OKP/Ed25519 JWK the signer uses.
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	D   string `json:"d,omitempty"`
}

type AdmissionKey struct {
	Kid        string `json:"kid"`
	PrivateJWK JWK    `json:"privateJwk"`
}

type publicJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
}

// AdmissionSigner is the Ed25519 admission-token signer (spec 06 §5.2): several kids, signs with the active one.
type AdmissionSigner struct {
	ActiveKid string
	priv      map[string]ed25519.PrivateKey
	jwks      []byte
}

func NewAdmissionSigner(keys []AdmissionKey, activeKid string) (*AdmissionSigner, error) {
	found := false
	for _, k := range keys {
		if k.Kid == activeKid {
			found = true
		}
	}
	if !found {
		return nil, fmt.Errorf("active admission kid %q not found in keys", activeKid)
	}
	s := &AdmissionSigner{ActiveKid: activeKid, priv: map[string]ed25519.PrivateKey{}}
	pub := make([]publicJWK, 0, len(keys))
	for _, k := range keys {
		seed, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(k.PrivateJWK.D, "="))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("key %q: private part (d) must be a base64url 32-byte Ed25519 seed", k.Kid)
		}
		pk := ed25519.NewKeyFromSeed(seed)
		x := base64.RawURLEncoding.EncodeToString(pk.Public().(ed25519.PublicKey))
		if k.PrivateJWK.X != x {
			return nil, fmt.Errorf("key %q: x does not match d", k.Kid)
		}
		s.priv[k.Kid] = pk
		// never expose the private scalar
		pub = append(pub, publicJWK{Kty: "OKP", Crv: "Ed25519", X: x, Kid: k.Kid, Alg: "EdDSA", Use: "sig"})
	}
	b, err := json.Marshal(struct {
		Keys []publicJWK `json:"keys"`
	}{pub})
	if err != nil {
		return nil, err
	}
	s.jwks = b
	return s, nil
}

// Sign mints the admission JWT with the active key.
func (s *AdmissionSigner) Sign(_ context.Context, c AdmissionClaims) (string, error) {
	claims := jwt.MapClaims{
		"qid": c.Qid, "ep": c.Ep, "seq": c.Seq,
		"iss": AdmissionIssuer, "aud": AdmissionAudience,
		"sub": c.Sub, "jti": c.Jti, "iat": c.Iat, "nbf": c.Nbf, "exp": c.Exp,
	}
	if c.IatMs > 0 {
		claims["iatMs"] = c.IatMs
	}
	t := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	t.Header["kid"] = s.ActiveKid
	return t.SignedString(s.priv[s.ActiveKid])
}

// JWKS returns the public key set as JSON ({"keys":[...]}).
func (s *AdmissionSigner) JWKS() []byte { return append([]byte(nil), s.jwks...) }

func admFail(msg string) error { return fmt.Errorf("invalid admission key config: %s", msg) }

// LoadAdmissionSigner loads the signer from env: WR_ADMISSION_KEYS = JSON [{kid, privateJwk}] and WR_ADMISSION_ACTIVE_KID.
func LoadAdmissionSigner(env map[string]string) (*AdmissionSigner, error) {
	var problems []string
	rawKeys, active := env["WR_ADMISSION_KEYS"], env["WR_ADMISSION_ACTIVE_KID"]
	if rawKeys == "" {
		problems = append(problems, "WR_ADMISSION_KEYS is required")
	}
	if active == "" {
		problems = append(problems, "WR_ADMISSION_ACTIVE_KID is required")
	}
	if len(problems) > 0 {
		return nil, admFail(strings.Join(problems, "; "))
	}
	var raw any
	if err := json.Unmarshal([]byte(rawKeys), &raw); err != nil {
		return nil, admFail("WR_ADMISSION_KEYS is not valid JSON")
	}
	const shape = `WR_ADMISSION_KEYS must be a non-empty JSON array [{"kid":"...","privateJwk":{"kty":"OKP","crv":"Ed25519",...}}]`
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil, admFail(shape)
	}
	keys := make([]AdmissionKey, 0, len(arr))
	for _, it := range arr {
		o, ok := it.(map[string]any)
		if !ok {
			return nil, admFail(shape)
		}
		kid, ok1 := o["kid"].(string)
		pj, ok2 := o["privateJwk"].(map[string]any)
		if !ok1 || kid == "" || !ok2 {
			return nil, admFail(shape)
		}
		kty, _ := pj["kty"].(string)
		crv, _ := pj["crv"].(string)
		x, _ := pj["x"].(string)
		d := ""
		if dv, present := pj["d"]; present {
			ds, isStr := dv.(string)
			if !isStr {
				return nil, admFail(shape)
			}
			d = ds
		}
		if kty != "OKP" || crv != "Ed25519" || x == "" {
			return nil, admFail(shape)
		}
		keys = append(keys, AdmissionKey{Kid: kid, PrivateJWK: JWK{Kty: kty, Crv: crv, X: x, D: d}})
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if k.PrivateJWK.D == "" {
			return nil, admFail(fmt.Sprintf("key %q has no private part (d)", k.Kid))
		}
		if seen[k.Kid] {
			return nil, admFail(fmt.Sprintf("duplicate kid %q", k.Kid))
		}
		seen[k.Kid] = true
	}
	if !seen[active] {
		return nil, admFail(fmt.Sprintf("active kid %q not found in WR_ADMISSION_KEYS", active))
	}
	return NewAdmissionSigner(keys, active)
}
