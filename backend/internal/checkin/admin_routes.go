package checkin

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/dticket/backend/internal/api"
)

// Staff routes (spec 03 §7 Admin): gates of a show and its devices. The gateway sends
// ~ ^/v1/admin/(shows/[^/]+/(checkin|attendees)|checkin/) here on the backoffice listener (:8081) only.
func (m *Module) mountAdmin(r chi.Router) {
	r.Get("/v1/admin/shows/{showId}/checkin/gates", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		show, err := pathUUID(r, "showId")
		if err != nil {
			return err
		}
		gates, err := m.listGates(r.Context(), show)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, map[string]any{"gates": gates})
		return nil
	}))
	r.Post("/v1/admin/shows/{showId}/checkin/gates", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		show, err := pathUUID(r, "showId")
		if err != nil {
			return err
		}
		var in gateIn
		if err := readJSON(r, &in); err != nil {
			return err
		}
		g, err := m.createGate(r, staff, show, in)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusCreated, g)
		return nil
	}))
	r.Patch("/v1/admin/shows/{showId}/checkin/gates/{gateId}", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		show, err := pathUUID(r, "showId")
		if err != nil {
			return err
		}
		id, err := pathUUID(r, "gateId")
		if err != nil {
			return errNotFound
		}
		var in gateIn
		if err := readJSON(r, &in); err != nil {
			return err
		}
		g, err := m.updateGate(r, staff, show, id, in)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, g)
		return nil
	}))
	r.Delete("/v1/admin/shows/{showId}/checkin/gates/{gateId}", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		show, err := pathUUID(r, "showId")
		if err != nil {
			return err
		}
		id, err := pathUUID(r, "gateId")
		if err != nil {
			return errNotFound
		}
		if err := m.deleteGate(r, staff, show, id); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}))
	r.Get("/v1/admin/shows/{showId}/checkin/devices", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		show, err := pathUUID(r, "showId")
		if err != nil {
			return err
		}
		devs, err := m.listDevices(r.Context(), show)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, map[string]any{"devices": devs})
		return nil
	}))
	r.Post("/v1/admin/shows/{showId}/checkin/devices", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		show, err := pathUUID(r, "showId")
		if err != nil {
			return err
		}
		var in struct {
			Label  string `json:"label"`
			GateID string `json:"gateId"`
		}
		if err := readJSON(r, &in); err != nil {
			return err
		}
		d, err := m.createDevice(r, staff, show, in.Label, in.GateID)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusCreated, d)
		return nil
	}))
	r.Patch("/v1/admin/checkin/devices/{deviceId}", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		id, err := pathUUID(r, "deviceId")
		if err != nil {
			return errNotFound
		}
		var in struct {
			Label  *string `json:"label"`
			GateID *string `json:"gateId"`
		}
		if err := readJSON(r, &in); err != nil {
			return err
		}
		d, err := m.updateDevice(r, staff, id, in.Label, in.GateID)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, d)
		return nil
	}))
	r.Post("/v1/admin/checkin/devices/{deviceId}/revoke", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		id, err := pathUUID(r, "deviceId")
		if err != nil {
			return errNotFound
		}
		var in struct {
			Reason string `json:"reason"`
		}
		if err := readJSON(r, &in); err != nil {
			return err
		}
		d, err := m.revokeDevice(r, staff, id, in.Reason)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, d)
		return nil
	}))
	r.Get("/v1/admin/shows/{showId}/checkin/stats", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		show, err := pathUUID(r, "showId")
		if err != nil {
			return err
		}
		st, err := m.stats(r.Context(), show)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, st)
		return nil
	}))
	r.Get("/v1/admin/shows/{showId}/checkin/anomalies", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		show, err := pathUUID(r, "showId")
		if err != nil {
			return err
		}
		kind := r.URL.Query().Get("kind")
		if kind != "" && !anomalyKinds[kind] {
			return invalid(map[string]any{"kind": "DUPLICATE, VOID, UNKNOWN_TICKET, WRONG_SHOW or STALE_VERSION"})
		}
		list, err := m.anomalies(r.Context(), show, kind)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, map[string]any{"anomalies": list})
		return nil
	}))
	r.Get("/v1/admin/shows/{showId}/checkin/scans.csv", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		show, err := pathUUID(r, "showId")
		if err != nil {
			return err
		}
		return m.scansCSV(w, r, show)
	}))
	r.Get("/v1/admin/shows/{showId}/attendees.csv", m.staffed(func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error {
		show, err := pathUUID(r, "showId")
		if err != nil {
			return err
		}
		return m.attendeesCSV(w, r, show)
	}))
}

// staffed authenticates staff (401 UNAUTHENTICATED otherwise) and renders the handler's error.
func (m *Module) staffed(h func(w http.ResponseWriter, r *http.Request, staff uuid.UUID) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sid, err := m.staff.Verify(r.Context(), r.Header)
		staff, perr := uuid.Parse(sid)
		if err != nil || perr != nil {
			api.RenderError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Staff authentication required.", nil)
			return
		}
		if err := h(w, r, staff); err != nil {
			m.render(w, r, err)
		}
	}
}
