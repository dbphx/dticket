package identity

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

func TestNormalizeDestination(t *testing.T) {
	ok := map[[2]string]string{
		{"email", "  Alice@Gmail.COM "}: "alice@gmail.com",
		{"sms", "+84912345678"}:         "+84912345678",
		{"sms", "+84 91 234 5678"}:      "+84912345678",
		{"sms", "0912-345-678"}:         "+84912345678",
		{"sms", "84912345678"}:          "+84912345678",
	}
	for in, want := range ok {
		got, err := NormalizeDestination(in[0], in[1])
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	for _, in := range [][2]string{
		{"email", ""}, {"email", "nope"}, {"email", "a@b"}, {"email", "a b@c.de"},
		{"sms", "+14155550100"}, {"sms", "+4479460000"}, {"sms", "+8491234"}, {"sms", "abc"}, {"sms", ""},
		{"fax", "x"},
		// SEC-B1: NUL, other control characters and invalid UTF-8 never reach PG (22021 → was 500)
		{"email", "a@b\x00.com"}, {"email", "a@b.com\x00"}, {"email", "a\x00b@c.com"}, {"email", "a\x01b@c.com"},
		{"email", "a\xffb@c.com"}, {"sms", "+8491234567\x008"}, {"sms", "\x00+84912345678"},
	} {
		_, err := NormalizeDestination(in[0], in[1])
		require.Error(t, err, in)
	}
}

func TestMaskDestination(t *testing.T) {
	require.Equal(t, "a***@gmail.com", MaskDestination("email", "alice@gmail.com"))
	require.Equal(t, "a***@x.vn", MaskDestination("email", "a@x.vn"))
	require.Equal(t, "+84 91*** **78", MaskDestination("sms", "+84912345678"))
	// cut on runes, not bytes (a cut "é" would be invalid UTF-8 and fail the PG insert)
	got := MaskDestination("email", "élise@x.vn")
	require.Equal(t, "é***@x.vn", got)
	require.True(t, utf8.ValidString(got))
}

// Per-IP keys: IPv4 as is (also 4-in-6), IPv6 by its /64.
func TestIPKey(t *testing.T) {
	require.Equal(t, "198.51.100.7", ipKey("198.51.100.7"))
	require.Equal(t, "198.51.100.7", ipKey("::ffff:198.51.100.7"))
	require.Equal(t, "2001:db8:1:2::/64", ipKey("2001:db8:1:2:aaaa:bbbb:cccc:dddd"))
	require.Equal(t, ipKey("2001:db8:1:2::1"), ipKey("2001:db8:1:2:ffff::9"))
	require.NotEqual(t, ipKey("2001:db8:1:2::1"), ipKey("2001:db8:1:3::1"))
	require.Equal(t, "", ipKey("garbage"))
}

// round 4 / I3: clip cuts on a rune boundary and drops invalid UTF-8
func TestClipKeepsValidUTF8(t *testing.T) {
	for _, in := range []string{strings.Repeat("a", 511) + "é", strings.Repeat("é", 400), "x\xffy" + strings.Repeat("ư", 300)} {
		got := clip(in)
		require.True(t, utf8.ValidString(got), "%q", got[len(got)-4:])
		require.LessOrEqual(t, len(got), 512)
	}
	require.Equal(t, "short", clip("short"))
}
