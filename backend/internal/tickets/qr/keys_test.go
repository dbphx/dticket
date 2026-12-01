package qr

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func jwkEntry(kid any, seedByte byte) string {
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = seedByte
	}
	k := ed25519.NewKeyFromSeed(seed)
	x := base64.RawURLEncoding.EncodeToString(k.Public().(ed25519.PublicKey))
	d := base64.RawURLEncoding.EncodeToString(seed)
	return fmt.Sprintf(`{"kid":%v,"privateJwk":{"kty":"OKP","crv":"Ed25519","x":%q,"d":%q}}`, kid, x, d)
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadSigner(t *testing.T) {
	s, err := LoadSigner(envOf(map[string]string{
		"TICKET_SIGNING_KEYS":       "[" + jwkEntry(1, 1) + "," + jwkEntry(2, 2) + "]",
		"TICKET_SIGNING_ACTIVE_KID": "2",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if s.ActiveKid() != 2 || len(s.PublicKeys()) != 2 {
		t.Fatalf("active %d, %d keys", s.ActiveKid(), len(s.PublicKeys()))
	}
	p := vectorPayloads()[1].p
	p.Kid = 77 // the signer always stamps its active kid
	text, err := s.Sign(p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Verify(text, s.PublicKeys())
	if err != nil || got.Kid != 2 || got.Seat != p.Seat {
		t.Fatalf("Verify = %+v, %v", got, err)
	}
	// PublicKeys is a copy
	s.PublicKeys()[2] = nil
	if _, err := Verify(text, s.PublicKeys()); err != nil {
		t.Fatal("PublicKeys leaked internal map")
	}
}

func TestLoadSignerNotConfigured(t *testing.T) {
	if _, err := LoadSigner(envOf(nil)); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v, want ErrNotConfigured", err)
	}
}

func TestLoadSignerRejects(t *testing.T) {
	good := jwkEntry(1, 1)
	badX := strings.Replace(jwkEntry(1, 1), `"x":"`, `"x":"A`, 1)
	cases := map[string][2]string{
		"keys without active":   {"[" + good + "]", ""},
		"active without keys":   {"", "1"},
		"not json":              {"{", "1"},
		"empty array":           {"[]", "1"},
		"active not a number":   {"[" + good + "]", "one"},
		"active not configured": {"[" + good + "]", "2"},
		"string kid":            {"[" + jwkEntry(`"1"`, 1) + "]", "1"},
		"kid 0":                 {"[" + jwkEntry(0, 1) + "]", "0"},
		"kid too big":           {"[" + jwkEntry(65536, 1) + "]", "65536"},
		"kid fraction":          {"[" + jwkEntry(1.5, 1) + "]", "1"},
		"duplicate kid":         {"[" + good + "," + jwkEntry(1, 2) + "]", "1"},
		"x mismatch":            {"[" + badX + "]", "1"},
		"no d":                  {`[{"kid":1,"privateJwk":{"kty":"OKP","crv":"Ed25519","x":"AAAA"}}]`, "1"},
		"wrong kty":             {`[{"kid":1,"privateJwk":{"kty":"EC","crv":"P-256","x":"AAAA","d":"AAAA"}}]`, "1"},
	}
	for name, c := range cases {
		_, err := LoadSigner(envOf(map[string]string{"TICKET_SIGNING_KEYS": c[0], "TICKET_SIGNING_ACTIVE_KID": c[1]}))
		if err == nil || errors.Is(err, ErrNotConfigured) {
			t.Errorf("%s: err = %v, want a config error", name, err)
		} else if strings.Contains(err.Error(), base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))) {
			t.Errorf("%s: error leaks key material: %v", name, err)
		}
	}
}

// A Signer printed by mistake (%v, %+v, %#v, %x, a log attribute) never shows key material.
func TestSignerNeverPrintsKeys(t *testing.T) {
	s, err := LoadSigner(envOf(map[string]string{"TICKET_SIGNING_KEYS": "[" + jwkEntry(1, 1) + "," + jwkEntry(2, 2) + "]",
		"TICKET_SIGNING_ACTIVE_KID": "2"}))
	if err != nil {
		t.Fatal(err)
	}
	var secrets []string
	for kid := range s.priv {
		for _, b := range [][]byte{s.priv[kid].Seed(), s.priv[kid], s.pub[kid]} {
			secrets = append(secrets, hex.EncodeToString(b), base64.RawURLEncoding.EncodeToString(b),
				strings.Trim(fmt.Sprint(b[:8]), "[]"), fmt.Sprintf("%#v", b[:8])[len("[]byte{"):])
		}
	}
	for _, out := range []string{s.String(), s.GoString(), fmt.Sprint(s), fmt.Sprintf("%v|%+v|%#v|%s|%x|%q", s, s, s, s, s, s),
		fmt.Sprintf("%v|%+v|%#v|%x", *s, *s, *s, *s)} {
		if !strings.Contains(out, "active kid 2") {
			t.Errorf("%q: want the kids", out)
		}
		for _, sec := range secrets {
			if strings.Contains(out, sec) {
				t.Fatalf("%q leaks key material (%s)", out, sec)
			}
		}
	}
}
