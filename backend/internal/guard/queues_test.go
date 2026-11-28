package guard

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
)

func TestPeekShowID(t *testing.T) {
	const id = "0CD697CE-A6CF-4109-8730-15893C759195"
	padded := `{"showId":"` + id + `",` + strings.Repeat(" ", 17<<10) + `"items":[]}`
	cases := []struct{ body, want string }{
		{`{"showId":"` + id + `","items":[]}`, strings.ToLower(id)},
		{padded, strings.ToLower(id)}, // whitespace padding: the guard sees what the handler parses
		{`{"showId":"nope"}`, ""},
		{`{"showId":`, ""},
		{`{}`, ""},
		{``, ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(c.body))
		got, err := peekShowID(r)
		require.NoError(t, err)
		require.Equal(t, c.want, got, c.body[:min(len(c.body), 40)])
		rest, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, c.body, string(rest), "the handler reads the body unchanged")
	}
	got, err := peekShowID(httptest.NewRequest(http.MethodPost, "/v1/me/orders", nil))
	require.NoError(t, err)
	require.Equal(t, "", got)

	// over the idempotency limit → ErrBodyTooLarge, never "" (a fallback to main)
	huge := `{"showId":"` + id + `",` + strings.Repeat(" ", maxPeekBody) + `"items":[]}`
	_, err = peekShowID(httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(huge)))
	require.ErrorIs(t, err, ErrBodyTooLarge)
	// a MaxBytesReader an outer middleware put on the body counts as too large too
	r := httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(padded))
	r.Body = http.MaxBytesReader(httptest.NewRecorder(), r.Body, 100)
	_, err = peekShowID(r)
	require.ErrorIs(t, err, ErrBodyTooLarge)
}

func TestMiddlewareBodyTooLarge(t *testing.T) {
	g := New(Deps{JwksURL: "http://127.0.0.1:1/jwks"})
	h := Middleware(g, func(*http.Request) string { return "c" })(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("next must not run")
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/me/orders",
		strings.NewReader(`{"showId":"x",`+strings.Repeat(" ", maxPeekBody)+`}`)))
	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	require.JSONEq(t, `{"error":{"code":"PAYLOAD_TOO_LARGE","message":"The request body is too large.","details":{"maxBytes":1048576}}}`,
		rec.Body.String())
}

func TestTTLCache(t *testing.T) {
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }
	c := newTTLCache[string](time.Second, 3, clock)
	var loads atomic.Int32
	fail := false
	load := func(v string) func(context.Context) (string, error) {
		return func(context.Context) (string, error) {
			loads.Add(1)
			if fail {
				return "", errors.New("pg down")
			}
			return v, nil
		}
	}
	ctx := context.Background()
	v, err := c.get(ctx, "a", load("A"))
	require.NoError(t, err)
	require.Equal(t, "A", v)
	v, _ = c.get(ctx, "a", load("A2"))
	require.Equal(t, "A", v, "fresh: cached")
	require.EqualValues(t, 1, loads.Load())

	// a negative result ("") is cached like any other
	v, _ = c.get(ctx, "unknown", load(""))
	require.Equal(t, "", v)
	_, _ = c.get(ctx, "unknown", load("x"))
	require.EqualValues(t, 2, loads.Load())

	// expired + failed load → the stale value; no value at all → the error
	now = now.Add(2 * time.Second)
	fail = true
	v, err = c.get(ctx, "a", load("A3"))
	require.NoError(t, err)
	require.Equal(t, "A", v)
	_, err = c.get(ctx, "never", load("N"))
	require.Error(t, err)
	fail = false

	// a stale value is served only while it is at most maxStale old, then the error (fail closed)
	now = now.Add(maxStale)
	fail = true
	_, err = c.get(ctx, "a", load("A4"))
	require.Error(t, err)
	fail = false

	// a per-value TTL: a negative result is fresh for a shorter time
	n := newTTLCache[string](30*time.Second, 10, clock).withTTL(func(v string) time.Duration {
		if v == "" {
			return time.Second
		}
		return 30 * time.Second
	})
	_, _ = n.get(ctx, "neg", load(""))
	_, _ = n.get(ctx, "pos", load("P"))
	now = now.Add(2 * time.Second)
	before := loads.Load()
	v, _ = n.get(ctx, "neg", load("now known"))
	require.Equal(t, "now known", v, "the negative entry expired after 1 s")
	v, _ = n.get(ctx, "pos", load("P2"))
	require.Equal(t, "P", v, "the positive entry is still fresh")
	require.Equal(t, before+1, loads.Load())

	// bounded: arbitrary keys never grow it past max
	for i := range 50 {
		_, _ = c.get(ctx, string(rune('A'+i)), load("v"))
	}
	require.Equal(t, 3, c.len())
}

func TestAdmissionQid(t *testing.T) {
	base := func() jwt.MapClaims {
		return jwt.MapClaims{"sub": "c", "jti": "j", "ep": float64(1), "exp": float64(9)}
	}
	a, err := admissionOf(base())
	require.NoError(t, err)
	require.Equal(t, "main", a.Qid, "no qid claim: an old main admission")
	c := base()
	c["qid"] = "728ec888-2c70-437d-85be-a616a2fe1104"
	a, err = admissionOf(c)
	require.NoError(t, err)
	require.Equal(t, "728ec888-2c70-437d-85be-a616a2fe1104", a.Qid)
	for _, bad := range []any{"", "MAIN", "728EC888-2C70-437D-85BE-A616A2FE1104", 7} {
		c := base()
		c["qid"] = bad
		_, err = admissionOf(c)
		require.Error(t, err, "%v", bad)
	}
}
