package httpapi

import (
	"context"
	"math"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"github.com/dticket/backend/internal/platform/proxyaddr"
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
func isIP(s string) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a.Zone() == ""
}

// clientIP: CloudFront-Viewer-Address ("ip:port") when trusted, else Fastify's req.ip. nil unless an IP.
func clientIP(r *http.Request, tp trustProxy, trustCloudfrontHeader bool) *string {
	if trustCloudfrontHeader {
		v := strings.TrimSpace(r.Header.Get("CloudFront-Viewer-Address"))
		if i := strings.LastIndex(v, ":"); i > 0 {
			if ip := v[:i]; isIP(ip) {
				return &ip
			}
		}
	}
	ip := requestIP(r, tp)
	if isIP(ip) {
		return &ip
	}
	return nil
}

// latin1 decodes a raw header value the way Node does (one char per byte). Go's net/http passes obs-text
// bytes (0x80–0xFF) through unchanged, so a raw value may be invalid UTF-8; the decoded string never is,
// and PG text columns accept it.
func latin1(raw string) string {
	rs := make([]rune, len(raw))
	for i := 0; i < len(raw); i++ {
		rs[i] = rune(raw[i])
	}
	return string(rs)
}

// jsTrim is String.prototype.trim for latin1 text: ASCII whitespace and NBSP (U+00A0), not U+0085.
func jsTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		switch r {
		case ' ', '\t', '\n', '\v', '\f', '\r', '\u00a0':
			return true
		}
		return false
	})
}

// truncRunes keeps the first n chars (TS slice(0, n); latin1 chars are single UTF-16 units).
func truncRunes(s string, n int) string {
	rs := []rune(s)
	if len(rs) > n {
		return string(rs[:n])
	}
	return s
}

func deviceHash(r *http.Request) *string {
	v := jsTrim(latin1(r.Header.Get("X-Device-Hash")))
	if v == "" {
		return nil
	}
	v = truncRunes(v, 128)
	return &v
}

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
	return Caller{Cid: strings.ToLower(id.CustomerID), Claims: id.Claims, IP: clientIP(r, tp, trustCF), DeviceHash: deviceHash(r)}, nil
}

func ticketCookie(ticket string) string {
	return "dt_wrt=" + ticket + "; Secure; SameSite=Lax; Path=/wr"
}

func admissionCookie(jwt string, maxAgeS float64) string {
	return "dt_wr=" + jwt + "; HttpOnly; Secure; SameSite=Lax; Path=/v1; Max-Age=" +
		strconv.FormatInt(int64(math.Max(0, math.Floor(maxAgeS))), 10)
}
