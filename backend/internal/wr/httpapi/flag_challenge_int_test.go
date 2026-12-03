//go:build int

package httpapi

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// GO-API-124 F7 (stress R5/R3): flags used to be report-only, so 300 bots on one device took 94 of 100
// checkout places. Policy: a flagged customer is not blocked; once its flag score in the session reaches
// FlagChallengeScore (default 50: DEVICE_FANOUT alone, or IP_FANOUT with another signal) it must pass a
// Turnstile challenge at redeem. A bot that cannot solve it (dev: any token but "pass") is never admitted.
func TestFlaggedRedeemChallenge(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	a := e.makeApp(t, func(d *Deps) { d.FlagChallengeScore = 50 })
	type acct struct {
		auth   string
		ticket any
		seq    int64
	}
	var accts []acct
	for range 4 {
		_, auth := e.token(t)
		j := a.join(auth, nil, "x-device-hash", "bot-dev").json(t)
		accts = append(accts, acct{auth, j["ticket"], int64(j["seq"].(float64))})
		a.srv.Flags().Settle()
	}
	e.setServing(t, accts[3].seq)
	e.addPassed(t, 0, accts[3].seq)
	redeem := func(x acct, token string) *resp {
		return a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": x.ticket, "turnstileToken": token}, authH(x.auth, "x-device-hash", "bot-dev"))
	}

	// the 4th account of the device is flagged DEVICE_FANOUT (50): challenged, and a failed challenge admits nobody
	r := redeem(accts[3], "fail")
	require.Equal(t, 403, r.code, string(r.body))
	require.Equal(t, "BOT_CHECK_FAILED", r.errCode(t))
	require.Equal(t, "FLAGGED", r.errDetails(t)["reason"])
	r = redeem(accts[3], "")
	require.Equal(t, 403, r.code, string(r.body))
	require.EqualValues(t, 0, e.rdb.ZCard(bg, e.k.Active).Val(), "no admission for a failed challenge")
	// solved: admitted
	require.Equal(t, 200, redeem(accts[3], "pass").code)

	// the first account (no flag) is not challenged
	r = redeem(accts[0], "fail")
	require.Equal(t, 200, r.code, string(r.body))
}

// Review round 1, item 1: without a configured score the challenge is off (the page cannot solve it yet).
func TestFlagChallengeOffByDefault(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	a := e.makeApp(t, nil)
	var auth string
	var j map[string]any
	for range 4 {
		_, auth = e.token(t)
		j = a.join(auth, nil, "x-device-hash", "bot-dev").json(t)
		a.srv.Flags().Settle()
	}
	seq := int64(j["seq"].(float64))
	e.setServing(t, seq)
	e.addPassed(t, 0, seq)
	r := a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": j["ticket"], "turnstileToken": "fail"}, authH(auth, "x-device-hash", "bot-dev"))
	require.Equal(t, 200, r.code, string(r.body))
}
