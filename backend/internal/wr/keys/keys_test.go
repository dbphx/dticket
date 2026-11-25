package keys

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

var b64u = base64.RawURLEncoding

func newKey(t *testing.T, kid string) AdmissionKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return AdmissionKey{Kid: kid, PrivateJWK: JWK{Kty: "OKP", Crv: "Ed25519", X: b64u.EncodeToString(pub), D: b64u.EncodeToString(priv.Seed())}}
}

func testClaims() AdmissionClaims {
	now := time.Now().Unix()
	return AdmissionClaims{Sub: "c1", Qid: "main", Ep: 7, Jti: "j1", Seq: 5, Iat: now, Nbf: now, Exp: now + 900}
}

type jwksDoc struct {
	Keys []map[string]any `json:"keys"`
}

func parseJWKS(t *testing.T, b []byte) jwksDoc {
	t.Helper()
	var d jwksDoc
	require.NoError(t, json.Unmarshal(b, &d))
	return d
}

func admissionEnv(t *testing.T) map[string]string {
	t.Helper()
	k := newKey(t, "a1")
	raw, err := json.Marshal([]AdmissionKey{k})
	require.NoError(t, err)
	return map[string]string{"WR_ADMISSION_KEYS": string(raw), "WR_ADMISSION_ACTIVE_KID": "a1"}
}

func TestAdmissionSignerTokenVerifiesWithPublishedJWKS(t *testing.T) {
	k1, k2 := newKey(t, "wra-1"), newKey(t, "wra-2")
	s, err := NewAdmissionSigner([]AdmissionKey{k1, k2}, "wra-2")
	require.NoError(t, err)
	tok, err := s.Sign(context.Background(), testClaims())
	require.NoError(t, err)

	pubs := map[string]ed25519.PublicKey{}
	for _, k := range parseJWKS(t, s.JWKS()).Keys {
		x, err := b64u.DecodeString(k["x"].(string))
		require.NoError(t, err)
		pubs[k["kid"].(string)] = x
	}
	claims := jwt.MapClaims{}
	parsed, err := jwt.ParseWithClaims(tok, claims, func(tk *jwt.Token) (any, error) {
		require.Equal(t, "EdDSA", tk.Method.Alg())
		require.Equal(t, "wra-2", tk.Header["kid"])
		return pubs[tk.Header["kid"].(string)], nil
	}, jwt.WithValidMethods([]string{"EdDSA"}), jwt.WithIssuer("dticket-wr"), jwt.WithAudience("dticket-api"))
	require.NoError(t, err)
	require.True(t, parsed.Valid)
	require.Equal(t, "c1", claims["sub"])
	require.Equal(t, "main", claims["qid"])
	require.EqualValues(t, 5, claims["seq"])
	require.EqualValues(t, 7, claims["ep"])
	require.Equal(t, "j1", claims["jti"])
	require.NotNil(t, claims["exp"])
}

func TestAdmissionSignerJWKSExposesPublicKeysOnly(t *testing.T) {
	s, err := NewAdmissionSigner([]AdmissionKey{newKey(t, "a"), newKey(t, "b")}, "a")
	require.NoError(t, err)
	keys := parseJWKS(t, s.JWKS()).Keys
	require.Len(t, keys, 2)
	for _, k := range keys {
		require.NotContains(t, k, "d")
		require.Equal(t, "OKP", k["kty"])
		require.Equal(t, "Ed25519", k["crv"])
		require.Equal(t, "EdDSA", k["alg"])
		require.Equal(t, "sig", k["use"])
		require.NotEmpty(t, k["kid"])
	}
}

func TestAdmissionSignerRejectsUnknownActiveKid(t *testing.T) {
	_, err := NewAdmissionSigner(nil, "x")
	require.ErrorContains(t, err, "active")
}

func TestLoadAdmissionSigner(t *testing.T) {
	env := admissionEnv(t)
	s, err := LoadAdmissionSigner(env)
	require.NoError(t, err)
	require.Equal(t, "a1", s.ActiveKid)
	k := parseJWKS(t, s.JWKS()).Keys[0]
	require.Equal(t, "a1", k["kid"])
	require.Equal(t, "Ed25519", k["crv"])
}

func TestLoadAdmissionSignerBadInput(t *testing.T) {
	env := admissionEnv(t)
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range env {
			m[a] = b
		}
		m[k] = v
		return m
	}
	_, err := LoadAdmissionSigner(map[string]string{})
	require.ErrorContains(t, err, "WR_ADMISSION_KEYS")
	_, err = LoadAdmissionSigner(map[string]string{"WR_ADMISSION_KEYS": "nope", "WR_ADMISSION_ACTIVE_KID": "a1"})
	require.ErrorContains(t, err, "JSON")
	_, err = LoadAdmissionSigner(map[string]string{"WR_ADMISSION_KEYS": "[]", "WR_ADMISSION_ACTIVE_KID": "a1"})
	require.ErrorContains(t, err, "non-empty")
	_, err = LoadAdmissionSigner(with("WR_ADMISSION_ACTIVE_KID", "zz"))
	require.ErrorContains(t, err, "zz")
	_, err = LoadAdmissionSigner(with("WR_ADMISSION_KEYS", `[{"kid":"a1","privateJwk":{"kty":"OKP","crv":"Ed25519","x":"x"}}]`))
	require.ErrorContains(t, err, "private")
	dup := newKey(t, "a1")
	raw, _ := json.Marshal([]AdmissionKey{dup, dup})
	_, err = LoadAdmissionSigner(with("WR_ADMISSION_KEYS", string(raw)))
	require.ErrorContains(t, err, "duplicate")
}

func rnd(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

func keysJSON(m map[string]string) string {
	b, _ := json.Marshal(m)
	return string(b)
}

func TestLoadTicketKeyringLoadsKeysActiveAndCompromised(t *testing.T) {
	ring, err := LoadTicketKeyring(map[string]string{
		"WR_TICKET_KEYS": keysJSON(map[string]string{"k1": rnd(32), "k2": rnd(48)}), "WR_TICKET_ACTIVE_KID": "k2",
		"WR_TICKET_COMPROMISED_KIDS": "k1, ",
	})
	require.NoError(t, err)
	require.Equal(t, "k2", ring.ActiveKid)
	require.Len(t, ring.Keys["k1"], 32)
	require.Len(t, ring.Keys["k2"], 48)
	require.Equal(t, map[string]bool{"k1": true}, ring.Compromised)
}

func TestLoadTicketKeyringCompromisedOptional(t *testing.T) {
	ring, err := LoadTicketKeyring(map[string]string{"WR_TICKET_KEYS": keysJSON(map[string]string{"k1": rnd(32)}), "WR_TICKET_ACTIVE_KID": "k1"})
	require.NoError(t, err)
	require.Empty(t, ring.Compromised)
}

func TestLoadTicketKeyringErrors(t *testing.T) {
	_, err := LoadTicketKeyring(map[string]string{"WR_TICKET_KEYS": keysJSON(map[string]string{"k1": rnd(16)}), "WR_TICKET_ACTIVE_KID": "k1"})
	require.ErrorContains(t, err, "32")
	_, err = LoadTicketKeyring(map[string]string{"WR_TICKET_KEYS": keysJSON(map[string]string{"k1": rnd(32)}), "WR_TICKET_ACTIVE_KID": "nope"})
	require.ErrorContains(t, err, "nope")
	_, err = LoadTicketKeyring(map[string]string{"WR_TICKET_KEYS": "not json", "WR_TICKET_ACTIVE_KID": "k1"})
	require.ErrorContains(t, err, "WR_TICKET_KEYS")
	_, err = LoadTicketKeyring(map[string]string{})
	require.ErrorContains(t, err, "WR_TICKET")
	_, err = LoadTicketKeyring(map[string]string{"WR_TICKET_KEYS": "{}", "WR_TICKET_ACTIVE_KID": "k1"})
	require.ErrorContains(t, err, "non-empty")
}

func TestNodeBase64Lenient(t *testing.T) {
	std := rnd(32)
	url := strings.NewReplacer("+", "-", "/", "_", "=", "").Replace(std)
	require.Equal(t, nodeBase64(std), nodeBase64(url))
	require.Len(t, nodeBase64(std), 32)
}

// repoRoot finds the directory holding node_modules/jose so `jose` resolves like it does for the TS service.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "node_modules", "jose")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Skip("node_modules/jose not found")
		}
		dir = parent
	}
}

const joseScript = `
import { jwtVerify, createLocalJWKSet } from 'jose';
const jwks = JSON.parse(process.env.JWKS);
const { payload, protectedHeader } = await jwtVerify(process.env.TOKEN, createLocalJWKSet(jwks), {
  issuer: 'dticket-wr', audience: 'dticket-api',
});
if (protectedHeader.alg !== 'EdDSA' || protectedHeader.kid !== 'wra-interop') throw new Error('bad header ' + JSON.stringify(protectedHeader));
console.log(JSON.stringify(payload));
`

func TestAdmissionJWTVerifiesWithJose(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not on PATH")
	}
	root := repoRoot(t)
	s, err := NewAdmissionSigner([]AdmissionKey{newKey(t, "wra-interop")}, "wra-interop")
	require.NoError(t, err)
	c := testClaims()
	tok, err := s.Sign(context.Background(), c)
	require.NoError(t, err)

	run := func(token string) ([]byte, error) {
		cmd := exec.Command(node, "--input-type=module", "-e", joseScript)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "TOKEN="+token, "JWKS="+string(s.JWKS()))
		return cmd.CombinedOutput()
	}
	out, err := run(tok)
	require.NoError(t, err, string(out))
	var payload map[string]any
	require.NoError(t, json.Unmarshal(out, &payload), string(out))
	require.Equal(t, "dticket-wr", payload["iss"])
	require.Equal(t, "dticket-api", payload["aud"])
	require.Equal(t, "c1", payload["sub"])
	require.Equal(t, "main", payload["qid"])
	require.EqualValues(t, 5, payload["seq"])
	require.EqualValues(t, 7, payload["ep"])

	// a tampered token must be rejected by jose. Flip a character in the middle of the signature: the last
	// characters carry base64url padding bits a decoder ignores (and "AA" may be what was there already).
	sigAt := strings.LastIndex(tok, ".") + 1
	mid := sigAt + (len(tok)-sigAt)/2
	flip := byte('A')
	if tok[mid] == 'A' {
		flip = 'B'
	}
	tampered := tok[:mid] + string(flip) + tok[mid+1:]
	require.NotEqual(t, tok, tampered)
	_, err = run(tampered)
	require.Error(t, err)
}

// iatMs (07 §8.1) is minted only when set; iat stays whole seconds.
func TestAdmissionSignerIatMs(t *testing.T) {
	k := newKey(t, "wra-1")
	s, err := NewAdmissionSigner([]AdmissionKey{k}, "wra-1")
	require.NoError(t, err)
	claimsOf := func(c AdmissionClaims) map[string]any {
		tok, err := s.Sign(context.Background(), c)
		require.NoError(t, err)
		parts := strings.Split(tok, ".")
		raw, err := base64.RawURLEncoding.DecodeString(parts[1])
		require.NoError(t, err)
		var m map[string]any
		require.NoError(t, json.Unmarshal(raw, &m))
		return m
	}
	c := testClaims()
	require.NotContains(t, claimsOf(c), "iatMs")
	c.IatMs = c.Iat*1000 + 321
	m := claimsOf(c)
	require.EqualValues(t, c.IatMs, m["iatMs"])
	require.EqualValues(t, c.Iat, m["iat"])
}
