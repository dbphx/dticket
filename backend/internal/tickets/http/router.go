// Package tickethttp is ticketing's public HTTP API (cmd/ticketing, TICKETING_HTTP_ADDR): the buyer's
// "Vé của tôi" (GET /v1/me/tickets, /v1/me/tickets/{id}; spec 03 §2.5, §7). The gateway routes
// ^~ /v1/me/tickets here. Later tasks mount the check-in device and staff routes on the same router.
package tickethttp

import (
	"log/slog"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/api"
)

// NewRouter is ticketing's public router (api.NewServer: /healthz, tracing, request log, JSON 404/405) with
// the buyer routes behind auth. pool is the ticketing pool (search_path ticketing). auth carries no block
// lookup: a blocked customer may still read the tickets they hold.
func NewRouter(pool *pgxpool.Pool, auth *api.BuyerAuth, log *slog.Logger) chi.Router {
	if log == nil {
		log = slog.Default()
	}
	h := api.NewServer(api.Deps{Log: log, Service: "ticketing", Tickets: &me{pool: pool, auth: auth, log: log}})
	return h.(chi.Router) // api.NewServer builds a *chi.Mux
}
