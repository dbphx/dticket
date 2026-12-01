package testkit

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/dticket/backend/internal/tickets/qr"
)

// TicketSigningEnv is a test-only TICKET_SIGNING_KEYS / TICKET_SIGNING_ACTIVE_KID pair (kid 1, a fixed seed
// of 0x2a bytes): tests that issue tickets, or start ticketing, sign with it.
func TicketSigningEnv() map[string]string {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = 0x2a
	}
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	enc := base64.RawURLEncoding.EncodeToString
	return map[string]string{
		"TICKET_SIGNING_KEYS": fmt.Sprintf(`[{"kid":1,"privateJwk":{"kty":"OKP","crv":"Ed25519","x":%q,"d":%q}}]`,
			enc(pub), enc(seed)),
		"TICKET_SIGNING_ACTIVE_KID": "1",
	}
}

// TicketSigner is the qr.Signer of TicketSigningEnv.
func TicketSigner(t testing.TB) *qr.Signer {
	t.Helper()
	env := TicketSigningEnv()
	s, err := qr.LoadSigner(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("test ticket signer: %v", err)
	}
	return s
}
