// Package orders is the orders API stand-in (spec 02) so the waiting room can be
// exercised end to end. POST /v1/me/orders is the only route behind the AdmissionGuard (spec 06 §7.9
// scope); viewing (and paying / cancelling) an order is never gated.
package orders

import (
	"encoding/json"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/wr/apihealth"
)

// StatusPendingPayment is the status of every order the stub creates.
const StatusPendingPayment = "PENDING_PAYMENT"

// Module mounts the order routes (api.Module).
type Module struct {
	auth   *api.BuyerAuth
	guard  *guard.Guard
	health *apihealth.Recorder
}

var _ api.Module = (*Module)(nil)

func New(auth *api.BuyerAuth, g *guard.Guard) *Module {
	return &Module{auth: auth, guard: g}
}

// WithHealth records the order route's outcomes and latency for the brake (spec 06 §6.4, apihealth).
// It wraps the handler behind the guard: the guard's own refusals (valve 2, the waiting room's back
// pressure) are not checkout failures.
func (m *Module) WithHealth(rec *apihealth.Recorder) *Module {
	m.health = rec
	return m
}

type order struct {
	OrderID string `json:"orderId"`
	Status  string `json:"status"`
}

func (m *Module) Mount(r chi.Router) {
	customerID := func(r *http.Request) string { return api.CustomerID(r.Context()) }
	// §7.9: the only gated route
	create := http.Handler(http.HandlerFunc(m.create))
	if m.health != nil {
		create = m.health.Middleware(create)
	}
	r.With(m.auth.Middleware, guard.Middleware(m.guard, customerID)).Method(http.MethodPost, "/v1/me/orders", create)
	r.With(m.auth.Middleware).Get("/v1/me/orders/{id}", m.get)
}

func (m *Module) create(w http.ResponseWriter, _ *http.Request) {
	id, err := uuid.NewV7()
	if err != nil {
		api.RenderError(w, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
		return
	}
	writeJSON(w, http.StatusCreated, order{OrderID: id.String(), Status: StatusPendingPayment})
}

func (m *Module) get(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, order{OrderID: chi.URLParam(r, "id"), Status: StatusPendingPayment})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
