package app

import (
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	notifadmin "github.com/dticket/backend/internal/notification/admin"
)

// Commerce's /v1/admin/emails* (the gateway's backup server of upstream notification): a stub that answers 503
// SERVICE_UNAVAILABLE with Retry-After behind the staff auth, counted (the real routes are cmd/notification's
// only since NOTIFICATION_MODE=inprocess was removed, GO-API-147).
func TestEmailRoutesBackup(t *testing.T) {
	serve := func(method, path, staff string) *httptest.ResponseRecorder {
		r := chi.NewRouter()
		emailRoutes(staffAuth("mock"), nil).Mount(r)
		req := httptest.NewRequest(method, path, nil)
		if staff != "" {
			req.Header.Set("X-Dev-Staff", staff)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	const staff = "00000000-0000-4000-8000-0000000000a1"
	const id = "00000000-0000-4000-8000-000000000001"

	before := notifadmin.BackupHits()
	for _, c := range [][2]string{{"GET", "/v1/admin/emails"}, {"GET", "/v1/admin/emails/" + id}, {"POST", "/v1/admin/emails/" + id + "/resend"}} {
		rec := serve(c[0], c[1], staff)
		require.Equal(t, 503, rec.Code, c[1])
		require.Equal(t, "1", rec.Header().Get("Retry-After"))
		require.Contains(t, rec.Body.String(), `"SERVICE_UNAVAILABLE"`)
		require.Equal(t, 401, serve(c[0], c[1], "").Code, "no information without staff auth")
	}
	require.Equal(t, before+3, notifadmin.BackupHits(), "dticket_notification_backup_hits_total")
}
