package identity

import (
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/dticket/backend/internal/api"
)

// sameSiteJSON guards the cookie-bearing auth POSTs against login CSRF (I3). A cross-site page can
// auto-submit a form (enctype=text/plain) whose body parses as JSON; as a top-level navigation the browser
// would store the dt_rt it gets back, signing the victim into the attacker's account. So:
//   - Sec-Fetch-Site: cross-site → 403;
//   - an Origin that is "null", unparsable, or of another host than the request's → 403 (ports are
//     ignored: nginx forwards Host without the published port, and a site does not include the port);
//   - a Content-Type other than application/json → 415. A cross-site fetch with that type needs a CORS
//     preflight, which the api never grants.
func sameSiteJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if crossSite(r) {
			api.RenderError(w, http.StatusForbidden, "CROSS_SITE_REQUEST", "Cross-site request refused.", nil)
			return
		}
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
			api.RenderError(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "Content-Type must be application/json.", nil)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func crossSite(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		return true
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return true // "null" (sandboxed / opaque origin) or garbage
	}
	return !strings.EqualFold(u.Hostname(), hostOnly(r.Host))
}

func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(hostport, "["), "]")
}
