//go:build int

package payments

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/tickets"
)

func TestBuyerEmailOnPay(t *testing.T) {
	e := startEnv(t)
	t.Cleanup(func() { e.healthy(t) })
	payWith := func(o order, key, body string) (int, string) {
		r := e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/payments", body,
			map[string]string{"Authorization": o.b.auth, "Idempotency-Key": key})
		return r.Code, r.Body.String()
	}
	stored := func(o order) string {
		var s string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT coalesce(buyer_email, '') FROM orders WHERE id = $1`, o.id).Scan(&s))
		return s
	}

	t.Run("stored on pay, replay with the same body gives the same answer, GET shows it", func(t *testing.T) {
		o := e.newOrder(t, seedShow(t, e.pool, 100), 1)
		body := `{"method":"MOCK","buyerEmail":"  Buyer@Example.com "}`
		c1, b1 := payWith(o, "em1", body)
		require.Equal(t, 200, c1, b1)
		require.Equal(t, "Buyer@Example.com", stored(o))
		c2, b2 := payWith(o, "em1", body)
		require.Equal(t, 200, c2, b2)
		require.JSONEq(t, b1, b2)
		g := e.do(http.MethodGet, "/v1/me/orders/"+o.id, "", map[string]string{"Authorization": o.b.auth})
		var v struct {
			BuyerEmail *string `json:"buyerEmail"`
		}
		require.NoError(t, json.Unmarshal(g.Body.Bytes(), &v))
		require.Equal(t, "Buyer@Example.com", *v.BuyerEmail)

		// paid: tickets.issue mails the tickets to that address, once
		a := e.attemptRow(t, e.str(t, `SELECT id::text FROM payment_attempt WHERE order_id = $1`, o.id))
		out, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Applied, out)
		ts := tickets.NewService(e.pool, e.log)
		for range 2 {
			require.NoError(t, ts.HandleIssue(bg, json.RawMessage(`{"orderId":"`+o.id+`"}`)))
		}
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM ticket WHERE order_id = $1`, o.id))
		require.Equal(t, "Buyer@Example.com", e.str(t, `SELECT to_addr FROM email_message WHERE order_id = $1 AND status = 'QUEUED'`, o.id))
		code := e.str(t, `SELECT code FROM ticket WHERE order_id = $1`, o.id)
		require.Contains(t, e.str(t, `SELECT text FROM email_message WHERE order_id = $1`, o.id), code)
	})

	t.Run("absent keeps the order's e-mail", func(t *testing.T) {
		o := e.newOrder(t, seedShow(t, e.pool, 100), 1)
		_, err := e.pool.Exec(bg, `UPDATE orders SET buyer_email = 'keep@example.com' WHERE id = $1`, o.id)
		require.NoError(t, err)
		c, b := payWith(o, "em2", `{"method":"MOCK"}`)
		require.Equal(t, 200, c, b)
		require.Equal(t, "keep@example.com", stored(o))
	})

	t.Run("invalid shapes and header injection are refused, nothing is stored", func(t *testing.T) {
		o := e.newOrder(t, seedShow(t, e.pool, 100), 1)
		before := stored(o)
		for i, bad := range []string{`"no-at"`, `"a@b"`, `"a@@b.com"`, `"a b@c.com"`, `"@c.com"`, `"a@.com"`, `""`,
			`"a@b.com\r\nBcc: x@y.com"`, `"a@b.com\n"`, `"a\t@b.com"`, `"a@b.com\u007f"`, `"a@b.com\u0000"`,
			`"a\u0085@example.com"`, `"a@example.com\u2028"`, `"a\u2029@example.com"`, `"é@example.com"`, `"a@example.com\ufffd"`, `"a＠example.com"`,
			`"` + strings.Repeat("a", 250) + `@example.com"`} {
			c, b := payWith(o, "bad"+string(rune('a'+i)), `{"method":"MOCK","buyerEmail":`+bad+`}`)
			require.Equal(t, http.StatusBadRequest, c, bad+" "+b)
			require.Contains(t, b, "VALIDATION_FAILED")
			require.Contains(t, b, "buyerEmail")
		}
		require.Equal(t, before, stored(o))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM payment_attempt WHERE order_id = $1`, o.id))
	})
}
