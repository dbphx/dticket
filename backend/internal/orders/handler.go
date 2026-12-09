// Package orders is the buyer's order flow (spec 02 §3, 07 §3.1, §3.4, §6): create an order with its hold
// (POST /v1/me/orders, the only route behind the AdmissionGuard, spec 06 §7.9), view it, cancel it, and
// expire it when its hold runs out (job hold.expire + sweeper). Every state change goes through Transition.
package orders

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/idempotency"
	"github.com/dticket/backend/internal/ratelimit"
	"github.com/dticket/backend/internal/wr/apihealth"
)

// PaymentQuerier asks the gateway for the result of an order's PENDING attempts and applies it (step (1) of
// OnHoldExpiring, 07 §6). Injected by payments; nil skips the step.
type PaymentQuerier interface {
	QueryPending(ctx context.Context, orderID string) error
}

// Service owns the order transactions. It is used by the HTTP module (request pool) and by the job runner
// (worker pool): build one per pool.
type Service struct {
	pool *pgxpool.Pool
	idem *idempotency.Store
	log  *slog.Logger
	// Payments is step (1) of OnHoldExpiring (nil = skipped). Set before serving.
	Payments PaymentQuerier
	// Fees prices new orders (zero: no fee until payment_method_config / event fee policy exist).
	Fees FeeConfig
	// Sale is SALE_STATE_SOURCE: the rows the hold, cancel and expiry transactions lock and the show / order
	// reads use (zero value: commerce's sale projection). Set before serving.
	Sale catalog.SaleSource
	// cancelFails counts consecutive failures of the orders.cancel_show job per show / order (key → *atomic.Int64).
	cancelFails sync.Map
}

func NewService(pool *pgxpool.Pool, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	st := idempotency.NewStore(pool)
	st.Log = log
	return &Service{pool: pool, idem: st, log: log}
}

// Module mounts the order routes (api.Module).
type Module struct {
	svc    *Service
	auth   *api.BuyerAuth
	guard  *guard.Guard
	health *apihealth.Recorder
	ab     AntiBot
	// customers answers the authoritative customer check (WithCustomerSource; default: the projection without
	// identity's fallback)
	customers CustomerSource
}

var _ api.Module = (*Module)(nil)

// New panics on a nil collaborator: in particular the create route must never be mounted without its
// guard (fail closed; tests use a guard in state OFF).
func New(svc *Service, auth *api.BuyerAuth, g *guard.Guard) *Module {
	if svc == nil || auth == nil || g == nil {
		panic("orders.New: service, buyer auth and guard are required")
	}
	return &Module{svc: svc, auth: auth, guard: g, ab: AntiBot{Turnstile: TurnstileOff, ClientIP: socketIP},
		customers: &ProjectionSource{Pool: svc.pool}}
}

// WithCustomerSource sets where the create route reads its buyer (commerce: a ProjectionSource with identity's
// ProfileService as its fallback). nil panics: the check is never skipped.
func (m *Module) WithCustomerSource(src CustomerSource) *Module {
	if src == nil {
		panic("orders.WithCustomerSource: nil source")
	}
	m.customers = src
	return m
}

// WithHealth records the create route's outcomes and latency for the brake (spec 06 §6.4, apihealth).
// It wraps the handler behind the guard: the guard's own refusals (valve 2, the waiting room's back
// pressure) are not checkout failures.
func (m *Module) WithHealth(rec *apihealth.Recorder) *Module {
	m.health = rec
	return m
}

// Mount: 07 §3.1 order. Create: BuyerAuth → rate limit (10/min per customer) → phone_verified claim (no DB
// read: an unverified buyer is refused before the guard and spends no hold budget) → idempotency lookup (a
// replay is answered before the guard and costs no hold budget, and needs no new Turnstile token: the
// request hash ignores turnstileToken) → Turnstile (07 §8.1: a failed check spends no hold budget) → risk
// score gate (one indexed read) → guard → phone_verified in the customer row (authoritative) → idempotency
// Begin → handler. Cancel: BuyerAuth → lookup → Begin → handler. GET: BuyerAuth → rate limit (2/s; the list, list.go: 1/s burst 5).
func (m *Module) Mount(r chi.Router) {
	customerID := func(r *http.Request) string { return api.CustomerID(r.Context()) }
	scope := func(r *http.Request) string {
		if cid := api.CustomerID(r.Context()); cid != "" {
			return "customer:" + cid
		}
		return ""
	}
	lookup := idempotency.LookupMiddleware(m.svc.idem, scope)
	createLookup := idempotency.LookupMiddlewareIgnoring(m.svc.idem, scope, "turnstileToken")
	begin := idempotency.BeginMiddleware(m.svc.idem)

	create := m.phoneVerified(begin(http.HandlerFunc(m.create)))
	if m.health != nil {
		// per queue: the order of an admission counts in the admission's queue, so one event's failing
		// checkout brakes that event only (GO-API-124 F1)
		create = m.health.MiddlewareFor(create, func(r *http.Request) string { return guard.AdmissionQid(r.Context()) })
	}
	r.With(m.auth.Middleware, m.rateLimit(ratelimit.OrderCreate), phoneClaim, createLookup, m.turnstile, m.riskGate,
		guard.Middleware(m.guard, customerID)).
		Method(http.MethodPost, "/v1/me/orders", create)
	r.With(m.auth.Middleware, m.rateLimit(ratelimit.OrderList)).Get("/v1/me/orders", m.list)
	r.With(m.auth.Middleware, m.rateLimit(ratelimit.OrderGet)).Get("/v1/me/orders/{id}", m.get)
	r.With(m.auth.Middleware, lookup, begin).Post("/v1/me/orders/{id}/cancel", m.cancel)
}

type buyerKey struct{}

func phoneNotVerified(w http.ResponseWriter) {
	api.RenderError(w, http.StatusForbidden, "PHONE_NOT_VERIFIED", "A verified phone number is required to order.", nil)
}

// phoneClaim is the cheap pre-guard check: the access token's phone_verified claim must be true.
func phoneClaim(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !api.PhoneVerifiedClaim(r.Context()) {
			phoneNotVerified(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// phoneVerified answers 403 PHONE_NOT_VERIFIED unless the customer's phone is verified (02 §3.1 D11: no
// guest checkout); it keeps the buyer snapshot for the handler. The customer comes from m.customers (the
// commerce projection, or identity on its miss / stale fallback); an unknown answer is 503, never a guess.
func (m *Module) phoneVerified(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, st, err := m.customers.Get(r.Context(), api.CustomerID(r.Context()), api.CustomerVersionClaim(r.Context()))
		if err != nil {
			m.svc.log.Warn("orders: customer lookup failed", "err", err.Error())
			w.Header().Set("Retry-After", "1")
			api.RenderError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Temporarily unavailable, try again shortly.", nil)
			return
		}
		status, verified := st.Status, st.PhoneVerified
		// a block the source already shows is refused here as well. It is not the guard of a block within
		// relay lag: commerce.customer_proj learns a block only from identity.customer.state (< 1 s), and a
		// token minted before the block carries the old cv, so it forces no fallback. That window is held in
		// front of this read by BuyerAuth's blocklist: the Redis marker identity sets with the block (1 s
		// decision cache) and the locked set refreshed every 2 s, which keeps holding without the marker.
		if status == "locked" {
			api.RenderError(w, http.StatusForbidden, "ACCOUNT_BLOCKED", "This account is blocked.", nil)
			return
		}
		if status != "active" || !verified {
			phoneNotVerified(w)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), buyerKey{}, b)))
	})
}

func (m *Module) get(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := uuid.Parse(id); err != nil {
		notFound(w)
		return
	}
	v, err := LoadView(r.Context(), m.svc.pool, id, api.CustomerID(r.Context()))
	if errors.Is(err, ErrNotFound) {
		notFound(w)
		return
	}
	if err != nil {
		m.svc.renderErr(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func notFound(w http.ResponseWriter) {
	api.RenderError(w, http.StatusNotFound, "ORDER_NOT_FOUND", "Order not found.", nil)
}

// apiError is a client answer decided inside a transaction (the tx rolls back, then it is rendered; the
// idempotency middleware records the 4xx).
type apiError struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

func (e *apiError) Error() string { return e.Code }

func validation(message string, details map[string]any) *apiError {
	return &apiError{Status: http.StatusBadRequest, Code: "VALIDATION_FAILED", Message: message, Details: details}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeCompleted sends a 2xx whose idempotency record was completed in the business tx.
func writeCompleted(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set(idempotency.CompletedHeader, "1")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// decodeStrict reads one JSON object into v: unknown fields, trailing data or a bad type → VALIDATION_FAILED.
func decodeStrict(r *http.Request, v any) error {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return validation("Could not read the request body.", nil)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return validation("Invalid request body.", map[string]any{"reason": err.Error()})
	}
	if _, err := dec.Token(); err != io.EOF {
		return validation("Invalid request body.", map[string]any{"reason": "trailing data"})
	}
	return nil
}

// sendTimeout bounds the work after the client is gone: a tx that already started is not cut by a client
// disconnect (its commit and the idempotency record go together).
const sendTimeout = 10 * time.Second

func detach(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), sendTimeout)
}
