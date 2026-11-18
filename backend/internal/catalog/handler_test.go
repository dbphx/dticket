package catalog

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

// TestSlugValidation: an invalid slug is 404 EVENT_NOT_FOUND before any query (nil repo would panic).
func TestSlugValidation(t *testing.T) {
	r := chi.NewRouter()
	New(nil, nil).Mount(r)
	for _, slug := range []string{"..%2Fx", "UPPER", "a--b", "-a", "a_b", "a%20b"} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/events/"+slug, nil))
		require.Equal(t, http.StatusNotFound, rec.Code, slug)
		require.Contains(t, rec.Body.String(), `"EVENT_NOT_FOUND"`, slug)
	}
}
