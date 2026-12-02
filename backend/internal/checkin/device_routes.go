package checkin

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
)

// Device routes (spec 03 §7 "Thiết bị soát vé"): the gateway sends ^~ /v1/checkin/ here on the buyer edge,
// POST /v1/checkin/enroll rate-limited per IP. Enroll takes the one-time code; every other route is signed
// (DeviceAuth): bootstrap, sync, lookups and heartbeat by Middleware, scans by itself (quarantine).
func (m *Module) mountDevice(r chi.Router) {
	r.Post("/v1/checkin/enroll", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			EnrollCode string          `json:"enrollCode"`
			PublicKey  json.RawMessage `json:"publicKey"`
			AppVersion string          `json:"appVersion"`
		}
		if err := readJSON(r, &in); err != nil {
			m.render(w, r, err)
			return
		}
		out, err := m.enroll(r, in.EnrollCode, in.PublicKey, in.AppVersion)
		if err != nil {
			m.render(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
	r.With(m.auth.Middleware).Post("/v1/checkin/heartbeat", m.heartbeat)
	r.With(m.auth.Middleware).Get("/v1/checkin/bootstrap", m.bootstrap)
	r.With(m.auth.Middleware).Get("/v1/checkin/sync", m.sync)
	r.With(m.auth.Middleware).Get("/v1/checkin/tickets/{ticketId}", m.ticketByID)
	r.With(m.auth.Middleware).Get("/v1/checkin/lookup", m.lookup)
	r.Post("/v1/checkin/scans", m.scans) // authenticates itself: a revoked device's upload is quarantined
}

// heartbeat: POST /v1/checkin/heartbeat {battery?, pendingScans?, appVersion?} (every 30 s) → the dashboard's
// device columns; answers the server time.
func (m *Module) heartbeat(w http.ResponseWriter, r *http.Request) {
	d, _ := DeviceFrom(r.Context())
	var in struct {
		Battery      *int    `json:"battery"`
		PendingScans *int    `json:"pendingScans"`
		AppVersion   *string `json:"appVersion"`
	}
	if err := readJSON(r, &in); err != nil {
		m.render(w, r, err)
		return
	}
	issues := map[string]any{}
	if in.Battery != nil && (*in.Battery < 0 || *in.Battery > 100) {
		issues["battery"] = "0 to 100"
	}
	if in.PendingScans != nil && (*in.PendingScans < 0 || *in.PendingScans > 1_000_000) {
		issues["pendingScans"] = "0 or more"
	}
	if in.AppVersion != nil {
		v := strings.TrimSpace(*in.AppVersion)
		in.AppVersion = &v
		if utf8.RuneCountInString(v) > maxAppVersion {
			issues["appVersion"] = "at most 40 characters"
		}
	}
	if len(issues) > 0 {
		m.render(w, r, invalid(issues))
		return
	}
	if _, err := m.pool.Exec(r.Context(), `UPDATE checkin_device SET battery_level = coalesce($2, battery_level),
	    pending_scan_count = coalesce($3, pending_scan_count), app_version = coalesce(nullif($4, ''), app_version), last_seen_at = now()
	  WHERE id = $1`, d.ID, in.Battery, in.PendingScans, in.AppVersion); err != nil {
		m.render(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"serverTime": time.Now().UTC(), "deviceRevoked": false})
}
