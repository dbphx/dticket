//go:build int

package httpapi

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform/auditlog/auditlogtest"
)

// GO-API-131 phase 2: the audit records of queue-http, through the real server: one http record per join /
// me / redeem with the route pattern, the verified customer, the queue, the device and no body; the Turnstile
// outcome and an account over its limit as limit records; the status poll is not recorded; no answer changes.
func TestAuditRecords(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	a := e.makeApp(t, func(d *Deps) {
		d.AccountLimits = AccountLimits{Me: Limit{N: 2, Window: 20 * time.Second}}
	})
	rec := auditlogtest.Capture(t, "queue-http")
	cid, auth := e.token(t)

	j := a.do("POST", "/wr/v1/join", map[string]any{"turnstileToken": "pass"}, authH(auth, "x-device-hash", "dev-audit-1", "x-request-id", "rq-join-1"))
	require.Equal(t, 200, j.code, string(j.body))
	a.do("GET", "/wr/v1/status", nil, nil) // the poll (whatever it answers here: no status snapshot is published in this test)
	require.Equal(t, 200, a.do("GET", "/wr/v1/me", nil, authH(auth)).code)
	require.Equal(t, 200, a.do("GET", "/wr/v1/me", nil, authH(auth)).code)
	over := a.do("GET", "/wr/v1/me", nil, authH(auth, "x-request-id", "rq-me-3"))
	require.Equal(t, 429, over.code)
	require.Equal(t, "RATE_LIMITED", over.errCode(t))
	require.Equal(t, 401, a.do("POST", "/wr/v1/redeem", map[string]any{"ticket": "x"}, nil).code, "no token")

	https := rec.Wait(t, "http", 5)
	require.Len(t, https, 5, "join, three me, one redeem; the status poll is not logged: %v", https)
	join := https[0]
	require.Equal(t, "POST", join["method"])
	require.Equal(t, "/wr/v1/join", join["route"])
	require.Equal(t, "200", join["status"])
	require.Equal(t, cid, join["customerId"])
	require.Equal(t, "main", join["queueId"])
	require.Equal(t, "dev-audit-1", join["deviceHash"])
	require.NotEmpty(t, join["requestId"])
	require.NotEqual(t, "rq-join-1", join["requestId"], "the server's id; the client's is only an attr")
	require.Equal(t, map[string]any{"client_request_id": "rq-join-1"}, join["attrs"])
	require.Equal(t, "queue-http", join["service"])
	require.NotEmpty(t, join["ip"])
	require.NotContains(t, join, "request")
	require.NotContains(t, join, "response")
	refused := https[3]
	require.Equal(t, "GET", refused["method"])
	require.Equal(t, "/wr/v1/me", refused["route"])
	require.Equal(t, "429", refused["status"])
	require.Equal(t, "RATE_LIMITED", refused["errorCode"])
	anon := https[4]
	require.Equal(t, "401", anon["status"])
	require.NotContains(t, anon, "customerId", "no verified token, no customer")
	require.NotEmpty(t, anon["requestId"], "a request id is generated when the client sends none")

	limits := rec.Wait(t, "limit", 2)
	var turnstile, limit map[string]any
	for _, l := range limits {
		switch l["rule"] {
		case "turnstile":
			turnstile = l
		case "wr.account_limit":
			limit = l
		}
	}
	require.NotNil(t, turnstile)
	require.Equal(t, "PASS", turnstile["status"])
	require.Equal(t, map[string]any{"action": "wr-join"}, turnstile["attrs"])
	require.Equal(t, cid, turnstile["customerId"])
	require.NotNil(t, limit)
	require.Equal(t, "REFUSED", limit["status"])
	require.Equal(t, "RATE_LIMITED", limit["errorCode"])
	require.Equal(t, cid, limit["customerId"])
	require.Equal(t, refused["requestId"], limit["requestId"], "the refused request's own id")
	require.NotEqual(t, "rq-me-3", limit["requestId"])
	require.Equal(t, "main", limit["queueId"])
	require.Equal(t, map[string]any{"route": "me", "limit": "2", "windowS": "20", "count": "3"}, limit["attrs"])

	// nothing a client sent or received as a credential is in any record
	token := strings.TrimPrefix(auth, "Bearer ")
	for _, r := range rec.Raw() {
		v := string(r.Value)
		require.NotContains(t, v, token)
		require.NotContains(t, v, `"ticket"`)
		require.NotContains(t, v, "turnstileToken")
	}
}
