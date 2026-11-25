// Package reqinfo derives who is calling from a request: the client IP (trusted proxies, optionally the
// CloudFront-Viewer-Address header) and the client's X-Device-Hash. The waiting room (wr/httpapi) and the
// checkout (orders, risk) share it, so a device or IP means the same thing in both flag tables.
package reqinfo

import (
	"net/http"
	"net/netip"
	"strings"

	"github.com/dticket/backend/internal/platform/proxyaddr"
)

// MaxDeviceHash is the kept length of X-Device-Hash (characters).
const MaxDeviceHash = 128

// IsIP is node:net isIP (no zone: the PG columns are inet).
func IsIP(s string) bool {
	a, err := netip.ParseAddr(s)
	return err == nil && a.Zone() == ""
}

// ClientIP: CloudFront-Viewer-Address ("ip:port") when trustCloudfrontHeader, else the proxy-addr client
// address (tp). nil unless an IP.
func ClientIP(r *http.Request, tp proxyaddr.TrustProxy, trustCloudfrontHeader bool) *string {
	if trustCloudfrontHeader {
		v := strings.TrimSpace(r.Header.Get("CloudFront-Viewer-Address"))
		if i := strings.LastIndex(v, ":"); i > 0 {
			if ip := v[:i]; IsIP(ip) {
				return &ip
			}
		}
	}
	ip := tp.RequestIP(r)
	if IsIP(ip) {
		return &ip
	}
	return nil
}

// DeviceHash is X-Device-Hash decoded as latin1 (the way Node reads a header), trimmed like JS trim and
// cut to MaxDeviceHash characters; nil when absent or blank. Client supplied: it can be forged, so the
// rules only use it to link accounts that send the same value, never to clear one.
func DeviceHash(r *http.Request) *string {
	v := jsTrim(latin1(r.Header.Get("X-Device-Hash")))
	if v == "" {
		return nil
	}
	v = truncRunes(v, MaxDeviceHash)
	return &v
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
