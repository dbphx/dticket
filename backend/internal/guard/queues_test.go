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
	cases := []struct{ body, want string }{
		{`{"showId":"` + id + `","items":[]}`, strings.ToLower(id)},
		{`{"showId":"nope"}`, ""},
		{`{"showId":`, ""},
		{`{}`, ""},
		{``, ""},
		{`{"showId":"` + id + `","pad":"` + strings.Repeat("x", maxPeekBody) + `"}`, ""}, // oversized
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(c.body))
		require.Equal(t, c.want, peekShowID(r), c.body[:min(len(c.body), 40)])
		rest, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, c.body, string(rest), "the handler reads the body unchanged")
	}
	require.Equal(t, "", peekShowID(httptest.NewRequest(http.MethodPost, "/v1/me/orders", nil)))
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
