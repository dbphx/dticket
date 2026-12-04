package httpapi

// The waiting room's Turnstile checks (spec 06 §7.2 step 4, §7.3, §8.1; GO-API-132).
//
// Failure policy:
//   - a definitive "no" from siteverify (empty / invalid / expired / reused token, wrong action or hostname, stale
//     challenge_ts) refuses: 403 BOT_CHECK_FAILED (fail closed);
//   - siteverify cannot answer (network error, timeout after TurnstileTimeout, 5xx, unreadable body,
//     internal-error): spec 06 §8.1 is silent, so the call FAILS OPEN — a Cloudflare outage must not stop a sale.
//     Every fail-open writes a limit record of the audit log (status FAIL_OPEN, code BOT_CHECK_UNAVAILABLE) and
//     counts in dticket_wr_turnstile_total{outcome}. A join let in this way is marked TURNSTILE_UNVERIFIED (a
//     flag of the session) and must pass Turnstile at redeem (403 BOT_CHECK_FAILED {reason: FLAGGED} until it
//     does, like the GO-API-124 F7 challenge). A redeem challenge that cannot be verified fails open too: a long
//     outage must not strand buyers whose number was called.

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/metrics"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
)

// TurnstileTimeout bounds the one siteverify call of a join or redeem (07 §8.1 uses the same 2 s).
const TurnstileTimeout = 2 * time.Second

// turnstileOutcome is the result of one check as the queue acts on it.
type turnstileOutcome int

const (
	turnstilePassed turnstileOutcome = iota
	turnstileRefused
	// turnstileFailOpen: siteverify could not answer; let through, recorded.
	turnstileFailOpen
)

// turnstileCounts is dticket_wr_turnstile_total{outcome}: "<action>.<pass|fail|fail_open>".
var turnstileCounts sync.Map // string → *atomic.Int64

func countTurnstile(action, outcome string) {
	key := action + "." + outcome
	v, ok := turnstileCounts.Load(key)
	if !ok {
		v, _ = turnstileCounts.LoadOrStore(key, new(atomic.Int64))
	}
	v.(*atomic.Int64).Add(1)
}

// TurnstileCount reads one series (tests).
func TurnstileCount(action, outcome string) int64 {
	if v, ok := turnstileCounts.Load(action + "." + outcome); ok {
		return v.(*atomic.Int64).Load()
	}
	return 0
}

func init() {
	metrics.LabeledCounterFunc("dticket_wr_turnstile_total",
		"Turnstile checks of the waiting room, per action.outcome (pass, fail, fail_open: siteverify unreachable, let through).", "outcome",
		func(emit func(string, float64)) {
			turnstileCounts.Range(func(k, v any) bool {
				emit(k.(string), float64(v.(*atomic.Int64).Load()))
				return true
			})
		})
}

// turnstile is the Turnstile check of a join or redeem, with its outcome as a limit record of the audit log
// (PASS / FAIL / FAIL_OPEN; action wr-join, wr-redeem, or wr-redeem-flagged for the challenge of a flagged or
// unverified customer, which siteverify checks as wr-redeem).
func (s *QueueService) turnstile(ctx context.Context, token, action, ip string) turnstileOutcome {
	verifyAction := adapters.TurnstileAction(action)
	if action == "wr-redeem-flagged" {
		verifyAction = adapters.TurnstileRedeem
	}
	var verdict adapters.TurnstileVerdict
	if token == "" {
		verdict = adapters.TurnstileFail // nothing to ask Cloudflare
	} else {
		c, cancel := context.WithTimeout(ctx, TurnstileTimeout)
		verdict = checkTurnstile(c, s.d.Adapters.Turnstile, token, verifyAction, ip)
		cancel()
	}
	out, status, code, metric := turnstilePassed, "PASS", "", "pass"
	switch verdict {
	case adapters.TurnstileFail:
		out, status, code, metric = turnstileRefused, "FAIL", string(core.ErrBotCheckFailed), "fail"
	case adapters.TurnstileUnavailable:
		out, status, code, metric = turnstileFailOpen, "FAIL_OPEN", "BOT_CHECK_UNAVAILABLE", "fail_open"
		s.log.Warn("turnstile: siteverify unavailable; failing open", "action", action)
	}
	countTurnstile(action, metric)
	if auditlog.Enabled() {
		auditlog.Limit(ctx, "turnstile", status, code, map[string]string{"action": action})
	}
	return out
}

// checkTurnstile asks for the three-way verdict; a verifier without Check is read as pass / fail.
func checkTurnstile(ctx context.Context, v adapters.TurnstileVerifier, token string, action adapters.TurnstileAction, ip string) adapters.TurnstileVerdict {
	if c, ok := v.(adapters.TurnstileChecker); ok {
		return c.Check(ctx, token, action, ip)
	}
	if v.Verify(ctx, token, action, ip) {
		return adapters.TurnstilePass
	}
	return adapters.TurnstileFail
}
