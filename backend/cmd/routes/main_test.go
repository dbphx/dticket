package main

import (
	"testing"

	"github.com/stretchr/testify/require"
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
