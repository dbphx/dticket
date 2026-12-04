package main

import (
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform/auditlog"
)

// Every service with a public router is listed, with its upstream, and the routes the gateway table names are
// there (tools/gateway/routes.test.mjs checks them against the nginx configs).
func TestAllListsEveryService(t *testing.T) {
	routes, err := All()
	require.NoError(t, err)
	has := map[string]bool{}
	upstream := map[string]string{}
	for _, r := range routes {
		has[r.Service+" "+r.Method+" "+r.Pattern] = true
		upstream[r.Service] = r.Upstream
	}
	require.Equal(t, map[string]string{"identity": "identity", "catalog": "catalog", "commerce": "commerce",
		"eventlog": "eventlog", "notification": "notification", "queue-http": "queue_http", "ticketing": "ticketing"}, upstream)
	for _, k := range []string{
		"identity POST /dev/token", "identity GET /v1/me", "catalog GET /v1/events", "catalog PUT /v1/admin/venues/{id}/seatmap",
		"commerce POST /v1/me/orders", "commerce GET /v1/shows/{id}/seats", "commerce GET /v1/admin/risk-flags",
		"commerce GET /v1/admin/sales", "commerce GET /v1/admin/sales/summary", "commerce GET /v1/admin/sales/export.csv",
		"commerce GET /v1/payments/{provider}/return", "notification GET /v1/admin/emails", "eventlog GET /v1/admin/trace", "queue-http POST /wr/v1/join",
		"queue-http POST /admin/v1/waiting-room/events/{id}/on", "ticketing GET /v1/me/tickets", "ticketing GET /v1/me/tickets/{id}",
		"ticketing POST /v1/checkin/enroll", "ticketing POST /v1/checkin/heartbeat", "ticketing GET /v1/admin/shows/{showId}/checkin/gates",
		"ticketing POST /v1/admin/shows/{showId}/checkin/devices", "ticketing POST /v1/admin/checkin/devices/{deviceId}/revoke",
	} {
		require.True(t, has[k], k)
	}
}

// The audit log's route policy (auditlog.Logged) against the real route tables of the three services that
// carry the middleware: exactly these routes get an http record. A route added to commerce, identity or
// queue-http must be put on one side here.
func TestAuditLoggedRoutes(t *testing.T) {
	routes, err := All()
	require.NoError(t, err)
	logged := map[string][]string{}
	for _, r := range routes {
		if r.Service != "commerce" && r.Service != "identity" && r.Service != "queue-http" {
			continue
		}
		if auditlog.Logged(r.Method, r.Pattern) {
			logged[r.Service] = append(logged[r.Service], r.Method+" "+r.Pattern)
		}
	}
	for _, v := range logged {
		sort.Strings(v)
	}
	require.Equal(t, map[string][]string{
		"commerce": {
			"GET /v1/payments/mock/pay",
			"GET /v1/payments/{provider}/ipn",
			"GET /v1/payments/{provider}/return",
			"POST /v1/admin/emails/{id}/resend",
			"POST /v1/admin/risk-flags/{id}/action",
			"POST /v1/admin/risk-flags/{id}/dismiss",
			"POST /v1/me/orders",
			"POST /v1/me/orders/{id}/cancel",
			"POST /v1/me/orders/{id}/payments",
			"POST /v1/payments/{provider}/ipn",
		},
		"identity": {
			"PATCH /v1/me",
			"POST /v1/auth/logout",
			"POST /v1/auth/otp/request",
			"POST /v1/auth/otp/verify",
			"POST /v1/auth/password/login",
			"POST /v1/auth/refresh",
			"PUT /v1/me/account",
			"PUT /v1/me/password",
		},
		"queue-http": {
			"DELETE /wr/v1/me",
			"GET /wr/v1/me",
			"PATCH /admin/v1/waiting-room/sessions/{id}",
			"POST /admin/v1/waiting-room/customers/{cid}/block",
			"POST /admin/v1/waiting-room/customers/{cid}/unblock",
			"POST /admin/v1/waiting-room/events/{id}/off",
			"POST /admin/v1/waiting-room/events/{id}/on",
			"POST /admin/v1/waiting-room/sessions",
			"POST /admin/v1/waiting-room/sessions/{id}/actions/{action}",
			"POST /admin/v1/waiting-room/sessions/{id}/flags/{flagId}/dismiss",
			"POST /admin/v1/waiting-room/sessions/{id}/revoke",
			"POST /wr/v1/join",
			"POST /wr/v1/redeem",
			"POST /wr/v1/release",
		},
	}, logged)
	// deliberately not logged: the polled and read-only routes
	for _, r := range []string{"GET /healthz", "GET /wr/v1/status", "GET /wr/v1/.well-known/jwks.json", "GET /v1/shows/{id}/seats",
		"GET /v1/me/orders/{id}", "GET /v1/me", "GET /v1/admin/sales", "POST /dev/token", "POST /internal/redis-events"} {
		m, p, _ := strings.Cut(r, " ")
		require.False(t, auditlog.Logged(m, p), r)
	}
}
