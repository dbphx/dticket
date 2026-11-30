//go:build int

package catalogadmin

import (
	"bytes"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/wr/adapters"
)

// A write whose push failed ("propagation: pending") leaves commerce behind the event's state_version; the drift
// check (catalog.projection.drift) finds it through SaleControlService.GetAppliedVersions and re-pushes the
// committed snapshot. While commerce refuses the push the event stays behind (dticket_projection_drift, alert
// P1); once it accepts, the lag is 0 and the next run finds nothing. Events changed within DriftSettle wait.
func TestDriftRepushesLaggingEvent(t *testing.T) {
	e := startEnv(t)
	ctl := &flakyControl{next: saleproj.LocalSaleControl(e.commerce)}
	m := New(NewRepo(e.pool), adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).
		WithSaleState(saleproj.LocalSaleState(e.commerce, slog.New(slog.DiscardHandler))).WithSaleControl(ctl).
		WithInventory(testInventory(t, e.commerce))
	r := chi.NewRouter()
	m.Mount(r)
	e.h = r
	now := time.Now()
	ev := e.api("POST", "/v1/admin/events", map[string]any{"slug": "lech-pha", "title": "Sự kiện lệch", "categoryId": e.categoryID,
		"organizerName": "BTC", "saleOpensAt": iso(now.Add(time.Hour))})
	require.Equal(t, 201, ev.code, ev.raw)
	id := ev.body["id"].(string)
	ctl.down.Store(true)
	p := e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"title": "Sự kiện lệch pha"})
	require.Equal(t, 200, p.code, p.raw)
	require.Equal(t, "pending", p.body["details"].(map[string]any)["propagation"])
	applied := func() int64 {
		var v int64
		require.NoError(t, e.commerce.QueryRow(bg, `SELECT version FROM sale_event WHERE id = $1`, id).Scan(&v))
		return v
	}
	require.Less(t, applied(), e.stateVersion(t, id), "commerce is behind")

	rep, err := m.CheckDrift(bg)
	require.NoError(t, err)
	require.Empty(t, rep.Behind, "a change younger than DriftSettle is in flight, not drift")
	e.exec(`UPDATE event SET updated_at = now() - interval '1 minute' WHERE id = $1`, id)

	rep, err = m.CheckDrift(bg)
	require.NoError(t, err)
	require.Equal(t, []string{id}, rep.Behind)
	require.Equal(t, []string{id}, rep.StillBehind, "commerce still refuses the push")
	require.Less(t, applied(), e.stateVersion(t, id))

	ctl.down.Store(false)
	rep, err = m.CheckDrift(bg)
	require.NoError(t, err)
	require.Equal(t, []string{id}, rep.Behind)
	require.Empty(t, rep.StillBehind, "re-pushed")
	require.Equal(t, e.stateVersion(t, id), applied())
	require.EqualValues(t, "Sự kiện lệch pha", e.scalar(`SELECT title FROM commerce.sale_event WHERE id = $1`, id))

	rep, err = m.CheckDrift(bg)
	require.NoError(t, err)
	require.Empty(t, rep.Behind, "no lag left")
}

// Commerce cannot be read (GetAppliedVersions fails): the drift is unknown, which is as bad as drift. The run
// logs alert=P1 and counts dticket_projection_drift_check_failures_total (the drift gauge keeps its last value)
// and returns the error to the runner.
func TestDriftReadFailureAlerts(t *testing.T) {
	e := startEnv(t)
	ctl := &flakyControl{next: saleproj.LocalSaleControl(e.commerce)}
	var buf syncBuffer
	m := New(NewRepo(e.pool), adapters.MockStaffAuth{}, slog.New(slog.NewJSONHandler(&buf, nil))).
		WithSaleState(saleproj.LocalSaleState(e.commerce, slog.New(slog.DiscardHandler))).WithSaleControl(ctl).
		WithInventory(testInventory(t, e.commerce))
	r := chi.NewRouter()
	m.Mount(r)
	e.h = r
	ev := e.api("POST", "/v1/admin/events", map[string]any{"slug": "doc-loi", "title": "Không đọc được", "categoryId": e.categoryID,
		"organizerName": "BTC", "saleOpensAt": iso(time.Now().Add(time.Hour))})
	require.Equal(t, 201, ev.code, ev.raw)
	e.exec(`UPDATE event SET updated_at = now() - interval '1 minute' WHERE id = $1`, ev.body["id"].(string))

	before := testutil.ToFloat64(driftCheckFailures())
	ctl.readDown.Store(true)
	_, err := m.CheckDrift(bg)
	require.Error(t, err)
	require.Equal(t, before+1, testutil.ToFloat64(driftCheckFailures()))
	require.Contains(t, buf.String(), `"alert":"P1"`)
	require.Contains(t, buf.String(), "projection drift: commerce's applied versions unreadable")

	ctl.readDown.Store(false)
	_, err = m.CheckDrift(bg)
	require.NoError(t, err)
	require.Equal(t, before+1, testutil.ToFloat64(driftCheckFailures()), "a good run adds nothing")
}

// syncBuffer is a bytes.Buffer safe for the logger's concurrent writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuffer) String() string             { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }
