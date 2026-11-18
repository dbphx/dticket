// Package proxyaddr is Fastify's trustProxy / proxy-addr: the client address of a request behind trusted
// proxies (X-Forwarded-For walked back from the socket while the hop is trusted). Shared by the queue
// (internal/wr/httpapi) and the api (identity per-IP limits).
package proxyaddr

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// TrustProxy is Fastify's trustProxy: a hop count, or a list of trusted proxy addresses/CIDRs.
type TrustProxy struct {
	hops     int
	prefixes []netip.Prefix // non-nil: CIDR mode
}

// proxy-addr's named ranges.
var namedRanges = map[string][]string{
	"linklocal":   {"169.254.0.0/16", "fe80::/10"},
	"loopback":    {"127.0.0.1/8", "::1/128"},
	"uniquelocal": {"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"},
}

// New: cidrs non-nil wins (TRUST_PROXY_CIDRS); hops nil = 1 (the TS default).
func New(hops *int, cidrs []string) (TrustProxy, error) {
	if cidrs == nil {
		h := 1
		if hops != nil {
			h = *hops
		}
		return TrustProxy{hops: h}, nil
	}
	tp := TrustProxy{prefixes: []netip.Prefix{}}
	for _, c := range cidrs {
		vals := []string{c}
		if named, ok := namedRanges[c]; ok {
			vals = named
		}
		for _, v := range vals {
			if strings.Contains(v, "/") {
				p, err := netip.ParsePrefix(v)
				if err != nil {
					return TrustProxy{}, fmt.Errorf("invalid trusted proxy %q: %w", c, err)
				}
				tp.prefixes = append(tp.prefixes, p.Masked())
				continue
			}
			a, err := netip.ParseAddr(v)
			if err != nil {
				return TrustProxy{}, fmt.Errorf("invalid trusted proxy %q: %w", c, err)
			}
			tp.prefixes = append(tp.prefixes, netip.PrefixFrom(a, a.BitLen()))
		}
	}
	return tp, nil
}

func (tp TrustProxy) trusted(addr string, hop int) bool {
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

// RequestIP is Fastify's req.ip: proxy-addr over [socket, ...X-Forwarded-For reversed], walking back while
// the address is trusted. A client can only prepend entries, which are never reached past an untrusted hop.
func (tp TrustProxy) RequestIP(r *http.Request) string {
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

// Hops trusts n proxy hops (TRUST_PROXY_HOPS).
func Hops(n int) TrustProxy { return TrustProxy{hops: n} }
