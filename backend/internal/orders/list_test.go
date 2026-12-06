package orders

import (
	"encoding/base64"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCursorRoundTrip(t *testing.T) {
	at := time.Date(2026, 12, 6, 10, 11, 12, 123456000, time.UTC)
	c := Cursor{CreatedAt: at, ID: "0f5a7a3e-1111-4000-8000-000000000001"}
	s := EncodeCursor(c)
	require.NotContains(t, s, c.ID, "the cursor is opaque")
	got, err := DecodeCursor(s)
	require.NoError(t, err)
	require.Equal(t, c, got)
	// microsecond precision (timestamptz): nanoseconds are dropped, never rounded up past the row
	got, err = DecodeCursor(EncodeCursor(Cursor{CreatedAt: at.Add(999), ID: c.ID}))
	require.NoError(t, err)
	require.Equal(t, at, got.CreatedAt)
}

func TestCursorTampering(t *testing.T) {
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for name, s := range map[string]string{
		"empty":           "",
		"not base64":      "!!!",
		"padded base64":   base64.URLEncoding.EncodeToString([]byte("v1:1:0f5a7a3e-1111-4000-8000-000000000001")),
		"no prefix":       b64("1733480000000000:0f5a7a3e-1111-4000-8000-000000000001"),
		"other version":   b64("v2:1733480000000000:0f5a7a3e-1111-4000-8000-000000000001"),
		"no id":           b64("v1:1733480000000000"),
		"bad time":        b64("v1:abc:0f5a7a3e-1111-4000-8000-000000000001"),
		"negative time":   b64("v1:-5:0f5a7a3e-1111-4000-8000-000000000001"),
		"bad id":          b64("v1:1733480000000000:not-a-uuid"),
		"sql in id":       b64("v1:1733480000000000:' OR 1=1 --"),
		"uppercase uuid":  b64("v1:1733480000000000:0F5A7A3E-1111-4000-8000-000000000001"),
		"too long cursor": b64("v1:1:" + string(make([]byte, 200))),
	} {
		_, err := DecodeCursor(s)
		require.True(t, errors.Is(err, errBadCursor), name)
	}
}

func TestParseListQuery(t *testing.T) {
	parse := func(raw string) (ListQuery, error) {
		v, err := url.ParseQuery(raw)
		require.NoError(t, err)
		return ParseListQuery(v)
	}
	q, err := parse("")
	require.NoError(t, err)
	require.Equal(t, ListDefaultLimit, q.Limit)
	require.Nil(t, q.After)
	require.Empty(t, q.Statuses)

	q, err = parse("limit=7")
	require.NoError(t, err)
	require.Equal(t, 7, q.Limit)
	q, err = parse("limit=500")
	require.NoError(t, err)
	require.Equal(t, ListMaxLimit, q.Limit, "clamped")

	for _, bad := range []string{"limit=0", "limit=-1", "limit=abc", "limit=", "cursor=zzz", "status=BOGUS", "status=PAID,nope"} {
		_, err := parse(bad)
		var ae *apiError
		require.True(t, errors.As(err, &ae), bad)
		require.Equal(t, 400, ae.Status, bad)
		require.Equal(t, "VALIDATION_FAILED", ae.Code, bad)
	}

	q, err = parse("status=PAID,PENDING_PAYMENT,PAID")
	require.NoError(t, err)
	require.Equal(t, []Status{StatusPaid, StatusPendingPayment}, q.Statuses)

	c := Cursor{CreatedAt: time.UnixMicro(1_733_480_000_000_000).UTC(), ID: "0f5a7a3e-1111-4000-8000-000000000001"}
	q, err = parse("cursor=" + EncodeCursor(c))
	require.NoError(t, err)
	require.Equal(t, &c, q.After)
}
