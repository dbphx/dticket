//go:build int

package tickets_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/tickets"
	"github.com/dticket/backend/internal/tickets/qr"
)

// signerOf builds a signer of kids (seed byte = kid + seedShift) with active kid.
func signerOf(t *testing.T, active uint16, seedShift byte, kids ...uint16) *qr.Signer {
	t.Helper()
	var entries []string
	for _, kid := range kids {
		seed := make([]byte, ed25519.SeedSize)
		for i := range seed {
			seed[i] = byte(kid) + seedShift
		}
		pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
		entries = append(entries, fmt.Sprintf(`{"kid":%d,"privateJwk":{"kty":"OKP","crv":"Ed25519","x":%q,"d":%q}}`, kid,
			base64.RawURLEncoding.EncodeToString(pub), base64.RawURLEncoding.EncodeToString(seed)))
	}
	env := map[string]string{"TICKET_SIGNING_KEYS": "[" + strings.Join(entries, ",") + "]", "TICKET_SIGNING_ACTIVE_KID": fmt.Sprint(active)}
	s, err := qr.LoadSigner(func(k string) string { return env[k] })
	require.NoError(t, err)
	return s
}

func TestSyncSigningKeys(t *testing.T) {
	e := startStateEnv(t) // svc_ticketing: the service's own privileges
	statuses := func() string {
		t.Helper()
		var s string
		require.NoError(t, e.owner.QueryRow(bg, `SELECT string_agg(kid || '=' || status, ',' ORDER BY kid) FROM ticketing.ticket_signing_key`).Scan(&s))
		return s
	}
	require.NoError(t, tickets.SyncSigningKeys(bg, e.svc, signerOf(t, 1, 0, 1), false, nil))
	require.Equal(t, "1=ACTIVE", statuses())
	require.NoError(t, tickets.SyncSigningKeys(bg, e.svc, signerOf(t, 1, 0, 1), false, nil), "idempotent")
	require.Equal(t, "1=ACTIVE", statuses())

	// rotation: kid 2 becomes active, kid 1 stays verifiable (RETIRED); a pre-staged kid 3 is RETIRED
	require.NoError(t, tickets.SyncSigningKeys(bg, e.svc, signerOf(t, 2, 0, 1, 2, 3), false, nil))
	require.Equal(t, "1=RETIRED,2=ACTIVE,3=RETIRED", statuses())
	require.Equal(t, 1, countOf(t, e, `SELECT count(*) FROM ticketing.ticket_signing_key WHERE kid = 1 AND retired_at IS NOT NULL`))

	// a known kid with another key: refused outside development, recorded anew in development
	err := tickets.SyncSigningKeys(bg, e.svc, signerOf(t, 2, 100, 2), false, nil)
	require.ErrorContains(t, err, "kid 2")
	require.NotContains(t, err.Error(), "privateJwk")
	require.NoError(t, tickets.SyncSigningKeys(bg, e.svc, signerOf(t, 2, 100, 2), true, nil))

	// back to kid 1 (re-activated); a REVOKED active kid is refused
	require.NoError(t, tickets.SyncSigningKeys(bg, e.svc, signerOf(t, 1, 0, 1), false, nil))
	require.Equal(t, "1=ACTIVE,2=RETIRED,3=RETIRED", statuses())
	_, err = e.owner.Exec(bg, `UPDATE ticketing.ticket_signing_key SET status = 'REVOKED', revoked_at = now() WHERE kid = 3`)
	require.NoError(t, err)
	require.ErrorContains(t, tickets.SyncSigningKeys(bg, e.svc, signerOf(t, 3, 0, 3), false, nil), "REVOKED")
	require.Error(t, tickets.SyncSigningKeys(bg, e.svc, signerOf(t, 40000, 0, 40000), false, nil), "kid over smallint")
}

func countOf(t *testing.T, e *stateEnv, sql string) int {
	t.Helper()
	var n int
	require.NoError(t, e.owner.QueryRow(bg, sql).Scan(&n))
	return n
}
