// Command routes prints every service's public HTTP route table (the chi routers the gateway proxies to) as
// JSON, without starting a server or opening a connection: each router is built with zero-value collaborators
// and walked (chi.Walk). Its handlers are never called. tools/gateway/routes.test.mjs checks that each route
// reaches exactly one nginx upstream, the one of its service, on every listener that exposes it.
//
//	go run ./backend/cmd/routes -json
//
// Not listed: each process's internal listener (/healthz, /readyz, /metrics on *_INTERNAL_ADDR: an
// http.ServeMux, never routed by the gateway) and the queue controller (metrics only). Routes are those of a dev process (identity's /dev/* on, queue-http's admin and dev routes on, the
// mock payment page on), so the listing is the widest table the gateway can see.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/catalogadmin"
	"github.com/dticket/backend/internal/commerce/commercehttp"
	"github.com/dticket/backend/internal/eventlog"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/identity"
	notifadmin "github.com/dticket/backend/internal/notification/admin"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/payments"
	"github.com/dticket/backend/internal/risk"
	tickethttp "github.com/dticket/backend/internal/tickets/http"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/httpapi"
)

// Route is one method + chi pattern of a service's public listener. Upstream is the nginx upstream block
// that fronts the service. Backup marks a route the service mounts only as the fallback of another
// service's upstream (commerce's /v1/admin/emails* 503 answer behind the notification upstream).
type Route struct {
	Service  string `json:"service"`
	Upstream string `json:"upstream"`
	Method   string `json:"method"`
	Pattern  string `json:"pattern"`
	Backup   bool   `json:"backup,omitempty"`
}

func main() {
	asJSON := flag.Bool("json", false, "print JSON (default: one route per line)")
	flag.Parse()
	routes, err := All()
	if err != nil {
		fmt.Fprintln(os.Stderr, "[routes]", err)
		os.Exit(1)
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(routes)
		return
	}
	for _, r := range routes {
		fmt.Printf("%-12s %-7s %s\n", r.Service, r.Method, r.Pattern)
	}
}

// All builds every service's router and returns its routes, sorted by service, pattern, method.
func All() ([]Route, error) {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	staff := adapters.MockStaffAuth{}
	auth := api.NewBuyerAuth(api.BuyerAuthOptions{Log: log})

	// identity (cmd/identity): auth, the buyer's profile, the dev routes (IDENTITY_DEV=1)
	id := identity.New(identity.Options{Log: log, Dev: true})
	id.WithAuth(auth.Middleware)
	identityH := api.NewServer(api.Deps{Log: log, Service: "identity", Identity: id})

	// catalog (cmd/catalog): the public catalog and the backoffice catalog API
	catalogH := api.NewServer(api.Deps{Log: log, Service: "catalog",
		Admin: catalogadmin.New(catalogadmin.NewRepo(nil), staff, log), Catalog: catalog.New(catalog.NewRepo(nil), log)})

	// commerce (internal/commerce/app, NOTIFICATION_MODE=service, IDENTITY_MODE=remote: the defaults)
	paySvc := payments.NewService(nil, log, payments.NewMock("routes", "http://localhost"))
	commerceH := api.NewServer(api.Deps{Log: log, Service: "commerce",
		Orders:       orders.New(orders.NewService(nil, log), auth, new(guard.Guard)),
		Payments:     payments.New(paySvc, auth),
		Notification: notifadmin.NewUnavailable(staff, log),
		Commerce:     commercehttp.New(nil, staff, log).WithRisk(new(risk.Service))})

	// notification (cmd/notification): the backoffice e-mail API
	notificationH := api.NewServer(api.Deps{Log: log, Service: "notification",
		Notification: notifadmin.New(nil, staff, nil, log)})

	// eventlog (cmd/eventlog): the backoffice trace route
	eventlogH := api.NewServer(api.Deps{Log: log, Service: "eventlog", Trace: eventlog.NewModule(nil, staff, log)})

	// ticketing (cmd/ticketing): the buyer's tickets, the check-in devices and the check-in backoffice API
	ticketingH := tickethttp.NewRouter(nil, auth, staff, log)

	var out []Route
	for _, s := range []struct {
		service, upstream string
		h                 http.Handler
	}{
		{"identity", "identity", identityH},
		{"catalog", "catalog", catalogH},
		{"commerce", "commerce", commerceH},
		{"eventlog", "eventlog", eventlogH},
		{"notification", "notification", notificationH},
		{"ticketing", "ticketing", ticketingH},
		{"queue-http", "queue_http", httpapi.RouteTable()},
	} {
		rt, ok := s.h.(chi.Routes)
		if !ok {
			return nil, fmt.Errorf("%s: router is %T, not chi", s.service, s.h)
		}
		err := chi.Walk(rt, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			pattern = strings.ReplaceAll(pattern, "/*/", "/") // chi.Walk spells a mounted sub-router's root /*/
			out = append(out, Route{Service: s.service, Upstream: s.upstream, Method: method, Pattern: pattern,
				Backup: s.service == "commerce" && strings.HasPrefix(pattern, "/v1/admin/emails")})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", s.service, err)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Service != b.Service {
			return a.Service < b.Service
		}
		if a.Pattern != b.Pattern {
			return a.Pattern < b.Pattern
		}
		return a.Method < b.Method
	})
	return out, nil
}
