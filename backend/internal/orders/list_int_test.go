//go:build int

package orders

// GET /v1/me/orders (GO-API-144) over HTTP with the real tables: scoping to the token's customer, keyset
// pagination stable across new orders and equal created_at, limits, status filter, cursor tampering.

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type listPage struct {
	Items []struct {
		OrderID    string     `json:"orderId"`
		Code       string     `json:"code"`
		Status     string     `json:"status"`
		EventTitle string     `json:"eventTitle"`
		EventSlug  string     `json:"eventSlug"`
		ShowID     string     `json:"showId"`
		StartsAt   *time.Time `json:"startsAt"`
		Quantity   int        `json:"quantity"`
		Total      string     `json:"total"`
		CreatedAt  time.Time  `json:"createdAt"`
		ExpiresAt  *time.Time `json:"expiresAt"`
	} `json:"items"`
	NextCursor *string `json:"nextCursor"`
}

func pageOf(t *testing.T, r *httptest.ResponseRecorder) listPage {
	t.Helper()
	require.Equal(t, 200, r.Code, r.Body.String())
	var p listPage
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &p), r.Body.String())
	return p
}

func (e *env) list(b buyerT, query string) *httptest.ResponseRecorder {
	return e.do(http.MethodGet, "/v1/me/orders"+query, map[string]string{"Authorization": b.auth})
}

// insertOrder writes an order row of cid on show s directly (no hold, no items): the list reads rows only.
func (e *env) insertOrder(t *testing.T, cid string, s seededShow, status string, at time.Time) string {
	t.Helper()
	id := uuid.NewString()
	_, err := e.pool.Exec(bg, `INSERT INTO orders (id, code, customer_id, event_id, show_id, status, subtotal_amount,
        total_amount, pricing_snapshot, created_at, updated_at)
      VALUES ($1::uuid, $1::text, $2, $3, $4, $5::order_status, 100000, 100000, '{}', $6, $6)`, id, cid, s.EventID, s.ShowID, status, at)
	require.NoError(t, err)
	return id
}

// walk follows nextCursor from the first page with limit n and returns the order ids in the order seen.
func (e *env) walk(t *testing.T, b buyerT, n int, between func(page int)) []string {
	t.Helper()
	var ids []string
	q := fmt.Sprintf("?limit=%d", n)
	for page := 0; ; page++ {
		require.Less(t, page, 100, "the walk does not end")
		p := pageOf(t, e.list(b, q))
		require.LessOrEqual(t, len(p.Items), n)
		for _, it := range p.Items {
			ids = append(ids, it.OrderID)
		}
		if p.NextCursor == nil {
			return ids
		}
		if between != nil {
			between(page)
		}
		q = fmt.Sprintf("?limit=%d&cursor=%s", n, *p.NextCursor)
	}
}

func TestListOrders(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	e.seedCfg(t, cfgOpts{state: "OFF"})
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)

	t.Run("401 without a token", func(t *testing.T) {
		r := e.do(http.MethodGet, "/v1/me/orders", nil)
		require.Equal(t, 401, r.Code, r.Body.String())
	})

	t.Run("an empty list", func(t *testing.T) {
		b := e.buyer(t)
		r := e.list(b, "")
		require.Equal(t, "no-store", r.Header().Get("Cache-Control"))
		p := pageOf(t, r)
		require.Empty(t, p.Items)
		require.NotNil(t, p.Items, "[] not null")
		require.Nil(t, p.NextCursor)
	})

	t.Run("a real order: its show, quantity and total", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		b := e.buyer(t)
		c := e.create(b, uuid.NewString(), gaBody(s, 3))
		require.Equal(t, 201, c.Code, c.Body.String())
		p := pageOf(t, e.list(b, ""))
		require.Len(t, p.Items, 1)
		it := p.Items[0]
		require.Equal(t, viewOf(t, c).OrderID, it.OrderID)
		require.NotEmpty(t, it.Code)
		require.Equal(t, "PENDING_PAYMENT", it.Status)
		require.Equal(t, "Đêm nhạc", it.EventTitle)
		require.Equal(t, s.Slug, it.EventSlug)
		require.Equal(t, s.ShowID, it.ShowID)
		require.NotNil(t, it.StartsAt)
		require.Equal(t, 3, it.Quantity)
		require.Equal(t, "1500000", it.Total)
		require.NotNil(t, it.ExpiresAt)
	})

	t.Run("scoped to the token's customer, a cursor included", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		a, b := e.buyer(t), e.buyer(t)
		var mine []string
		for i := 0; i < 4; i++ {
			mine = append(mine, e.insertOrder(t, a.cid, s, "PAID", base.Add(time.Duration(i)*time.Minute)))
			e.insertOrder(t, b.cid, s, "PAID", base.Add(time.Duration(i)*time.Minute+time.Second))
		}
		got := e.walk(t, a, 3, nil)
		require.Equal(t, []string{mine[3], mine[2], mine[1], mine[0]}, got)
		// b's cursor (a position in b's list) used by a: still only a's orders
		pb := pageOf(t, e.list(b, "?limit=1"))
		require.NotNil(t, pb.NextCursor)
		pa := pageOf(t, e.list(a, "?limit=50&cursor="+*pb.NextCursor))
		for _, it := range pa.Items {
			require.Contains(t, mine, it.OrderID)
		}
		// a cursor naming b's newest order exactly: a position, never a read of that order
		bNewest := pb.Items[0]
		forged := EncodeCursor(Cursor{CreatedAt: bNewest.CreatedAt.Add(time.Second), ID: bNewest.OrderID})
		for _, it := range pageOf(t, e.list(a, "?cursor="+forged)).Items {
			require.Contains(t, mine, it.OrderID)
		}
		// a token whose sub is not a uuid owns nothing
		require.Empty(t, pageOf(t, e.list(e.token(t, "not-a-uuid"), "")).Items)
	})

	t.Run("pagination is stable across new orders and equal created_at", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		b := e.buyer(t)
		var all []string
		for i := 0; i < 5; i++ {
			all = append(all, e.insertOrder(t, b.cid, s, "PAID", base.Add(time.Duration(i)*time.Minute)))
		}
		same := base.Add(2*time.Minute + 30*time.Second) // four orders with one created_at: the id breaks the tie
		for i := 0; i < 4; i++ {
			all = append(all, e.insertOrder(t, b.cid, s, "CANCELLED", same))
		}
		want := e.walk(t, b, 100, nil)
		require.Len(t, want, len(all))
		require.ElementsMatch(t, all, want)
		// newest first: created_at DESC, then id DESC
		p := pageOf(t, e.list(b, "?limit=50"))
		for i := 1; i < len(p.Items); i++ {
			x, y := p.Items[i-1], p.Items[i]
			require.True(t, x.CreatedAt.After(y.CreatedAt) || (x.CreatedAt.Equal(y.CreatedAt) && x.OrderID > y.OrderID),
				"%v %s before %v %s", x.CreatedAt, x.OrderID, y.CreatedAt, y.OrderID)
		}
		// pages of 2 while new orders arrive between the pages: the walk sees exactly the orders it started with
		got := e.walk(t, b, 2, func(int) { e.insertOrder(t, b.cid, s, "PENDING_PAYMENT", time.Now()) })
		require.Equal(t, want, got)
	})

	t.Run("limits: default 20, max 50, bad ones 400", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		b := e.buyer(t)
		_, err := e.pool.Exec(bg, `INSERT INTO orders (id, code, customer_id, event_id, show_id, status, subtotal_amount,
            total_amount, pricing_snapshot, created_at)
          SELECT id, id::text, $1, $2, $3, 'EXPIRED', 1, 1, '{}', $4::timestamptz - (n * interval '1 second')
            FROM (SELECT n, gen_random_uuid() AS id FROM generate_series(1, 55) n) g`, b.cid, s.EventID, s.ShowID, base)
		require.NoError(t, err)
		p := pageOf(t, e.list(b, ""))
		require.Len(t, p.Items, 20)
		require.NotNil(t, p.NextCursor)
		p = pageOf(t, e.list(b, "?limit=500"))
		require.Len(t, p.Items, 50)
		require.NotNil(t, p.NextCursor)
		p = pageOf(t, e.list(b, "?limit=50&cursor="+*p.NextCursor))
		require.Len(t, p.Items, 5)
		require.Nil(t, p.NextCursor)
		for _, q := range []string{"?limit=0", "?limit=-3", "?limit=x"} {
			r := e.list(b, q)
			require.Equal(t, 400, r.Code, q)
			require.Equal(t, "VALIDATION_FAILED", errOf(t, r).Error.Code, q)
		}
	})

	t.Run("a tampered cursor is 400", func(t *testing.T) {
		b := e.buyer(t)
		enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
		for _, c := range []string{"garbage!", enc("v1:abc:" + uuid.NewString()), enc("v1:1733480000000000:x"), enc("v9:1:" + uuid.NewString())} {
			r := e.list(b, "?cursor="+c)
			require.Equal(t, 400, r.Code, c)
			require.Equal(t, "VALIDATION_FAILED", errOf(t, r).Error.Code)
		}
	})

	t.Run("status filter", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		b := e.buyer(t)
		paid := e.insertOrder(t, b.cid, s, "PAID", base)
		e.insertOrder(t, b.cid, s, "EXPIRED", base.Add(time.Minute))
		refunded := e.insertOrder(t, b.cid, s, "REFUNDED", base.Add(2*time.Minute))
		p := pageOf(t, e.list(b, "?status=PAID,REFUNDED"))
		require.Len(t, p.Items, 2)
		require.Equal(t, refunded, p.Items[0].OrderID)
		require.Equal(t, paid, p.Items[1].OrderID)
		r := e.list(b, "?status=SHIPPED")
		require.Equal(t, 400, r.Code)
	})
}
