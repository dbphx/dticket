package identity

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func devRouter(t *testing.T, dev bool) (http.Handler, *Signer) {
	t.Helper()
	s, err := GenerateSigner("idk-1", "dticket-identity", "web")
	require.NoError(t, err)
	r := chi.NewRouter()
	New(Options{Signer: s, Pepper: "p", Dev: dev}).Mount(r)
	return r, s
}

func serve(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestDevEndpointsOffByDefault(t *testing.T) {
	h, _ := devRouter(t, false)
	for _, c := range [][2]string{{"POST", "/dev/token"}, {"GET", "/dev/otp/last?destination=a@b.co"}, {"GET", "/dev/login?return=http://localhost:8080/waiting"}} {
		rec := serve(h, c[0], c[1], "{}")
		require.Equal(t, 404, rec.Code, c)
	}
	// the JWKS is always there
	require.Equal(t, 200, serve(h, "GET", "/v1/auth/.well-known/jwks.json", "").Code)
}

// Same body / answer as tools/mock-identity POST /dev/token: {accessToken, customerId}; customerId kept
// when a non-empty string, else a fresh uuid v7; phoneVerified (default true), blocked (default false),
// accountCreatedAt (seconds, floored; omitted unless a finite number).
func TestDevTokenCompat(t *testing.T) {
	h, s := devRouter(t, true)

	rec := serve(h, "POST", "/dev/token", "{}")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.ElementsMatch(t, []string{"accessToken", "customerId"}, keys(out))
	id, err := uuid.Parse(out["customerId"].(string))
	require.NoError(t, err)
	require.Equal(t, uuid.Version(7), id.Version())
	c := parseWithJWKS(t, s.JWKS(), out["accessToken"].(string), "dticket-identity", "web")
	require.Equal(t, out["customerId"], c["sub"])
	require.Equal(t, true, c["phone_verified"])
	require.Equal(t, false, c["blocked"])
	_, has := c["account_created_at"]
	require.False(t, has)
	require.NotEmpty(t, c["sid"])
	require.InDelta(t, time.Now().Unix()+900, c["exp"], 2)

	rec = serve(h, "POST", "/dev/token", `{"customerId":"cust-1","phoneVerified":false,"blocked":true,"accountCreatedAt":1700000000.9}`)
	require.Equal(t, 200, rec.Code)
	out = map[string]any{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Equal(t, "cust-1", out["customerId"])
	c = parseWithJWKS(t, s.JWKS(), out["accessToken"].(string), "dticket-identity", "web")
	require.Equal(t, "cust-1", c["sub"])
	require.Equal(t, false, c["phone_verified"])
	require.Equal(t, true, c["blocked"])
	require.EqualValues(t, 1700000000, c["account_created_at"])

	// non-string / empty customerId → a fresh one; no body at all is {}
	for _, b := range []string{`{"customerId":42}`, `{"customerId":""}`, ``} {
		rec = serve(h, "POST", "/dev/token", b)
		require.Equal(t, 200, rec.Code, b)
		out = map[string]any{}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		_, err := uuid.Parse(out["customerId"].(string))
		require.NoError(t, err, b)
	}
	require.Equal(t, 400, serve(h, "POST", "/dev/token", `{nope`).Code)
}

func TestDevLogin(t *testing.T) {
	h, _ := devRouter(t, true)
	rec := serve(h, "GET", "/dev/login?return="+"http://localhost:8080/waiting", "")
	require.Equal(t, 200, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "text/html")
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	require.Contains(t, rec.Body.String(), "Đăng nhập (giả lập)")
	require.NotContains(t, rec.Body.String(), "localhost:8080/waiting", "return is never echoed")
	for _, bad := range []string{"", "http://evil.example/", "javascript:alert(1)", "ftp://localhost/", "http://localhost.evil.example/"} {
		rec = serve(h, "GET", "/dev/login?return="+bad, "")
		require.Equal(t, 400, rec.Code, bad)
	}
	require.Equal(t, 200, serve(h, "GET", "/dev/login?return=https://127.0.0.1:3000/x", "").Code)
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
