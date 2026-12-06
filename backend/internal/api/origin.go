package api

import (
	"net/url"
	"strings"
)

// NormalizeOrigin returns s as a web origin "scheme://host[:port]" (scheme and host lower case, the scheme's
// default port dropped, as a browser's Origin header has it) when s is exactly an http(s) origin: no user
// info, path (a lone "/" is accepted), query or fragment. ok is false otherwise ("null", a URL with a path,
// another scheme, …).
func NormalizeOrigin(s string) (origin string, ok bool) {
	s = strings.TrimSpace(s)
	if s == "" || s == "null" {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil || u.Opaque != "" || u.User != nil || u.Hostname() == "" || (u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(s, "#") {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if strings.HasSuffix(u.Host, ":") && port == "" {
		return "", false // "host:" with an empty port
	}
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") { // IPv6 literal
		host = "[" + host + "]"
	}
	if port != "" {
		return scheme + "://" + host + ":" + port, true
	}
	return scheme + "://" + host, true
}
