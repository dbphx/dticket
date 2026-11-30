//go:build int

package orders

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalogadmin"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/wr/adapters"
)

// Stop sale ("Hết vé") through the admin handler: a new order gets 409 SALES_CLOSED {reason: STOPPED} and no
// hold, the PENDING_PAYMENT order made before the stop keeps its hold (it still pays: payments
// TestPayAfterStopSale); after resume orders are taken again.
func TestStopSaleRefusesNewOrders(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	e.seedCfg(t, cfgOpts{state: "OFF"})
	r := chi.NewRouter()
	catalogadmin.New(catalogadmin.NewRepo(e.pool), adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).
		WithSaleState(saleproj.LocalSaleState(e.pool, slog.New(slog.DiscardHandler))).Mount(r)
	admin := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		req.Header.Set("X-Dev-Staff", "00000000-0000-4000-8000-0000000000aa")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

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
