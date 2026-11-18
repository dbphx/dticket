package catalog

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"

	"github.com/go-chi/chi/v5"

	"github.com/dticket/backend/internal/api"
)

// slugRe is the event.slug CHECK constraint.
var slugRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// Module mounts the public catalog routes (api.Module).
type Module struct {
	repo *Repo
	log  *slog.Logger
}

var _ api.Module = (*Module)(nil)

func New(repo *Repo, log *slog.Logger) *Module {
	if log == nil {
		log = slog.Default()
	}
	return &Module{repo: repo, log: log}
}

func (m *Module) Mount(r chi.Router) {
	r.Get("/v1/events", m.list)
	r.Get("/v1/events/{slug}", m.get)
}

func (m *Module) list(w http.ResponseWriter, r *http.Request) {
	statuses := []string{"PUBLISHED", "ON_SALE", "SOLD_OUT"}
	if s := r.URL.Query().Get("status"); s != "" {
		if s != "on_sale" {
			api.RenderError(w, http.StatusBadRequest, "BAD_REQUEST", "Unsupported status filter.", map[string]any{"status": s})
			return
		}
		statuses = []string{"ON_SALE"}
	}
	items, err := m.repo.List(r.Context(), statuses)
	if err != nil {
		m.internal(w, err)
		return
	}
	writeJSON(w, map[string]any{"items": items})
}

func (m *Module) get(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")
	if !slugRe.MatchString(slug) {
		notFound(w)
		return
	}
	d, err := m.repo.Get(r.Context(), slug)
	if errors.Is(err, ErrNotFound) {
		notFound(w)
		return
	}
	if err != nil {
		m.internal(w, err)
		return
	}
	writeJSON(w, d)
}

func notFound(w http.ResponseWriter) {
	api.RenderError(w, http.StatusNotFound, "EVENT_NOT_FOUND", "Event not found.", nil)
}

func (m *Module) internal(w http.ResponseWriter, err error) {
	m.log.Error("catalog query failed", "err", err.Error())
	api.RenderError(w, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=15")
	_ = json.NewEncoder(w).Encode(v)
}
