package checkin

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCSVCellGuard(t *testing.T) {
	for in, want := range map[string]string{"=SUM(A1)": "'=SUM(A1)", "+84": "'+84", "-1": "'-1", "@x": "'@x", "\tx": "'\tx",
		"Vé thường": "Vé thường", "": "", "a=b": "a=b"} {
		require.Equal(t, want, csvCell(in), in)
	}
}

func TestAcceptsGzip(t *testing.T) {
	for h, want := range map[string]bool{"gzip": true, "br, gzip;q=0.5": true, "gzip;q=0": false, "identity": false, "": false, "GZIP": true} {
		require.Equal(t, want, acceptsGzip(h), h)
	}
}

func TestNormalizeCode(t *testing.T) {
	c, ok := normalizeCode("abcd-efgh io", 10)
	require.True(t, ok)
	require.Equal(t, "ABCDEFGH10", c)
	_, ok = normalizeCode("ABC", 10)
	require.False(t, ok)
	_, ok = normalizeCode("ABCDEFGHJU", 10) // U is not Crockford
	require.False(t, ok)
}

// requestTarget is the request line's target as sent: the raw query is kept, nothing is re-encoded.
func TestRequestTarget(t *testing.T) {
	for _, target := range []string{"/v1/checkin/sync?since=123", "/v1/checkin/lookup?code=ABC", "/v1/checkin/lookup?code=ab%2Dcd",
		"/v1/checkin/bootstrap"} {
		r := httptest.NewRequest("GET", target, nil)
		require.Equal(t, target, requestTarget(r))
	}
}

func TestScanCheck(t *testing.T) {
	now := time.Now()
	id := uuid.Must(uuid.NewV7()).String()
	tk := uuid.NewString()
	ok := scanIn{ID: id, TicketID: &tk, Method: "QR", DeviceResult: "OK", ScannedAt: now.Format(time.RFC3339Nano)}
	_, reason := ok.check(now)
	require.Empty(t, reason)
	for name, mut := range map[string]func(*scanIn){
		"v4 id":         func(s *scanIn) { s.ID = uuid.NewString() },
		"result":        func(s *scanIn) { s.DeviceResult = "MAYBE" },
		"method":        func(s *scanIn) { s.Method = "MANUAL_PHONE" },
		"direction":     func(s *scanIn) { s.Direction = "OUT" },
		"future":        func(s *scanIn) { s.ScannedAt = now.Add(time.Hour).Format(time.RFC3339) },
		"no ticket":     func(s *scanIn) { s.TicketID = nil },
		"hash":          func(s *scanIn) { h := "zz"; s.RawHash = &h },
		"operator long": func(s *scanIn) { o := strings.Repeat("x", 41); s.OperatorLabel = &o },
	} {
		s := ok
		mut(&s)
		_, reason := s.check(now)
		require.NotEmpty(t, reason, name)
	}
}
