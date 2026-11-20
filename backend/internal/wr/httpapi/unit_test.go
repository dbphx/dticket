package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"

	"github.com/dticket/backend/internal/platform/proxyaddr"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestEventTypeOf(t *testing.T) {
	m := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	for _, c := range []struct {
		body any
		want string
	}{
		{map[string]any{"type": "FAILOVER"}, "FAILOVER"},
		{map[string]any{"type": "REBOOT"}, "REBOOT"},
		{map[string]any{"type": "OTHER"}, ""},
		{m(map[string]any{"type": "REBOOT"}), "REBOOT"},
		{"not json", ""},
		{nil, ""},
		{[]any{"Failover"}, ""},
		{map[string]any{"Type": "Notification", "Message": m(map[string]string{"ElastiCache:FailoverComplete": "x"})}, "FAILOVER"},
		{map[string]any{"Type": "Notification", "Message": m(map[string]string{"ElastiCache:NodeReplaceComplete": "x"})}, "REBOOT"},
		{map[string]any{"Type": "Notification", "Message": "ElastiCache:CacheNodeRebootComplete"}, "REBOOT"},
		{map[string]any{"Type": "Notification", "Message": m("FailoverStarted")}, "FAILOVER"},
		{map[string]any{"Type": "Notification", "Message": m(map[string]string{"ElastiCache:SnapshotComplete": "x"})}, ""},
		{map[string]any{"Type": "SubscriptionConfirmation", "Message": "Failover"}, ""},
		{map[string]any{"Type": "Notification", "Message": 5}, ""},
	} {
		require.Equal(t, c.want, EventTypeOf(c.body), "%v", c.body)
	}
}

func TestClientIP(t *testing.T) {
	req := func(remote string, h ...string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		for i := 0; i+1 < len(h); i += 2 {
			r.Header.Add(h[i], h[i+1])
		}
		return r
	}
	ip := func(p *string) string {
		if p == nil {
			return "<nil>"
		}
		return *p
	}
	hops := func(n int) trustProxy { return proxyaddr.Hops(n) }
	cidrs := func(s ...string) trustProxy {
		tp, err := newTrustProxy(nil, s)
		require.NoError(t, err)
		return tp
	}
	for _, c := range []struct {
		name string
		r    *http.Request
		tp   trustProxy
		cf   bool
		want string
	}{
		{"no XFF: the socket", req("127.0.0.1:1"), hops(1), false, "127.0.0.1"},
		{"1 hop: last XFF entry", req("127.0.0.1:1", "X-Forwarded-For", "203.0.113.9, 10.0.0.1"), hops(1), false, "10.0.0.1"},
		{"1 hop: spoofed left entries ignored", req("127.0.0.1:1", "X-Forwarded-For", "6.6.6.6, 198.51.100.7"), hops(1), false, "198.51.100.7"},
		{"2 hops", req("127.0.0.1:1", "X-Forwarded-For", "6.6.6.6, 198.51.100.7, 10.0.0.2"), hops(2), false, "198.51.100.7"},
		{"hops beyond the list: leftmost", req("127.0.0.1:1", "X-Forwarded-For", "198.51.100.7"), hops(5), false, "198.51.100.7"},
		{"0 hops: the socket", req("127.0.0.1:1", "X-Forwarded-For", "6.6.6.6"), hops(0), false, "127.0.0.1"},
		{"several XFF headers are one list", req("127.0.0.1:1", "X-Forwarded-For", "6.6.6.6", "X-Forwarded-For", "198.51.100.8"), hops(1), false, "198.51.100.8"},
		{"not an IP → nil", req("127.0.0.1:1", "X-Forwarded-For", "garbage"), hops(1), false, "<nil>"},
		{"CIDRs: trusted socket and proxies skipped", req("10.0.0.5:1", "X-Forwarded-For", "6.6.6.6, 198.51.100.7, 10.0.0.9"), cidrs("10.0.0.0/8"), false, "198.51.100.7"},
		{"CIDRs: untrusted socket", req("192.0.2.1:1", "X-Forwarded-For", "198.51.100.7"), cidrs("10.0.0.0/8"), false, "192.0.2.1"},
		{"CIDRs: single address", req("10.0.0.5:1", "X-Forwarded-For", "198.51.100.7"), cidrs("10.0.0.5"), false, "198.51.100.7"},
		{"CIDRs: loopback name", req("127.0.0.1:1", "X-Forwarded-For", "198.51.100.7"), cidrs("loopback"), false, "198.51.100.7"},
		{"ipv6 socket", req("[::1]:1"), hops(1), false, "::1"},
		{"cloudfront ignored unless trusted", req("127.0.0.1:1", "X-Forwarded-For", "198.51.100.7", "CloudFront-Viewer-Address", "2001:db8::5:51234"), hops(1), false, "198.51.100.7"},
		{"cloudfront v6", req("127.0.0.1:1", "X-Forwarded-For", "198.51.100.7", "CloudFront-Viewer-Address", "2001:db8::5:51234"), hops(1), true, "2001:db8::5"},
		{"cloudfront v4", req("127.0.0.1:1", "CloudFront-Viewer-Address", " 203.0.113.4:443 "), hops(1), true, "203.0.113.4"},
		{"cloudfront garbage falls back", req("127.0.0.1:1", "X-Forwarded-For", "198.51.100.7", "CloudFront-Viewer-Address", "nope"), hops(1), true, "198.51.100.7"},
	} {
		require.Equal(t, c.want, ip(clientIP(c.r, c.tp, c.cf)), c.name)
	}
}

func TestCookieAndDeviceHash(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Cookie", "a=b; dt_wrt= tok.sig ;x=y")
	v, ok := cookie(r, "dt_wrt")
	require.True(t, ok)
	require.Equal(t, "tok.sig", v)
	_, ok = cookie(r, "nope")
	require.False(t, ok)
	require.Nil(t, deviceHash(r))
	r.Header.Set("X-Device-Hash", "  abc  ")
	require.Equal(t, "abc", *deviceHash(r))
	long := make([]byte, 300)
	for i := range long {
		long[i] = 'z'
	}
	r.Header.Set("X-Device-Hash", string(long))
	require.Len(t, *deviceHash(r), 128)
	require.Equal(t, "dt_wr=j; HttpOnly; Secure; SameSite=Lax; Path=/v1; Max-Age=0", admissionCookie("j", -5))
}

// Node decodes header values as latin1 (one char per byte), so the PG text written is always valid UTF-8.
func TestDeviceHashLatin1(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header["X-Device-Hash"] = []string{"ab\xffcd"}
	got := *deviceHash(r)
	require.Equal(t, "ab\u00ffcd", got)
	require.True(t, utf8.ValidString(got))

	// 200 bytes of UTF-8 "é" (0xC3 0xA9) → 200 latin1 chars "Ã©…" → first 128 chars, never cut mid-rune
	r.Header["X-Device-Hash"] = []string{strings.Repeat("é", 100)}
	got = *deviceHash(r)
	require.True(t, utf8.ValidString(got))
	require.Equal(t, 128, utf8.RuneCountInString(got))
	require.Equal(t, strings.Repeat("\u00c3\u00a9", 64), got)

	// JS trim(): NBSP (0xA0) is whitespace, U+0085 is not
	r.Header["X-Device-Hash"] = []string{"\xa0 x\x85\t"}
	require.Equal(t, "x\u0085", *deviceHash(r))
	r.Header["X-Device-Hash"] = []string{" \xa0 "}
	require.Nil(t, deviceHash(r))
	require.Equal(t, "dt_wr=j; HttpOnly; Secure; SameSite=Lax; Path=/v1; Max-Age=899", admissionCookie("j", 899.9))
}

func TestAccountCreatedAtMs(t *testing.T) {
	v := func(x any) string {
		p := AccountCreatedAtMs(map[string]any{"account_created_at": x})
		if p == nil {
			return "<nil>"
		}
		return fmt.Sprint(*p)
	}
	require.Equal(t, "1700000000000", v(float64(1_700_000_000)))
	require.Equal(t, "1700000000000", v("1700000000"))
	require.Equal(t, "1700000000000", v("2023-11-14T22:13:20Z"))
	require.Equal(t, "<nil>", v(""))
	require.Equal(t, "<nil>", v("nope"))
	require.Equal(t, "<nil>", v(true))
	require.Equal(t, "<nil>", v(nil))
	require.Nil(t, AccountCreatedAtMs(map[string]any{}))
}

func TestOutageClassification(t *testing.T) {
	for _, err := range []error{
		errors.New("Connection is closed."), errors.New("READONLY You can't write"), errors.New("LOADING Redis is loading"),
		errors.New("MASTERDOWN x"), errors.New("CLUSTERDOWN x"), errors.New("TRYAGAIN x"),
		&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, fmt.Errorf("w: %w", syscall.ECONNRESET), io.EOF,
		redis.ErrClosed, redis.ErrPoolTimeout,
		// G1: go-redis read timeout surfaced without a *net.OpError ("wrRedeem: i/o timeout", "i/o timeout")
		fmt.Errorf("wrRedeem: %w", os.ErrDeadlineExceeded), os.ErrDeadlineExceeded, timeoutNetErr{},
	} {
		require.True(t, isRedisOutage(err), err.Error())
	}
	r := render(fmt.Errorf("wrRedeem: %w", os.ErrDeadlineExceeded), slog.New(slog.DiscardHandler))
	require.Equal(t, 503, r.status)
	require.Equal(t, "WR_RECOVERING", r.code)
	require.Equal(t, 5, *r.retryAfterS)
	require.False(t, isRedisOutage(errors.New("boom")))
	require.False(t, isRedisOutage(errors.New("ERR READONLY later in the text")))

	for _, err := range []error{
		&pgconn.PgError{Code: "57P01"}, &pgconn.PgError{Code: "53300"}, &pgconn.PgError{Code: "08006"},
		fmt.Errorf("q: %w", context.DeadlineExceeded),
	} {
		require.True(t, isPgOutage(err), fmt.Sprintf("%T %v", err, err))
	}
	require.False(t, isPgOutage(&pgconn.PgError{Code: "23505"}))
	require.False(t, isPgOutage(errors.New("boom")))
}

// TestOutageOOM (B1, chaos CH-13): Redis at maxmemory (noeviction) answers OOM to scripts and EXECABORT to
// MULTI pipelines; both are an outage (503 WR_RECOVERING + Retry-After), never 500. go-redis wraps the reply
// as a redis.Error, and the store prefixes the script name ("wrRedeem: OOM …").
func TestOutageOOM(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	for _, err := range []error{
		redisReply("OOM command not allowed when used memory > 'maxmemory'. script: cd66, on @user_script:140."),
		fmt.Errorf("wrRedeem: %w", redisReply("OOM command not allowed when used memory > 'maxmemory'.")),
		redisReply("EXECABORT Transaction discarded because of previous errors."),
		fmt.Errorf("rate limit: %w", redisReply("EXECABORT Transaction discarded because of previous errors.")),
		redisReply("BUSY Redis is busy running a script."),
		redisReply("MISCONF Redis is configured to save RDB snapshots, but it's currently unable to persist"),
		errors.New("OOM command not allowed when used memory > 'maxmemory'."),
	} {
		require.True(t, isRedisOutage(err), err.Error())
		r := render(err, log)
		require.Equal(t, 503, r.status, err.Error())
		require.Equal(t, "WR_RECOVERING", r.code)
		require.Equal(t, 5, *r.retryAfterS)
	}
	// a script bug is still a bug (500), even when a reply word appears later in the text
	require.False(t, isRedisOutage(redisReply("ERR Error running script: OOM later in the text")))
	require.False(t, isRedisOutage(fmt.Errorf("wrJoin: %w", errors.New("OOM is not a reply here"))))
}

// redisReply is an error reply as go-redis returns it (implements redis.Error).
type redisReply string

func (e redisReply) Error() string { return string(e) }
func (redisReply) RedisError()     {}

// timeoutNetErr is a net.Error reporting Timeout() without wrapping os.ErrDeadlineExceeded.
type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }
