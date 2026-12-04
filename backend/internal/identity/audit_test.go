package identity

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/auditlog/auditlogtest"
)

// A sign-in over its limit (429) leaves a limit record and the request's http record. Both say who it was
// about only as a salted hash: the e-mail address itself is in neither.
func TestRateLimitedSignInIsAuditedWithoutTheSubject(t *testing.T) {
	rec := auditlogtest.Capture(t, "identity")
	m := New(Options{Signer: mustSigner(t), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	r := chi.NewRouter()
	r.Use(auditlog.RequestID, auditlog.Middleware(auditlog.HTTPOptions{ClientIP: func(*http.Request) string { return "203.0.113.20" }}))
	r.Post("/v1/auth/password/login", func(w http.ResponseWriter, req *http.Request) {
		auditlog.With(req.Context(), auditlog.KeySubject, "An.Nguyen@Example.com") // as passwordLogin does before the check
		m.fail(w, req, &apiError{Status: http.StatusTooManyRequests, Code: "RATE_LIMITED", Message: "Too many sign-in attempts, try again later.",
			RetryAfter: 30 * time.Second})
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("POST", "/v1/auth/password/login", nil))
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.Equal(t, "30", w.Header().Get("Retry-After"))
	require.Contains(t, w.Body.String(), `"code":"RATE_LIMITED"`)

	lim := rec.Wait(t, "limit", 1)[0]
	h := rec.Wait(t, "http", 1)[0]
	require.Equal(t, "identity.rate_limit", lim["rule"])
	require.Equal(t, "REFUSED", lim["status"])
	require.Equal(t, "RATE_LIMITED", lim["errorCode"])
	require.Equal(t, "203.0.113.20", lim["ip"])
	require.Len(t, lim["subjectHash"], 32)
	require.Equal(t, lim["subjectHash"], h["subjectHash"], "the same person on both records")
	require.Equal(t, lim["requestId"], h["requestId"])
	require.Equal(t, "429", h["status"])
	require.Equal(t, "/v1/auth/password/login", h["route"])
	for _, r := range rec.Raw() {
		require.NotContains(t, string(r.Value), "Nguyen")
		require.NotContains(t, string(r.Value), "nguyen")
		require.NotContains(t, string(r.Value), "example.com")
	}
	// any other failure is not a limit record
	m.fail(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/auth/refresh", nil), errRefreshInvalid)
	require.Len(t, rec.Records(t, "limit"), 1)
}
