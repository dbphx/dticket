// Package tickethttp is ticketing's public HTTP API (cmd/ticketing, TICKETING_HTTP_ADDR): the buyer's
// "Vé của tôi" (GET /v1/me/tickets, /v1/me/tickets/{id}; spec 03 §2.5, §7) and the check-in routes
// (internal/checkin: the gate devices' /v1/checkin/*, the staff's /v1/admin/shows/{id}/checkin/* and
// /v1/admin/checkin/*). The gateway routes ^~ /v1/me/tickets and ^~ /v1/checkin/ here on the buyer edge and
// the check-in admin paths on the backoffice listener.
package tickethttp

import (
	"log/slog"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/checkin"
	"github.com/dticket/backend/internal/wr/adapters"
)

// NewRouter is ticketing's public router (api.NewServer: /healthz, tracing, request log, JSON 404/405) with
// the buyer routes behind auth. pool is the ticketing pool (search_path ticketing). auth carries no block
// lookup: a blocked customer may still read the tickets they hold. staff authenticates the check-in admin
// routes (STAFF_AUTH_MODE).
func NewRouter(pool *pgxpool.Pool, auth *api.BuyerAuth, staff adapters.StaffAuth, log *slog.Logger) chi.Router {
	if log == nil {
		log = slog.Default()
	}
	h := api.NewServer(api.Deps{Log: log, Service: "ticketing",
		Tickets: modules{&me{pool: pool, auth: auth, log: log}, checkin.New(pool, staff, log)}})
	return h.(chi.Router) // api.NewServer builds a *chi.Mux
}

// modules mounts several api.Modules as the one api.Deps.Tickets.
type modules []api.Module

func (ms modules) Mount(r chi.Router) {
	for _, m := range ms {
		m.Mount(r)
	}
}
