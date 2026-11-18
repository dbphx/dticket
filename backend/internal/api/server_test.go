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

type panicky struct{}

func (panicky) Mount(r chi.Router) {
	r.Get("/v1/panic", func(http.ResponseWriter, *http.Request) { panic("kaboom") })
}

// T1-M1: a panic answers the JSON error contract (500 INTERNAL) and is logged through slog.
func TestServerPanicIsJSON500(t *testing.T) {
	var buf bytes.Buffer
	h := NewServer(Deps{Log: slog.New(slog.NewJSONHandler(&buf, nil)), Orders: panicky{}})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/panic", nil))
	require.Equal(t, 500, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	var body struct {
		Error struct {
			Code, Message string
			Details       map[string]any
		}
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	require.Equal(t, "INTERNAL", body.Error.Code)
	require.NotNil(t, body.Error.Details)
	require.Contains(t, buf.String(), `"msg":"panic"`)
	require.Contains(t, buf.String(), "kaboom")
	require.Contains(t, buf.String(), `"status":500`, "the request log sees the 500")
}

type latePanic struct{}

func (latePanic) Mount(r chi.Router) {
	r.Get("/v1/late", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("partial"))
		panic("after write")
	})
}

// A panic after the response has started is only logged: nothing more is written.
func TestServerPanicAfterWriteLogsOnly(t *testing.T) {
	var buf bytes.Buffer
	h := NewServer(Deps{Log: slog.New(slog.NewJSONHandler(&buf, nil)), Orders: latePanic{}})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/late", nil))
	require.Equal(t, http.StatusAccepted, rec.Code)
	require.Equal(t, "partial", rec.Body.String())
	require.Contains(t, buf.String(), `"msg":"panic"`)
	require.Contains(t, buf.String(), "after write")
}
