package httpapi

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The edge caches /wr/v1/status under a key built from $arg_q/$arg_event (case-insensitive names, raw
// values): only the exact canonical query may produce a 200, or one spelling fills another's cache entry.
func TestStatusQueryIsCanonical(t *testing.T) {
	ev := "0b7c4f8e-1d2a-4c3b-9e8f-112233445566"
	for _, c := range []struct{ raw, q, event string }{
		{"", "", ""},
		{"q=main", "main", ""},
		{"q=" + ev, ev, ""},
		{"event=" + ev, "", ev},
	} {
		q, event, err := statusQuery(c.raw)
		require.NoError(t, err, c.raw)
		require.Equal(t, c.q, q, c.raw)
		require.Equal(t, c.event, event, c.raw)
	}
	for _, raw := range []string{
		"EVENT=" + ev, "Event=" + ev, "Q=main", "%71=main", "q=%6dain", "event=" + strings.ToUpper(ev),
		"event=" + ev[:35] + "%36", "event=" + ev + "&event=" + ev, "q=main&q=main", "event=" + ev + "&q=main",
		"q=main&x=1", "x=1", "event=" + ev + "&", "&event=" + ev, "q=main;x=1", "event=main", "q=", "event=",
		"q", "event", "q=main#x", "q=bad", "event=nope", "q=main&", "=main",
	} {
		_, _, err := statusQuery(raw)
		require.Error(t, err, raw)
		require.Equal(t, "WR_QUEUE_INVALID", err.(*ApiError).Code, raw)
	}
}
