package api

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"http://localhost:8080":             "http://localhost:8080",
		"http://localhost:8080/":            "http://localhost:8080",
		" HTTPS://Tickets.Example ":         "https://tickets.example",
		"https://tickets.example:443":       "https://tickets.example",
		"http://tickets.example:80":         "http://tickets.example",
		"https://tickets.example:8443":      "https://tickets.example:8443",
		"http://127.0.0.1:8080":             "http://127.0.0.1:8080",
		"http://[::1]:8080":                 "http://[::1]:8080",
		"https://dticket-dev.dcompa.online": "https://dticket-dev.dcompa.online",
	} {
		got, ok := NormalizeOrigin(in)
		require.True(t, ok, in)
		require.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "null", "localhost:8080", "ftp://x.example", "http://x.example/path",
		"http://user@x.example", "http://user:pw@x.example", "http://x.example?a=1", "http://x.example?",
		"http://x.example#f", "http://x.example:", "http://x.example:abc", "http://", "javascript:alert(1)", "//x.example"} {
		_, ok := NormalizeOrigin(in)
		require.False(t, ok, in)
	}
}
