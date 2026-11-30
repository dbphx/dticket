//go:build int

package orders

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/orders/saleproj"
)

// Stop sale ("Hết vé") through the admin handler (commerce's StopSale, catalog's transaction, the snapshot
// pushed): a new order gets 409 SALES_CLOSED {reason: STOPPED} and no hold, the PENDING_PAYMENT order made
// before the stop keeps its hold (it still pays: payments TestPayAfterStopSale); after resume orders are
// taken again. Under both SALE_STATE_SOURCE values.
func TestStopSaleRefusesAfterApply(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	e.seedCfg(t, cfgOpts{state: "OFF"})
	r := e.adminRouter(t)
	admin := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("X-Dev-Staff", "00000000-0000-4000-8000-0000000000aa")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	t.Cleanup(func() { e.svc.Sale = "" })
	for _, src := range saleSources {
		e.svc.Sale = src
		t.Run(string(src), func(t *testing.T) { stopSaleRefuses(t, e, admin) })
	}
}

func stopSaleRefuses(t *testing.T, e *env, admin func(path string) *httptest.ResponseRecorder) {
	s := seedShow(t, e.pool, showOpts{Capacity: 10})
	_, pending, pendingHold := e.newOrder(t, s, 2)
	require.Equal(t, 2, e.held(t, s.TTID))

	rec := admin("/v1/admin/events/" + s.EventID + "/stop-sale")
	require.Equal(t, 200, rec.Code, rec.Body.String())

	holdsBefore := 0
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM hold WHERE show_id = $1`, s.ShowID).Scan(&holdsBefore))
	res := e.create(e.buyer(t), "stopped-"+uuid.NewString(), gaBody(s, 1))
	require.Equal(t, 409, res.Code, res.Body.String())
	body := errOf(t, res)
	require.Equal(t, "SALES_CLOSED", body.Error.Code)
	require.Equal(t, map[string]any{"reason": "STOPPED"}, body.Error.Details)
	holdsAfter := 0
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM hold WHERE show_id = $1`, s.ShowID).Scan(&holdsAfter))
	require.Equal(t, holdsBefore, holdsAfter, "no hold taken")
	require.Equal(t, 2, e.held(t, s.TTID), "only the earlier hold")
	require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, pending), "orders already made are not touched")
	require.Equal(t, "ACTIVE", e.holdStatus(t, pendingHold))

	rec = admin("/v1/admin/events/" + s.EventID + "/resume-sale")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	res = e.create(e.buyer(t), "resumed-"+uuid.NewString(), gaBody(s, 1))
	require.Equal(t, 201, res.Code, res.Body.String())
	checkInvariants(t, e.pool)
}

// No window for a stop (controller ruling, Task 10): the stop is commerce's command, and holds lock commerce's
// rows. Once StopSale has answered, before catalog has recorded anything (its transaction runs after the
// command), a hold is refused (STOPPED); after ResumeSale it is taken again. Nothing to weaken.
func TestStopSaleRefusedRightAfterCommand(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	e.seedCfg(t, cfgOpts{state: "OFF"})
	cmd := &saleproj.Commands{Pool: e.pool, Log: slog.New(slog.DiscardHandler)}
	s := seedShow(t, e.pool, showOpts{Capacity: 10})

	changed, err := cmd.StopSale(bg, s.EventID)
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, 0, e.count(t, `SELECT count(*) FROM event WHERE id = $1 AND sale_stopped_at IS NOT NULL`, s.EventID),
		"catalog has not recorded the stop")
	res := e.create(e.buyer(t), "stopped-"+uuid.NewString(), gaBody(s, 1))
	require.Equal(t, 409, res.Code, res.Body.String())
	body := errOf(t, res)
	require.Equal(t, "SALES_CLOSED", body.Error.Code)
	require.Equal(t, map[string]any{"reason": "STOPPED"}, body.Error.Details)
	require.Equal(t, 0, e.count(t, `SELECT count(*) FROM hold WHERE show_id = $1`, s.ShowID), "no hold taken")

	changed, err = cmd.ResumeSale(bg, s.EventID)
	require.NoError(t, err)
	require.True(t, changed)
	res = e.create(e.buyer(t), "resumed-"+uuid.NewString(), gaBody(s, 1))
	require.Equal(t, 201, res.Code, res.Body.String())
	checkInvariants(t, e.pool)
}
