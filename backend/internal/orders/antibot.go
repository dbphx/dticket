package orders

// Checkout anti-bot (07 §8.1): Turnstile on create, the risk-score gate, per-customer rate limits, and the
// checkout rules evaluated after commit. Everything here is optional (zero AntiBot = none): tests and the
// dev stack run without it; cmd/api wires it from CHECKOUT_TURNSTILE, TURNSTILE_*, RISK_BLOCK_SCORE.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/reqinfo"
	"github.com/dticket/backend/internal/ratelimit"
	"github.com/dticket/backend/internal/risk"
	"github.com/dticket/backend/internal/wr/adapters"
)

// TurnstileMode is CHECKOUT_TURNSTILE.
type TurnstileMode string

const (
	// TurnstileOff: no check (development / test only; api.LoadConfig refuses it elsewhere).
	TurnstileOff TurnstileMode = "off"
	// TurnstileLog: verify, record a failed check as TURNSTILE_LOWSCORE, let the request through (the 05 §2
	// kill switch checkout.turnstile.enforce turned off).
	TurnstileLog TurnstileMode = "log"
	// TurnstileEnforce: a failed check is 403 BOT_CHECK_FAILED (and a flag); siteverify unreachable is
	// 503 BOT_CHECK_UNAVAILABLE with Retry-After: 2.
	TurnstileEnforce TurnstileMode = "enforce"
)

// turnstileTimeout bounds siteverify: past it the verdict is "unavailable".
const turnstileTimeout = 2 * time.Second

// MaxTurnstileToken: Cloudflare tokens are at most 2048 characters.
const MaxTurnstileToken = 2048

// TurnstileUnavailable counts checkouts whose siteverify call could not answer (metric
// checkout_turnstile_unavailable_total; no metrics package yet).
var TurnstileUnavailable atomic.Int64

// AntiBot configures the checkout defences of the order routes.
type AntiBot struct {
	Turnstile TurnstileMode
	// Verifier checks the turnstileToken (required unless Turnstile is off or empty).
	Verifier adapters.TurnstileChecker
	// Risk: the score gate before the guard and the rules after commit (nil: neither).
	Risk *risk.Service
	// Limiter: POST /v1/me/orders 10/min and GET /v1/me/orders/{id} 2/s per customer (nil: none).
	Limiter *ratelimit.Limiter
	// ClientIP: the caller's IP (reqinfo.ClientIP with the api's trusted proxies; nil: the socket address).
	ClientIP func(*http.Request) *string
}

// WithAntiBot enables the checkout defences (07 §8.1).
func (m *Module) WithAntiBot(a AntiBot) *Module {
	if a.Turnstile == "" {
		a.Turnstile = TurnstileOff
	}
	if a.Turnstile != TurnstileOff && a.Verifier == nil {
		panic("orders.WithAntiBot: a Turnstile verifier is required unless CHECKOUT_TURNSTILE=off")
	}
	if a.ClientIP == nil {
		a.ClientIP = socketIP
	}
	m.ab = a
	return m
}

func socketIP(r *http.Request) *string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if reqinfo.IsIP(host) {
		return &host
	}
	return nil
}

// rateLimit is the per-customer limit lim (a pass-through without a limiter).
func (m *Module) rateLimit(lim ratelimit.Limit) func(http.Handler) http.Handler {
	if m.ab.Limiter == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	return m.ab.Limiter.Middleware(lim, func(r *http.Request) string { return api.CustomerID(r.Context()) })
}

// createPeek is what the checks before the guard read from the create body (the handler parses it strictly).
type createPeek struct {
	ShowID         string `json:"showId"`
	TurnstileToken string `json:"turnstileToken"`
}

type peekKey struct{}

// peek reads the create body without consuming it (LookupMiddleware already buffered it); not JSON = zero.
func peek(r *http.Request) (createPeek, *http.Request) {
	if p, ok := r.Context().Value(peekKey{}).(createPeek); ok {
		return p, r
	}
	var p createPeek
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if err == nil {
			_ = json.Unmarshal(raw, &p)
		}
	}
	if len(p.TurnstileToken) > MaxTurnstileToken {
		p.TurnstileToken = ""
	}
	return p, r.WithContext(context.WithValue(r.Context(), peekKey{}, p))
}

func botCheckFailed(w http.ResponseWriter, reason string) {
	api.RenderError(w, http.StatusForbidden, "BOT_CHECK_FAILED", "The bot check failed. Reload the page and try again.",
		map[string]any{"reason": reason})
}

// turnstile is the Turnstile check of POST /v1/me/orders: after the idempotency lookup (a replay needs no
// new token), before the guard (a failed check spends no hold budget).
func (m *Module) turnstile(next http.Handler) http.Handler {
	if m.ab.Turnstile == TurnstileOff {
		return next
	}
	mode := m.ab.Turnstile
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, r := peek(r)
		verdict, reason := adapters.TurnstileFail, "missing"
		if p.TurnstileToken != "" {
			ip := ""
			if a := m.ab.ClientIP(r); a != nil {
				ip = *a
			}
			ctx, cancel := context.WithTimeout(r.Context(), turnstileTimeout)
			verdict, reason = m.ab.Verifier.Check(ctx, p.TurnstileToken, adapters.TurnstileCheckout, ip), "invalid"
			cancel()
		}
		auditTurnstile(r.Context(), verdict, reason, string(mode), p.ShowID)
		switch verdict {
		case adapters.TurnstilePass:
			next.ServeHTTP(w, r)
		case adapters.TurnstileUnavailable:
			TurnstileUnavailable.Add(1)
			m.svc.log.Warn("checkout: Turnstile siteverify unavailable", "mode", string(mode))
			if mode == TurnstileEnforce {
				w.Header().Set("Retry-After", "2")
				api.RenderError(w, http.StatusServiceUnavailable, "BOT_CHECK_UNAVAILABLE",
					"The bot check is unavailable right now, try again shortly.", nil)
				return
			}
			next.ServeHTTP(w, r)
		default:
			if m.ab.Risk != nil {
				if _, err := uuid.Parse(p.ShowID); err == nil {
					m.ab.Risk.TurnstileFailed(r.Context(), api.CustomerID(r.Context()), p.ShowID, reason, string(mode))
				}
			}
			if mode == TurnstileEnforce {
				botCheckFailed(w, "turnstile")
				return
			}
			next.ServeHTTP(w, r)
		}
	})
}

// auditTurnstile emits the Turnstile outcome of a checkout as a limit record (PASS, FAIL, or UNAVAILABLE when
// siteverify could not answer), with the mode that decides whether a failure refuses the order.
func auditTurnstile(ctx context.Context, verdict adapters.TurnstileVerdict, reason, mode, showID string) {
	if !auditlog.Enabled() {
		return
	}
	rec := auditlog.Record{Kind: auditlog.KindLimit, Rule: "turnstile", Status: "FAIL", Attrs: map[string]string{"action": "checkout", "mode": mode}}
	if _, err := uuid.Parse(showID); err == nil {
		rec.ShowID = showID
	}
	switch verdict {
	case adapters.TurnstilePass:
		rec.Status = "PASS"
	case adapters.TurnstileUnavailable:
		rec.Status = "UNAVAILABLE"
	default:
		rec.Attrs["reason"] = reason
		if mode == string(TurnstileEnforce) {
			rec.ErrorCode = "BOT_CHECK_FAILED"
		}
	}
	auditlog.Emit(ctx, rec)
}

// riskGate refuses a new hold when the (customer, show) score reached RISK_BLOCK_SCORE: one indexed read,
// before the guard. A failed read lets the request through (the score is a hint, not a lock).
func (m *Module) riskGate(next http.Handler) http.Handler {
	if m.ab.Risk == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, r := peek(r)
		if _, err := uuid.Parse(p.ShowID); err != nil {
			next.ServeHTTP(w, r) // the handler answers VALIDATION_FAILED
			return
		}
		blocked, score, err := m.ab.Risk.Blocked(r.Context(), api.CustomerID(r.Context()), p.ShowID)
		if err != nil {
			m.svc.log.Warn("checkout: risk score unavailable, request let through", "err", err.Error())
			next.ServeHTTP(w, r)
			return
		}
		if blocked {
			m.svc.log.Warn("checkout: hold refused by risk score", "customerId", api.CustomerID(r.Context()),
				"showId", p.ShowID, "score", score)
			botCheckFailed(w, "risk")
			auditlog.Emit(r.Context(), auditlog.Record{Kind: auditlog.KindLimit, Rule: "risk.block", Status: "REFUSED",
				ErrorCode: "BOT_CHECK_FAILED", ShowID: p.ShowID, Attrs: map[string]string{"score": strconv.Itoa(score)}})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// afterCreate hands a created order to the checkout rules (async; never fails the request).
func (m *Module) afterCreate(r *http.Request, orderID string, in createReq) {
	if m.ab.Risk == nil {
		return
	}
	ci := risk.CheckoutInput{OrderID: orderID, CustomerID: api.CustomerID(r.Context()), ShowID: in.ShowID,
		CreatedAt: time.Now(), IP: m.ab.ClientIP(r), DeviceHash: reqinfo.DeviceHash(r)}
	if iat, ok := guard.AdmissionIssuedAt(r.Context()); ok {
		ci.AdmissionIssuedAt = &iat
	}
	for _, it := range in.Items {
		ci.Items = append(ci.Items, risk.OrderLine{TicketTypeID: it.TicketTypeID, Qty: it.Qty})
	}
	m.ab.Risk.AfterCreate(r.Context(), ci)
}
