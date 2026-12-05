package httpapi

// The waiting room's Turnstile checks (spec 06 §7.2 step 4, §7.3, §8.1; GO-API-132 and its review).
//
// Policy:
//   - a definitive "no" from siteverify (empty / invalid / expired / reused token, wrong action or hostname, stale
//     challenge_ts, any 4xx or non-JSON answer) refuses: 403 BOT_CHECK_FAILED (fail closed);
//   - siteverify refusing our secret (Misconfigured): ERROR log + metric, 503 BOT_CHECK_UNAVAILABLE, never a
//     fail-open and never a 403 for everyone;
//   - siteverify cannot answer (network error, TurnstileTimeout, 5xx, 429, internal-error), or the page could
//     not run the widget and sent TurnstileUnavailableToken: a check that may fail open (a join, or the redeem
//     challenge of a customer whose only reason is TURNSTILE_UNVERIFIED) fails open ONLY while the Cloudflare
//     breaker is open globally (turnstile_breaker.go: probe votes of the replicas); otherwise 503 BOT_CHECK_UNAVAILABLE + Retry-After (siteverify
//     down) or 403 BOT_CHECK_UNAVAILABLE (the sentinel while Cloudflare answers: the buyer's browser blocks it).
//     Strict sessions and score-flagged customers (GO-API-124 F7) never fail open: 503, they retry.
//   - a join let in by a fail-open writes the TURNSTILE_UNVERIFIED marker synchronously before it is answered
//     (503 if that write fails) and its flag row in the background; its redeem is then challenged.
// Every check is one limit record of the audit log (status PASS / FAIL / FAIL_OPEN / UNAVAILABLE / BLOCKED /
// MISCONFIGURED) and one count in dticket_wr_turnstile_total{outcome="<action>.<outcome>"}.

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

// TurnstileUnavailableToken is what the page sends when it could not get a token at all (script blocked, load
// timeout, widget error). Accepted (as a fail-open) only while the breaker is open; bots can send it too during a
// real outage (rate limits still apply; spec 06 §8.1).
const TurnstileUnavailableToken = "unavailable"

// botCheckRetryAfterS: the Retry-After of a 503 BOT_CHECK_UNAVAILABLE (the checkout's too).
const botCheckRetryAfterS = 2

// turnstileOutcome is the result of one check as the queue acts on it.
type turnstileOutcome int

const (
	turnstilePassed turnstileOutcome = iota
	// turnstileRefused: 403 BOT_CHECK_FAILED.
	turnstileRefused
	// turnstileFailOpen: let through without Turnstile (breaker open), recorded.
	turnstileFailOpen
	// turnstileUnavailable: 503 BOT_CHECK_UNAVAILABLE + Retry-After (the client retries).
	turnstileUnavailable
	// turnstileBlocked: 403 BOT_CHECK_UNAVAILABLE: the sentinel while Cloudflare answers.
	turnstileBlocked
)

// turnstileCounts is dticket_wr_turnstile_total{outcome}:
// "<action>.<pass|fail|fail_open|unavailable|blocked|misconfigured|shed|local_unhealthy>".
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
		"Turnstile checks of the waiting room, per action.outcome (pass, fail, fail_open, unavailable, blocked, misconfigured).", "outcome",
		func(emit func(string, float64)) {
			turnstileCounts.Range(func(k, v any) bool {
				emit(k.(string), float64(v.(*atomic.Int64).Load()))
				return true
			})
		})
	metrics.CounterFunc("dticket_turnstile_misconfigured_total",
		"siteverify answers that refused the secret (invalid-input-secret / missing-input-secret): a misconfiguration.",
		func() float64 { return float64(adapters.TurnstileMisconfiguredTotal.Load()) })
}

// turnstile is the Turnstile check of a join or redeem (action wr-join, wr-redeem, or wr-redeem-flagged for the
// challenge of a flagged or unverified customer, which siteverify checks as wr-redeem). mayFailOpen: this check
// may let the customer through while the breaker is open.
func (s *QueueService) turnstile(ctx context.Context, token, action, ip string, mayFailOpen bool) turnstileOutcome {
	verifyAction := adapters.TurnstileAction(action)
	if action == "wr-redeem-flagged" {
		verifyAction = adapters.TurnstileRedeem
	}
	br := s.flags.Breaker()
	var out turnstileOutcome
	var status, metric string
	switch {
	case token == TurnstileUnavailableToken:
		switch {
		case !br.Open(ctx):
			out, status, metric = turnstileBlocked, "BLOCKED", "blocked"
		case mayFailOpen:
			out, status, metric = turnstileFailOpen, "FAIL_OPEN", "fail_open"
		default:
			out, status, metric = turnstileUnavailable, "UNAVAILABLE", "unavailable"
		}
	case token == "":
		out, status, metric = turnstileRefused, "FAIL", "fail" // nothing to ask Cloudflare
	case br.LocalUnhealthy() && !br.Open(ctx):
		// this replica's probes see siteverify down, the others do not: answer 503 now, never fail open (review N2)
		out, status, metric = turnstileUnavailable, "UNAVAILABLE", "local_unhealthy"
	case !br.tryAcquire():
		// over TurnstileMaxInFlight: shed, not observed (a flood must not look like an outage)
		out, status, metric = turnstileUnavailable, "UNAVAILABLE", "shed"
	default:
		c, cancel := context.WithTimeout(ctx, TurnstileTimeout)
		verdict, answered := siteverify(c, s.d.Adapters.Turnstile, token, verifyAction, ip)
		cancel()
		br.release()
		br.Observe(ctx, answered)
		switch verdict {
		case adapters.TurnstilePass:
			out, status, metric = turnstilePassed, "PASS", "pass"
		case adapters.TurnstileFail:
			out, status, metric = turnstileRefused, "FAIL", "fail"
		case adapters.TurnstileMisconfigured:
			out, status, metric = turnstileUnavailable, "MISCONFIGURED", "misconfigured"
			s.log.Error("turnstile: siteverify refused TURNSTILE_SECRET (invalid-input-secret / missing-input-secret): fix the secret",
				"action", action)
		default: // Unavailable
			if mayFailOpen && br.Open(ctx) {
				out, status, metric = turnstileFailOpen, "FAIL_OPEN", "fail_open"
				s.log.Warn("turnstile: siteverify unavailable, breaker open; failing open", "action", action)
			} else {
				out, status, metric = turnstileUnavailable, "UNAVAILABLE", "unavailable"
			}
		}
	}
	countTurnstile(action, metric)
	if auditlog.Enabled() {
		code := ""
		switch out {
		case turnstileRefused:
			code = string(core.ErrBotCheckFailed)
		case turnstileFailOpen, turnstileUnavailable, turnstileBlocked:
			code = string(core.ErrBotCheckUnavailable)
		}
		auditlog.Limit(ctx, "turnstile", status, code, map[string]string{"action": action})
	}
	return out
}

// botCheckError is the answer of a check that did not pass (nil for passed / fail-open).
func botCheckError(out turnstileOutcome, details map[string]any) error {
	switch out {
	case turnstileRefused:
		if details == nil {
			return wrError(core.ErrBotCheckFailed, nil)
		}
		return wrError(core.ErrBotCheckFailed, details)
	case turnstileUnavailable:
		return wrError(core.ErrBotCheckUnavailable, nil, withRetryAfter(botCheckRetryAfterS))
	case turnstileBlocked:
		return &ApiError{Code: string(core.ErrBotCheckUnavailable), Status: 403,
			Message: "The bot check could not run in your browser: allow challenges.cloudflare.com (or turn off the content blocker for this site) and retry."}
	}
	return nil
}

// siteverify asks for the four-way verdict and whether Cloudflare answered; a verifier without it is read through
// Check / Verify (Unavailable = not answered).
func siteverify(ctx context.Context, v adapters.TurnstileVerifier, token string, action adapters.TurnstileAction, ip string) (adapters.TurnstileVerdict, bool) {
	if c, ok := v.(adapters.TurnstileSiteverifier); ok {
		return c.SiteverifyAnswered(ctx, token, action, ip)
	}
	if c, ok := v.(adapters.TurnstileChecker); ok {
		verdict := c.Check(ctx, token, action, ip)
		return verdict, verdict != adapters.TurnstileUnavailable
	}
	if v.Verify(ctx, token, action, ip) {
		return adapters.TurnstilePass, true
	}
	return adapters.TurnstileFail, true
}
