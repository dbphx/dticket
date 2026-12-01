package qr

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// ErrNotConfigured: neither TICKET_SIGNING_KEYS nor TICKET_SIGNING_ACTIVE_KID is set.
var ErrNotConfigured = errors.New("ticket signing keys not configured (TICKET_SIGNING_KEYS, TICKET_SIGNING_ACTIVE_KID)")

// Signer signs ticket QRs with the active kid and exposes every configured public key.
type Signer struct {
	active uint16
	priv   map[uint16]ed25519.PrivateKey
	pub    map[uint16]ed25519.PublicKey
}

// Sign stamps the active kid into p and signs it.
func (s *Signer) Sign(p Payload) (string, error) {
	p.Kid = s.active
	return Sign(p, s.priv[s.active])
}

func (s *Signer) ActiveKid() uint16 { return s.active }

// String names the kids only: a Signer printed or logged by mistake never shows key material.
func (s Signer) String() string {
	kids := slices.Sorted(maps.Keys(s.pub))
	return fmt.Sprintf("qr.Signer{active kid %d, kids %v}", s.active, kids)
}

// GoString is String (%#v).
func (s Signer) GoString() string { return s.String() }

// Format is String for every verb (%x, %q, %+v … never reach the key maps).
func (s Signer) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, s.String()) }

// PublicKeys returns a copy of kid -> public key for every configured key.
func (s *Signer) PublicKeys() map[uint16]ed25519.PublicKey { return maps.Clone(s.pub) }

func keyFail(msg string) error { return fmt.Errorf("invalid ticket signing key config: %s", msg) }

const keysShape = `TICKET_SIGNING_KEYS must be a non-empty JSON array [{"kid":1,"privateJwk":{"kty":"OKP","crv":"Ed25519","x":"…","d":"…"}}] with kid 1..65535`

// LoadSigner reads TICKET_SIGNING_KEYS (JSON [{kid, privateJwk}], kid an integer 1..65535) and
// TICKET_SIGNING_ACTIVE_KID. Both unset: ErrNotConfigured. Errors never contain key material.
func LoadSigner(env func(string) string) (*Signer, error) {
	rawKeys, rawActive := strings.TrimSpace(env("TICKET_SIGNING_KEYS")), strings.TrimSpace(env("TICKET_SIGNING_ACTIVE_KID"))
	if rawKeys == "" && rawActive == "" {
		return nil, ErrNotConfigured
	}
	if rawKeys == "" {
		return nil, keyFail("TICKET_SIGNING_KEYS is required")
	}
	if rawActive == "" {
		return nil, keyFail("TICKET_SIGNING_ACTIVE_KID is required")
	}
	active, err := strconv.ParseUint(rawActive, 10, 16)
	if err != nil || active == 0 {
		return nil, keyFail("TICKET_SIGNING_ACTIVE_KID must be an integer 1..65535")
	}
	var entries []struct {
		Kid        json.RawMessage `json:"kid"`
		PrivateJWK *struct {
			Kty string `json:"kty"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			D   string `json:"d"`
		} `json:"privateJwk"`
	}
	if err := json.Unmarshal([]byte(rawKeys), &entries); err != nil || len(entries) == 0 {
		return nil, keyFail(keysShape)
	}
	s := &Signer{active: uint16(active), priv: map[uint16]ed25519.PrivateKey{}, pub: map[uint16]ed25519.PublicKey{}}
	for _, e := range entries {
		kid, err := strconv.ParseUint(string(e.Kid), 10, 16) // a JSON integer only: "1", 1.5, 1e3 fail
		if err != nil || kid == 0 || e.PrivateJWK == nil {
			return nil, keyFail(keysShape)
		}
		j := e.PrivateJWK
		if j.Kty != "OKP" || j.Crv != "Ed25519" || j.X == "" {
			return nil, keyFail(keysShape)
		}
		if j.D == "" {
			return nil, keyFail(fmt.Sprintf("key %d has no private part (d)", kid))
		}
		if _, dup := s.priv[uint16(kid)]; dup {
			return nil, keyFail(fmt.Sprintf("duplicate kid %d", kid))
		}
		seed, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(j.D, "="))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, keyFail(fmt.Sprintf("key %d: private part (d) must be a base64url 32-byte Ed25519 seed", kid))
		}
		pk := ed25519.NewKeyFromSeed(seed)
		pub := pk.Public().(ed25519.PublicKey)
		if base64.RawURLEncoding.EncodeToString(pub) != strings.TrimRight(j.X, "=") {
			return nil, keyFail(fmt.Sprintf("key %d: x does not match d", kid))
		}
		s.priv[uint16(kid)] = pk
		s.pub[uint16(kid)] = pub
	}
	if _, ok := s.priv[s.active]; !ok {
		return nil, keyFail(fmt.Sprintf("active kid %d not found in TICKET_SIGNING_KEYS", active))
	}
	return s, nil
}
