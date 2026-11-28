//go:build int

package payments

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Review focus 1: staff stop the sale while a buyer is mid-checkout. New orders are refused (SALES_CLOSED
// STOPPED); the PENDING_PAYMENT order made before the stop still creates its attempt and pays (MOCK gateway).
func TestPayAfterStopSale(t *testing.T) {
	e := startEnv(t)
	t.Cleanup(func() { e.healthy(t) })
	s := seedShow(t, e.pool, 10)
	o := e.newOrder(t, s, 2)

	// what POST /v1/admin/events/{id}/stop-sale writes (catalogadmin TestStopAndResumeSale)
	_, err := e.pool.Exec(bg, `UPDATE event SET status = 'SOLD_OUT', sale_stopped_at = now() WHERE id = $1`, s.EventID)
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
