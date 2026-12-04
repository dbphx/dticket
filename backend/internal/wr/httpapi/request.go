package httpapi

import (
	"context"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/proxyaddr"
	"github.com/dticket/backend/internal/platform/reqinfo"
	"github.com/dticket/backend/internal/wr/adapters"
)

var uuidRe = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Caller is the authenticated customer of a request.
type Caller struct {
	Cid    string
	Claims map[string]any
	// IP and DeviceHash: nil = unknown (the PG column is inet).
	IP         *string
	DeviceHash *string
}

// ---------- trusted proxy (Fastify trustProxy / proxy-addr): internal/platform/proxyaddr ----------

type trustProxy = proxyaddr.TrustProxy

// newTrustProxy: cidrs non-nil wins (TRUST_PROXY_CIDRS); hops nil = 1 (the TS default).
func newTrustProxy(hops *int, cidrs []string) (trustProxy, error) { return proxyaddr.New(hops, cidrs) }

func requestIP(r *http.Request, tp trustProxy) string { return tp.RequestIP(r) }

// isIP is node:net isIP (no zone: the PG column is inet).
func isIP(s string) bool { return reqinfo.IsIP(s) }

// clientIP: CloudFront-Viewer-Address ("ip:port") when trusted, else Fastify's req.ip. nil unless an IP
// (shared with the checkout: platform/reqinfo).
func clientIP(r *http.Request, tp trustProxy, trustCloudfrontHeader bool) *string {
	return reqinfo.ClientIP(r, tp, trustCloudfrontHeader)
}

// deviceHash is X-Device-Hash, latin1-decoded, trimmed, ≤ 128 chars (platform/reqinfo).
func deviceHash(r *http.Request) *string { return reqinfo.DeviceHash(r) }

// cookie reads one cookie the way request.ts does (no unquoting; several Cookie headers are joined with
// "; " as Node does).
func cookie(r *http.Request, name string) (string, bool) {
	raw := strings.Join(r.Header.Values("Cookie"), "; ")
	if raw == "" {
		return "", false
	}
	for _, part := range strings.Split(raw, ";") {
		i := strings.Index(part, "=")
		if i > 0 && strings.TrimSpace(part[:i]) == name {
			return strings.TrimSpace(part[i+1:]), true
		}
	}
	return "", false
}

// authenticate: every route but /status and jwks needs an identity access token whose sub is a customer id.
func authenticate(ctx context.Context, v adapters.AccessTokenVerifier, r *http.Request, tp trustProxy, trustCF bool) (Caller, error) {
	id, err := v.Verify(ctx, r.Header.Get("Authorization"))
	if err != nil {
		return Caller{}, err
	}
	if !uuidRe.MatchString(id.CustomerID) {
		return Caller{}, &adapters.AuthError{Message: "token subject is not a customer id"}
	}
	cid := strings.ToLower(id.CustomerID)
	auditlog.With(ctx, auditlog.KeyCustomerID, cid) // the verified token's subject (memory only)
	return Caller{Cid: cid, Claims: id.Claims, IP: clientIP(r, tp, trustCF), DeviceHash: deviceHash(r)}, nil
}

func ticketCookie(ticket string) string {
	return "dt_wrt=" + ticket + "; Secure; SameSite=Lax; Path=/wr"
}

func admissionCookie(jwt string, maxAgeS float64) string {
	return "dt_wr=" + jwt + "; HttpOnly; Secure; SameSite=Lax; Path=/v1; Max-Age=" +
		strconv.FormatInt(int64(math.Max(0, math.Floor(maxAgeS))), 10)
}
