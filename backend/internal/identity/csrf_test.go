package identity

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

// I3: login CSRF. A cross-site form (enctype=text/plain) can POST a JSON-looking body to /otp/verify and
// plant the attacker's dt_rt. The auth POSTs take application/json only (a cross-site fetch with it needs
// a CORS preflight the api never grants) and refuse a cross-site Sec-Fetch-Site or a foreign Origin.
func TestAuthPostsRejectCrossSiteAndNonJSON(t *testing.T) {
	// no Pool/Redis: every request below must be refused before the handler touches them
	m := New(Options{Signer: mustSigner(t)})
	r := chi.NewRouter()
	m.Mount(r)

	do := func(path, ct string, h ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "http://dticket.test"+path, strings.NewReader(`{"challengeId":"x","code":"1","x":"="}`))
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		for i := 0; i+1 < len(h); i += 2 {
			req.Header.Set(h[i], h[i+1])
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	for _, p := range []string{"/v1/auth/otp/request", "/v1/auth/otp/verify", "/v1/auth/password/login", "/v1/auth/refresh", "/v1/auth/logout"} {
		require.Equal(t, http.StatusUnsupportedMediaType, do(p, "text/plain").Code, p)
		require.Equal(t, http.StatusUnsupportedMediaType, do(p, "").Code, p+" no content-type")
		require.Equal(t, http.StatusUnsupportedMediaType, do(p, "application/x-www-form-urlencoded").Code, p)
		require.Equal(t, http.StatusUnsupportedMediaType, do(p, "multipart/form-data; boundary=x").Code, p)
		require.Equal(t, http.StatusForbidden, do(p, "application/json", "Sec-Fetch-Site", "cross-site").Code, p)
		require.Equal(t, http.StatusForbidden, do(p, "text/plain", "Sec-Fetch-Site", "cross-site").Code, p)
		require.Equal(t, http.StatusForbidden, do(p, "application/json", "Origin", "https://evil.test").Code, p)
		require.Equal(t, http.StatusForbidden, do(p, "application/json", "Origin", "null").Code, p)
		rec := do(p, "text/plain", "Sec-Fetch-Site", "cross-site")
		require.Contains(t, rec.Body.String(), `"code":"CROSS_SITE_REQUEST"`)
		rec = do(p, "text/plain")
		require.Contains(t, rec.Body.String(), `"code":"UNSUPPORTED_MEDIA_TYPE"`)
	}
}

func TestSameSiteJSONAllows(t *testing.T) {
	h := sameSiteJSON(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(299) }))
	do := func(ct string, hdr ...string) int {
		req := httptest.NewRequest("POST", "http://localhost/v1/auth/refresh", strings.NewReader("{}"))
		req.Host = "localhost" // nginx proxy_set_header Host $host: the port is dropped
		req.Header.Set("Content-Type", ct)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	require.Equal(t, 299, do("application/json"))
	require.Equal(t, 299, do("application/json; charset=utf-8"))
	require.Equal(t, 299, do("Application/JSON"))
	require.Equal(t, 299, do("application/json", "Sec-Fetch-Site", "same-origin", "Origin", "http://localhost:8080"))
	require.Equal(t, 299, do("application/json", "Sec-Fetch-Site", "same-site"))
	require.Equal(t, 299, do("application/json", "Sec-Fetch-Site", "none"))
	require.Equal(t, 403, do("application/json", "Origin", "http://localhost.evil.test"))
	require.Equal(t, 403, do("application/json", "Origin", "not a url"))
}

func mustSigner(t *testing.T) *Signer {
	t.Helper()
	s, err := GenerateSigner("k1", "dticket-identity", "web")
	require.NoError(t, err)
	return s
}
