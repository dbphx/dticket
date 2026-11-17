package httpapi

import (
	"context"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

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

// ---------- trusted proxy (Fastify trustProxy / proxy-addr) ----------

// trustProxy is Fastify's trustProxy: a hop count, or a list of trusted proxy addresses/CIDRs.
type trustProxy struct {
	hops     int
	prefixes []netip.Prefix // non-nil: CIDR mode
}

// proxy-addr's named ranges.
var namedRanges = map[string][]string{
	"linklocal":   {"169.254.0.0/16", "fe80::/10"},
	"loopback":    {"127.0.0.1/8", "::1/128"},
	"uniquelocal": {"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"},
}

// newTrustProxy: cidrs non-nil wins (TRUST_PROXY_CIDRS); hops nil = 1 (the TS default).
func newTrustProxy(hops *int, cidrs []string) (trustProxy, error) {
	if cidrs == nil {
		h := 1
		if hops != nil {
			h = *hops
		}
		return trustProxy{hops: h}, nil
	}
	tp := trustProxy{prefixes: []netip.Prefix{}}
	for _, c := range cidrs {
		vals := []string{c}
		if named, ok := namedRanges[c]; ok {
			vals = named
		}
		for _, v := range vals {
			if strings.Contains(v, "/") {
				p, err := netip.ParsePrefix(v)
				if err != nil {
					return trustProxy{}, fmt.Errorf("invalid trusted proxy %q: %w", c, err)
				}
				tp.prefixes = append(tp.prefixes, p.Masked())
				continue
			}
			a, err := netip.ParseAddr(v)
			if err != nil {
				return trustProxy{}, fmt.Errorf("invalid trusted proxy %q: %w", c, err)
			}
			tp.prefixes = append(tp.prefixes, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	return tp, nil
}

func (tp trustProxy) trusted(addr string, hop int) bool {
	if tp.prefixes == nil {
		return hop < tp.hops
	}
	a, err := netip.ParseAddr(addr)
	if err != nil {
		return false
	}
	for _, p := range tp.prefixes {
		if p.Contains(a) || (a.Is4In6() && p.Addr().Is4() && p.Contains(a.Unmap())) {
			return true
		}
	}
	return false
}

func socketAddr(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// requestIP is Fastify's req.ip: proxy-addr over [socket, ...X-Forwarded-For reversed], walking back while
// the address is trusted. A client can only prepend entries, which are never reached past an untrusted hop.
func requestIP(r *http.Request, tp trustProxy) string {
	addrs := []string{socketAddr(r)}
	var xff []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				xff = append(xff, p)
			}
		}
	}
	for i := len(xff) - 1; i >= 0; i-- {
		addrs = append(addrs, xff[i])
	}
	for i := 0; i < len(addrs)-1; i++ {
		if !tp.trusted(addrs[i], i) {
			addrs = addrs[:i+1]
			break
		}
	}
	return addrs[len(addrs)-1]
}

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
