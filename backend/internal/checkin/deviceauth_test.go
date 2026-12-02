package checkin

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func testKey(t *testing.T) (*ecdsa.PrivateKey, json.RawMessage) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	x, y := make([]byte, 32), make([]byte, 32)
	k.X.FillBytes(x)
	k.Y.FillBytes(y)
	j, err := json.Marshal(map[string]string{"kty": "EC", "crv": "P-256", "x": b64(x), "y": b64(y)})
	require.NoError(t, err)
	return k, j
}

// webCryptoSign signs like WebCrypto ECDSA P-256 / SHA-256: raw r‖s, 32 bytes each.
func webCryptoSign(t *testing.T, k *ecdsa.PrivateKey, msg string) string {
	t.Helper()
	d := sha256.Sum256([]byte(msg))
	r, s, err := ecdsa.Sign(rand.Reader, k, d[:])
	require.NoError(t, err)
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return b64(sig)
}

func TestSigningString(t *testing.T) {
	body := []byte(`{"a":1}`)
	sum := sha256.Sum256(body)
	require.Equal(t, "POST\n/v1/checkin/scans?x=1\n1764547200000\n"+hex.EncodeToString(sum[:]),
		SigningString("POST", "/v1/checkin/scans?x=1", "1764547200000", body))
	empty := sha256.Sum256(nil)
	require.Equal(t, "GET\n/v1/checkin/sync\n1\n"+hex.EncodeToString(empty[:]), SigningString("GET", "/v1/checkin/sync", "1", nil))
}

func TestParsePublicKey(t *testing.T) {
	_, j := testKey(t)
	pub, err := ParsePublicKey(j)
	require.NoError(t, err)
	require.Equal(t, elliptic.P256(), pub.Curve)

	var m map[string]string
	require.NoError(t, json.Unmarshal(j, &m))
	bad := func(edit func(map[string]string)) json.RawMessage {
		c := map[string]string{}
		for k, v := range m {
			c[k] = v
		}
		edit(c)
		b, _ := json.Marshal(c)
		return b
	}
	for name, raw := range map[string]json.RawMessage{
		"kty":          bad(func(c map[string]string) { c["kty"] = "OKP" }),
		"crv":          bad(func(c map[string]string) { c["crv"] = "P-384" }),
		"short x":      bad(func(c map[string]string) { c["x"] = b64(make([]byte, 31)) }),
		"off curve":    bad(func(c map[string]string) { y := make([]byte, 32); y[31] = 1; c["y"] = b64(y) }),
		"private d":    bad(func(c map[string]string) { c["d"] = b64(make([]byte, 32)) }),
		"not base64":   bad(func(c map[string]string) { c["x"] = "!!" }),
		"not json":     json.RawMessage(`nope`),
		"empty":        nil,
		"zero point x": bad(func(c map[string]string) { c["x"] = b64(make([]byte, 32)); c["y"] = b64(make([]byte, 32)) }),
	} {
		_, err := ParsePublicKey(raw)
		require.Error(t, err, name)
	}
}

func TestVerifySignature(t *testing.T) {
	k, j := testKey(t)
	pub, err := ParsePublicKey(j)
	require.NoError(t, err)
	msg := SigningString("POST", "/v1/checkin/heartbeat", "1764547200000", []byte(`{}`))
	sig := webCryptoSign(t, k, msg)
	require.True(t, VerifySignature(pub, msg, sig))
	require.False(t, VerifySignature(pub, msg, sig+"=="), "padding refused: one encoding per signature")
	require.False(t, VerifySignature(pub, msg, sig+"="), "padding refused")
	require.False(t, VerifySignature(pub, msg+"x", sig), "other message")
	other, _ := testKey(t)
	require.False(t, VerifySignature(pub, msg, webCryptoSign(t, other, msg)), "other key")
	require.False(t, VerifySignature(pub, msg, ""), "no signature")
	require.False(t, VerifySignature(pub, msg, b64(make([]byte, 64))), "zeros")
	require.False(t, VerifySignature(pub, msg, sig[:20]), "short")
}

func TestTimestampWindow(t *testing.T) {
	now := time.UnixMilli(1764547200000)
	ok := func(ts string) bool { _, err := checkTimestamp(ts, now); return err == nil }
	require.True(t, ok("1764547200000"))
	require.True(t, ok("1764547500000"), "+5 min")
	require.True(t, ok("1764546900000"), "-5 min")
	require.False(t, ok("1764547500001"))
	require.False(t, ok("1764546840000"), "-6 min")
	require.False(t, ok(""))
	require.False(t, ok("abc"))
	require.False(t, ok("1764547200"), "seconds, not ms")
}

func TestReplayCache(t *testing.T) {
	c := newReplayCache(10 * time.Minute)
	now := time.Unix(1000, 0)
	require.True(t, c.first("a", now))
	require.False(t, c.first("a", now.Add(time.Minute)))
	require.True(t, c.first("b", now))
	require.True(t, c.first("a", now.Add(11*time.Minute)), "forgotten after the window")
}

func TestNormalizeEnrollCode(t *testing.T) {
	for in, want := range map[string]string{
		"ABCD2345":    "ABCD2345",
		"abcd-2345":   "ABCD2345",
		" ab cd 2345": "ABCD2345",
		"OIL1ABCD":    "0111ABCD", // Crockford: O → 0, I / L → 1
	} {
		got, ok := normalizeEnrollCode(in)
		require.True(t, ok, in)
		require.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "ABC", "ABCDEFGHJ", "ABCD234U", "ABCD23*5"} {
		_, ok := normalizeEnrollCode(in)
		require.False(t, ok, in)
	}
}
