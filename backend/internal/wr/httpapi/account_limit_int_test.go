//go:build int

package httpapi

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// GO-API-124 F6 (stress R5): per-account limits on /wr/v1/me, /redeem and /release (join already had 5/min).
// 300 bots spent 56 719 /me and 40 287 early redeems, each a Lua run. Over the limit: 429 RATE_LIMITED with
// Retry-After and details.retryAfterMs (the waiting page waits that long).
func TestAccountLimits(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	a := e.makeApp(t, func(d *Deps) {
		d.AccountLimits = AccountLimits{Me: Limit{N: 3, Window: 20 * time.Second}, Redeem: Limit{N: 4, Window: time.Minute},
			Release: Limit{N: 2, Window: time.Minute}}
	})
	_, auth := e.token(t)
	require.Equal(t, 200, a.join(auth, nil).code)

	limited := func(t *testing.T, r *resp) {
		t.Helper()
		require.Equal(t, 429, r.code, string(r.body))
		require.Equal(t, "RATE_LIMITED", r.errCode(t))
		ra, _ := strconv.Atoi(r.header.Get("Retry-After"))
		require.GreaterOrEqual(t, ra, 1)
		require.Greater(t, r.errDetails(t)["retryAfterMs"].(float64), float64(0))
	}
	t.Run("me", func(t *testing.T) {
		for range 3 {
			require.Equal(t, 200, a.do("GET", "/wr/v1/me", nil, authH(auth)).code)
		}
		limited(t, a.do("GET", "/wr/v1/me", nil, authH(auth)))
	})
	t.Run("redeem", func(t *testing.T) {
		for range 4 {
			r := a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": "x"}, authH(auth))
			require.NotEqual(t, 429, r.code, string(r.body))
		}
		limited(t, a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": "x"}, authH(auth)))
	})
	t.Run("release", func(t *testing.T) {
		for range 2 {
			require.Equal(t, 204, a.do("POST", "/wr/v1/release", map[string]any{}, authH(auth)).code)
		}
		limited(t, a.do("POST", "/wr/v1/release", map[string]any{}, authH(auth)))
	})
	t.Run("another account is not limited", func(t *testing.T) {
		_, other := e.token(t)
		require.Equal(t, 200, a.join(other, nil).code)
		require.Equal(t, 200, a.do("GET", "/wr/v1/me", nil, authH(other)).code)
	})
}

func TestAccountLimitsDefaults(t *testing.T) {
	d := DefaultAccountLimits()
	require.Equal(t, Limit{N: 10, Window: 20 * time.Second}, d.Me, "≥ 2 s between polls on average, bursts for reloads")
	// review round 1, item 6: above the fastest pace the page's own retries can reach (RATE hint ≥ 350 ms:
	// ≤ 172 a minute; CHECKOUT_FULL ≥ 2 s: ≤ 30)
	require.Equal(t, Limit{N: 300, Window: time.Minute}, d.Redeem)
	require.Greater(t, d.Redeem.N, int(time.Minute/(350*time.Millisecond))+1)
	require.Equal(t, Limit{N: 10, Window: time.Minute}, d.Release)
}
