package tickets

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

// Ticketing without signing keys refuses to start outside development / test; in development it starts
// with no signer (tickets.issue retries, never an unsigned ticket).
func TestLoadSignerPolicy(t *testing.T) {
	none := func(string) string { return "" }
	_, err := LoadSigner(none, false, slog.Default())
	require.True(t, errors.Is(err, ErrSigningRequired), err)
	s, err := LoadSigner(none, true, slog.Default())
	require.NoError(t, err)
	require.Nil(t, s)
	_, err = LoadSigner(func(k string) string {
		return map[string]string{"TICKET_SIGNING_ACTIVE_KID": "1"}[k]
	}, true, slog.Default())
	require.Error(t, err, "half a config is an error even in development")
}
