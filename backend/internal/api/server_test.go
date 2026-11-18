package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
)

type mod struct{}

func (mod) Mount(r chi.Router) {
	r.Get("/v1/boom", func(w http.ResponseWriter, _ *http.Request) {
		RenderError(w, http.StatusConflict, "BOOM", "boom", map[string]any{"x": 1})
	})
}

func TestServerHealthzAndErrors(t *testing.T) {
	var buf bytes.Buffer
	h := NewServer(Deps{Log: slog.New(slog.NewJSONHandler(&buf, nil)), Orders: mod{}})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	require.Equal(t, 200, rec.Code)
	require.Contains(t, buf.String(), `"path":"/healthz"`)

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/boom", nil))
	require.Equal(t, 409, rec.Code)
	var body struct {
		Error struct {
			Code, Message string
			Details       map[string]any
		}
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "BOOM", body.Error.Code)
	require.EqualValues(t, 1, body.Error.Details["x"])

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/nope", nil))
	require.Equal(t, 404, rec.Code)
	require.Contains(t, rec.Body.String(), `"code":"NOT_FOUND"`)
	require.Contains(t, rec.Body.String(), `"details":{}`)
}
