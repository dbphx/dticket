//go:build int

package payments

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/orders/saleproj"
)

// Review focus 1: staff stop the sale while a buyer is mid-checkout. New orders are refused (SALES_CLOSED
// STOPPED); the PENDING_PAYMENT order made before the stop still creates its attempt and pays (MOCK gateway).
func TestPayAfterStopSale(t *testing.T) {
	e := startEnv(t)
	t.Cleanup(func() { e.healthy(t) })
	s := seedShow(t, e.pool, 10)
	o := e.newOrder(t, s, 2)

	// what POST /v1/admin/events/{id}/stop-sale writes (catalogadmin TestStopAndResumeSale): commerce's
	// StopSale, then catalog's row
	_, err := (&saleproj.Commands{Pool: e.pool, Log: slog.New(slog.DiscardHandler)}).StopSale(bg, s.EventID)
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `UPDATE event SET status = 'SOLD_OUT', sale_stopped_at = now() WHERE id = $1`, s.EventID)
	require.NoError(t, err)

	b := e.buyer(t)
	r := e.do(http.MethodPost, "/v1/me/orders", fmt.Sprintf(`{"showId":%q,"items":[{"ticketTypeId":%q,"qty":1}]}`, s.ShowID, s.TTID),
		map[string]string{"Authorization": b.auth, "Idempotency-Key": "order-" + uuid.NewString()})
	require.Equal(t, 409, r.Code, r.Body.String())
	require.JSONEq(t, `{"reason":"STOPPED"}`, mustDetails(t, r.Body.Bytes()))

	a := e.attempt(t, o) // the attempt is created while stopped
	require.Equal(t, "PENDING", a.status)
	out, err := e.svc.Apply(bg, success(a, SourceIPN))
	require.NoError(t, err)
	require.Equal(t, Applied, out)
	require.Equal(t, "PAID", e.orderStatus(t, o.id))
	require.Equal(t, 2, e.count(t, `SELECT sold_count FROM ticket_type WHERE id = $1`, s.TTID))
	require.Equal(t, 0, e.count(t, `SELECT held_count FROM ticket_type WHERE id = $1`, s.TTID))
}

func mustDetails(t *testing.T, body []byte) string {
	t.Helper()
	var v struct {
		Error struct {
			Code    string          `json:"code"`
			Details json.RawMessage `json:"details"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(body, &v), string(body))
	require.Equal(t, "SALES_CLOSED", v.Error.Code)
	return string(v.Error.Details)
}

// A payment for a hold whose show commerce has cancelled, before catalog has recorded anything (its
// transaction runs after the command): Apply locks commerce's rows (SALE_STATE_SOURCE=projection), sees the
// cancel and refunds (SALE_CANCELLED), the order never becomes PAID. Under the rollback (catalog) the same
// payment still pays (catalog's rows say on sale), and the orders.cancel_show job refunds it once catalog has
// recorded the cancel.
func TestApplyOnCancelledProjectionRefunds(t *testing.T) {
	e := startEnv(t)
	t.Cleanup(func() { e.healthy(t) })
	cmd := &saleproj.Commands{Pool: e.pool, Log: slog.New(slog.DiscardHandler)}

	s := seedShow(t, e.pool, 10)
	o := e.newOrder(t, s, 2)
	a := e.attempt(t, o)
	_, err := cmd.CancelShow(bg, s.EventID, s.ShowID, false)
	require.NoError(t, err)
	require.Equal(t, 0, e.count(t, `SELECT count(*) FROM show WHERE id = $1 AND status = 'CANCELLED'`, s.ShowID),
		"catalog has not recorded the cancel")
	out, err := e.svc.Apply(bg, success(a, SourceIPN))
	require.NoError(t, err)
	require.Equal(t, Refunded, out)
	require.Equal(t, "CANCELLED", e.orderStatus(t, o.id))
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1 AND kind = 'SALE_CANCELLED'
        AND status = 'APPROVED'`, a.id))
	require.Equal(t, 0, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.paid' AND payload->>'orderId' = $1`, o.id))
	require.Equal(t, 0, e.count(t, `SELECT held_count + sold_count FROM ticket_type WHERE id = $1`, s.TTID))

	// the rollback: catalog's rows decide
	e.svc.Sale, e.osvc.Sale = catalog.SaleFromCatalog, catalog.SaleFromCatalog
	t.Cleanup(func() { e.svc.Sale, e.osvc.Sale = "", "" })
	s = seedShow(t, e.pool, 10)
	o = e.newOrder(t, s, 2)
	a = e.attempt(t, o)
	_, err = cmd.CancelShow(bg, s.EventID, s.ShowID, false)
	require.NoError(t, err)
	out, err = e.svc.Apply(bg, success(a, SourceIPN))
	require.NoError(t, err)
	require.Equal(t, Applied, out)
	require.Equal(t, "PAID", e.orderStatus(t, o.id))
	_, err = e.pool.Exec(bg, `UPDATE show SET status = 'CANCELLED' WHERE id = $1`, s.ShowID)
	require.NoError(t, err)
	e.runCancelJob(t, s)
	require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1 AND kind = 'SALE_CANCELLED'
        AND status = 'APPROVED'`, a.id))
}
