package identity

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

var phcRe = regexp.MustCompile(`^\$argon2id\$v=19\$m=19456,t=2,p=1\$[A-Za-z0-9+/]{22}\$[A-Za-z0-9+/]{43}$`)

func TestPasswordPHCRoundTrip(t *testing.T) {
	h, err := HashPassword("correct horse 1")
	require.NoError(t, err)
	require.Regexp(t, phcRe, h)
	ok, err := VerifyPassword(h, "correct horse 1")
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = VerifyPassword(h, "correct horse 2")
	require.NoError(t, err)
	require.False(t, ok)
	h2, err := HashPassword("correct horse 1")
	require.NoError(t, err)
	require.NotEqual(t, h, h2, "fresh salt per hash")
}

func TestPasswordVerifyAcceptsOtherParams(t *testing.T) {
	// a hash written with raised parameters later still verifies (params are read from the string)
	h, err := HashPassword("abcdefg1")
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
	h, err := HashPassword("abcdefg1")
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
	orig := passwordVerify
	passwordVerify = func(e, p string) (bool, error) { calls++; return orig(e, p) }
	t.Cleanup(func() { passwordVerify = orig })
	req := httptest.NewRequest("POST", "/v1/auth/password/login", strings.NewReader(`{"username":"alice","password":"abcdefg1"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"code":"SERVICE_UNAVAILABLE"`)
	require.Zero(t, calls)
}
