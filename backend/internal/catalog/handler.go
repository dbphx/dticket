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
	r.Get("/v1/shows/{id}/seats", m.seats)
}

var uuidRe = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// seats is the public seat map of a show: geometry and seat state together, cached 2 s at the edge (the hold
// itself decides; a seat just taken answers SEAT_UNAVAILABLE and the client reloads, 01 §2.5).
func (m *Module) seats(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !uuidRe.MatchString(id) {
		showNotFound(w)
		return
	}
	v, err := m.repo.ShowSeats(r.Context(), id)
	if errors.Is(err, ErrShowNotFound) {
		showNotFound(w)
		return
	}
	if err != nil {
		m.internal(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=2")
	_ = json.NewEncoder(w).Encode(v)
}

func showNotFound(w http.ResponseWriter) {
	api.RenderError(w, http.StatusNotFound, "SHOW_NOT_FOUND", "Show not found.", nil)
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
	writeJSON(w, map[string]any{"items": items}, listCache)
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
	var moved *MovedError
	if errors.As(err, &moved) {
		// 01 §1.5: an old slug (renamed after publishing) answers 301 to the current one; the edge may cache it
		w.Header().Set("Location", "/v1/events/"+moved.Slug)
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusMovedPermanently)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "EVENT_MOVED", "slug": moved.Slug})
		return
	}
	if err != nil {
		m.internal(w, err)
		return
	}
	writeJSON(w, d, detailCache)
}

func notFound(w http.ResponseWriter) {
	api.RenderError(w, http.StatusNotFound, "EVENT_NOT_FOUND", "Event not found.", nil)
}

func (m *Module) internal(w http.ResponseWriter, err error) {
	m.log.Error("catalog query failed", "err", err.Error())
	api.RenderError(w, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
}

// listCache: the event list (status, minPrice) may lag 15 s. detailCache: the detail carries each ticket type's
// live `available` count, which 01 §2.5 keeps at most ~1 s stale; with 15 s a buyer coming back from paying
// (or re-reading after INSUFFICIENT_QUANTITY) was shown the counts from before the order out of the browser cache.
const (
	listCache   = "public, max-age=15"
	detailCache = "public, max-age=1"
)

func writeJSON(w http.ResponseWriter, v any, cacheControl string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", cacheControl)
	_ = json.NewEncoder(w).Encode(v)
}
