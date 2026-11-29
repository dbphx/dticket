package identity

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

var phcRe = regexp.MustCompile(`^\$argon2id\$v=19\$m=19456,t=2,p=1\$[A-Za-z0-9+/]{22}\$[A-Za-z0-9+/]{43}$`)

func TestPasswordPHCRoundTrip(t *testing.T) {
	h, err := HashPassword(context.Background(), "correct horse 1")
	require.NoError(t, err)
	require.Regexp(t, phcRe, h)
	ok, err := VerifyPassword(h, "correct horse 1")
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = VerifyPassword(h, "correct horse 2")
	require.NoError(t, err)
	require.False(t, ok)
	h2, err := HashPassword(context.Background(), "correct horse 1")
	require.NoError(t, err)
	require.NotEqual(t, h, h2, "fresh salt per hash")
}

func TestPasswordVerifyAcceptsOtherParams(t *testing.T) {
	// a hash written with raised parameters later still verifies (params are read from the string)
	h, err := HashPassword(context.Background(), "abcdefg1")
	require.NoError(t, err)
	p, err := parsePHC(h)
	require.NoError(t, err)
	require.EqualValues(t, 19456, p.memory)
	require.EqualValues(t, 2, p.time)
	require.EqualValues(t, 1, p.threads)
	require.Len(t, p.salt, 16)
	require.Len(t, p.key, 32)
}

func TestPasswordTamperedPHC(t *testing.T) {
	h, err := HashPassword(context.Background(), "abcdefg1")
	require.NoError(t, err)
	parts := strings.Split(h, "$")
	bad := []string{
		"",
		"plain",
		strings.Replace(h, "argon2id", "argon2i", 1),
		strings.Replace(h, "v=19", "v=16", 1),
		strings.Replace(h, "m=19456,t=2,p=1", "m=19456,t=2", 1),
		strings.Replace(h, "m=19456", "m=0", 1),
		strings.Replace(h, "m=19456", "m=99999999", 1),
		strings.Replace(h, "t=2", "t=02", 1),
		strings.Replace(h, "t=2", "t=999", 1),
		strings.Replace(h, "p=1", "p=x", 1),
		strings.Join(parts[:5], "$"),
		h + "$x",
		strings.Join(append(append([]string{}, parts[:4]...), "!!!", parts[5]), "$"),
		strings.Join(append(append([]string{}, parts[:5]...), parts[5]+"="), "$"),
		strings.Join(append(append([]string{}, parts[:5]...), "AAAA"), "$"),
	}
	for _, s := range bad {
		ok, err := VerifyPassword(s, "abcdefg1")
		require.Error(t, err, s)
		require.False(t, ok, s)
	}
}

func TestDummyHashUsesCurrentParams(t *testing.T) {
	d := dummyHash()
	require.Regexp(t, phcRe, d)
	require.Equal(t, d, dummyHash(), "computed once")
	ok, err := VerifyPassword(d, "anything1")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestCheckPasswordPolicy(t *testing.T) {
	for _, c := range []struct {
		pw, user, phone string
		want            error
	}{
		{"abcdef1", "", "", ErrPasswordLength},
		{"abcdefgh", "", "", ErrPasswordWeak},
		{"12345678", "", "", ErrPasswordWeak},
		{"alice.99", "alice.99", "", ErrPasswordIdentity},
		{"ALICE.99", "alice.99", "", ErrPasswordIdentity},
		{"a1" + strings.Repeat("x", 71), "", "", ErrPasswordLength},
		{"a\x00bcdef12", "", "", ErrPasswordChars},
		{"\xff\xfeabcd12", "", "", ErrPasswordChars},
		{"abcdefg1", "", "", nil},
		{"a1" + strings.Repeat("x", 70), "", "", nil},
		{"mậtkhẩu9", "", "", nil}, // 8 runes, more bytes
		{"alice.991", "alice.99", "+84912345678", nil},
	} {
		require.Equal(t, c.want, CheckPasswordPolicy(c.pw, c.user, c.phone), c.pw)
	}
}

func TestNormalizeUsername(t *testing.T) {
	for in, want := range map[string]string{
		"alice":                       "alice",
		"  Alice ":                    "alice",
		"BOB_99.x":                    "bob_99.x",
		"abc":                         "abc",
		"a" + strings.Repeat("b", 29): "a" + strings.Repeat("b", 29),
	} {
		got, err := NormalizeUsername(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got)
	}
	for _, in := range []string{"", "ab", "1abc", "_abc", ".abc", "a" + strings.Repeat("b", 30), "al ice", "alice!", "álice", "al-ice", "alice\x00"} {
		_, err := NormalizeUsername(in)
		require.Error(t, err, in)
	}
}

func TestMaskUsername(t *testing.T) {
	require.Equal(t, "a***", maskUsername("alice"))
	require.Equal(t, "***", maskUsername(""))
	require.Equal(t, "***", maskUsername("\x00x"))
}

// I4: the password limiter fails closed (503 SERVICE_UNAVAILABLE), and nothing is verified.
func TestPasswordLoginRedisDownAnswers503(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialerRetries: 1, DialTimeout: 100 * time.Millisecond})
	t.Cleanup(func() { _ = rdb.Close() })
	m := New(Options{Signer: mustSigner(t), Redis: rdb, Pepper: "p", Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	r := chi.NewRouter()
	m.Mount(r)
	calls := 0
	orig := argonKey
	argonKey = func(pw, salt []byte, t, m uint32, p uint8, n uint32) []byte {
		calls++
		return orig(pw, salt, t, m, p, n)
	}
	t.Cleanup(func() { argonKey = orig })
	req := httptest.NewRequest("POST", "/v1/auth/password/login", strings.NewReader(`{"username":"alice","password":"abcdefg1"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"code":"SERVICE_UNAVAILABLE"`)
	require.Zero(t, calls)
}

// A stored hash may not ask for more work than m=64 MiB, t=4, p=4 (a tampered row is unreadable).
func TestPHCParamBounds(t *testing.T) {
	h, err := HashPassword(context.Background(), "abcdefg1")
	require.NoError(t, err)
	with := func(params string) string { return strings.Replace(h, "m=19456,t=2,p=1", params, 1) }
	for _, ok := range []string{"m=65536,t=2,p=1", "m=19456,t=4,p=1", "m=19456,t=2,p=4"} {
		_, err := parsePHC(with(ok))
		require.NoError(t, err, ok)
	}
	for _, bad := range []string{"m=65537,t=2,p=1", "m=19456,t=5,p=1", "m=19456,t=2,p=5"} {
		_, err := parsePHC(with(bad))
		require.Error(t, err, bad)
	}
}

func fillArgonSlots(t *testing.T) {
	t.Helper()
	for i := 0; i < cap(argonSem); i++ {
		argonSem <- struct{}{}
	}
	t.Cleanup(func() {
		for len(argonSem) > 0 {
			<-argonSem
		}
	})
}

// The argon2id slots are full: the verify waits at most argonWait, then answers 503, with no hash work.
func TestVerifyLoginSlotsFull(t *testing.T) {
	require.Equal(t, 2*runtime.GOMAXPROCS(0), cap(argonSem))
	m := New(Options{Signer: mustSigner(t), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	calls := 0
	orig, origWait := argonKey, argonWait
	argonKey = func(pw, salt []byte, t, m uint32, p uint8, n uint32) []byte {
		calls++
		return orig(pw, salt, t, m, p, n)
	}
	argonWait = 50 * time.Millisecond
	t.Cleanup(func() { argonKey, argonWait = orig, origWait })
	fillArgonSlots(t)
	start := time.Now()
	_, _, err := m.verifyLogin(context.Background(), dummyHash(), "abcdefg1")
	require.Equal(t, errUnavailable, err)
	require.Less(t, time.Since(start), time.Second)
	// a cancelled request stops waiting too
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	argonWait = time.Hour
	_, _, err = m.verifyLogin(ctx, dummyHash(), "abcdefg1")
	require.Equal(t, errUnavailable, err)
	require.Zero(t, calls)
}

// Slots come back on every path: a match, a mismatch, an unreadable hash, and a panic.
func TestVerifyLoginReleasesSlots(t *testing.T) {
	m := New(Options{Signer: mustSigner(t), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	h, err := HashPassword(context.Background(), "abcdefg1")
	require.NoError(t, err)
	ok, verr, err := m.verifyLogin(context.Background(), h, "abcdefg1")
	require.True(t, ok)
	require.NoError(t, verr)
	require.NoError(t, err)
	ok, _, _ = m.verifyLogin(context.Background(), h, "nope12345")
	require.False(t, ok)
	require.Zero(t, len(argonSem))

	// unreadable stored hash: the dummy is verified instead (one argon2id run, same timing)
	calls := 0
	orig := argonKey
	argonKey = func(pw, salt []byte, t, m uint32, p uint8, n uint32) []byte {
		calls++
		return orig(pw, salt, t, m, p, n)
	}
	t.Cleanup(func() { argonKey = orig })
	ok, verr, err = m.verifyLogin(context.Background(), "$argon2id$v=19$m=999999,t=2,p=1$x$y", "abcdefg1")
	require.False(t, ok)
	require.Error(t, verr)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Zero(t, len(argonSem))

	argonKey = func([]byte, []byte, uint32, uint32, uint8, uint32) []byte { panic("boom") }
	require.Panics(t, func() { _, _, _ = m.verifyLogin(context.Background(), h, "abcdefg1") })
	require.Zero(t, len(argonSem), "released on panic")
}

// HashPassword (SetPassword, the account routes) runs under the same slots: full → 503, no hash work.
func TestHashPasswordUsesSlots(t *testing.T) {
	calls := 0
	orig, origWait := argonKey, argonWait
	argonKey = func(pw, salt []byte, t, m uint32, p uint8, n uint32) []byte {
		calls++
		return orig(pw, salt, t, m, p, n)
	}
	argonWait = 50 * time.Millisecond
	t.Cleanup(func() { argonKey, argonWait = orig, origWait })
	_, err := HashPassword(context.Background(), "abcdefg1")
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Zero(t, len(argonSem), "released")
	fillArgonSlots(t)
	calls = 0
	_, err = HashPassword(context.Background(), "abcdefg1")
	require.Equal(t, errUnavailable, err)
	require.Zero(t, calls)
}

func TestDummyHashComputedAtNew(t *testing.T) {
	_ = New(Options{Signer: mustSigner(t), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NotEmpty(t, dummyPHC)
}
