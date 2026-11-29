package admin

import (
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/go-chi/chi/v5"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/platform/metrics"
	"github.com/dticket/backend/internal/wr/adapters"
)

// backupHits counts requests the gateway's backup server (the api, NOTIFICATION_MODE=service) answered for the
// notification service (dticket_notification_backup_hits_total).
var (
	backupHits  atomic.Int64
	backupOnce  sync.Once
	backupProbe = func() float64 { return float64(backupHits.Load()) }
)

// BackupHits is the value of dticket_notification_backup_hits_total (tests).
func BackupHits() int64 { return backupHits.Load() }

// Unavailable is what the api mounts on /v1/admin/emails* in NOTIFICATION_MODE=service: the gateway's
// upstream notification has the api as its backup server, so a request lands here only while the
// notification service cannot be reached. Staff auth first (401, no information without it), then
// 503 SERVICE_UNAVAILABLE with Retry-After: 1, a WARN log and the counter, so staff see "try again" and
// alerting sees the outage, instead of a 404.
type Unavailable struct {
	staff adapters.StaffAuth
	log   *slog.Logger
}

var _ api.Module = (*Unavailable)(nil)

// NewUnavailable builds the backup stub and registers its counter.
func NewUnavailable(staff adapters.StaffAuth, log *slog.Logger) *Unavailable {
	if log == nil {
		log = slog.Default()
	}
	backupOnce.Do(func() {
		metrics.CounterFunc("dticket_notification_backup_hits_total",
			"Backoffice e-mail requests the api answered 503 because the gateway could not reach the notification service.", backupProbe)
	})
	return &Unavailable{staff: staff, log: log}
}

// Mount registers the e-mail routes of Module.
func (u *Unavailable) Mount(r chi.Router) {
	r.Get("/v1/admin/emails", u.serve)
	r.Get("/v1/admin/emails/{id}", u.serve)
	r.Post("/v1/admin/emails/{id}/resend", u.serve)
}

func (u *Unavailable) serve(w http.ResponseWriter, r *http.Request) {
	if _, err := u.staff.Verify(r.Context(), r.Header); err != nil {
		api.RenderError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Staff authentication required.", nil)
		return
	}
	backupHits.Add(1)
	u.log.Warn("notification unreachable: the gateway sent a backoffice e-mail request to the api (backup)",
		"method", r.Method, "path", r.URL.Path, "alert", "P2")
	w.Header().Set("Retry-After", "1")
	api.RenderError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "The e-mail service is unavailable, try again shortly.", nil)
}
