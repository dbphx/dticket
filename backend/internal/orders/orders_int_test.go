//go:build int

package orders

// Create / get / cancel over HTTP with the real tables (07 §3.1, §3.4, §4.1–§4.2). The guard is OFF here
// (handler_int_test covers the gate); every subtest uses its own customers.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/inventory"
)

type showOpts struct {
	Capacity int
	Seats    int // > 0: a SEATED ticket type with that many available seats in row A
}

type seededShow struct {
	EventID, Slug, ShowID, TTID, SeatedID string
	Seats                                 []string // show_seat ids, A-1, A-2, …
}

var slugSeq atomic.Int64

// seedShow creates an ON_SALE event with a SCHEDULED show and a GA ticket type "Vé thường" at 500 000
// (max 10 per order), plus a SEATED type "VIP" at 900 000 with seats when o.Seats > 0.
func seedShow(t *testing.T, pool *pgxpool.Pool, o showOpts) seededShow {
	t.Helper()
	if o.Capacity == 0 {
		o.Capacity = 100
	}
	var s seededShow
	tx, err := pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(bg) }()
	var cat, venue string
	require.NoError(t, tx.QueryRow(bg, `INSERT INTO category (name) VALUES ('Nhạc') RETURNING id::text`).Scan(&cat))
	require.NoError(t, tx.QueryRow(bg, `INSERT INTO venue (name, province_code) VALUES ('Nhà hát', '79') RETURNING id::text`).Scan(&venue))
	s.Slug = fmt.Sprintf("dem-nhac-%d-%d", time.Now().UnixNano()%1_000_000, slugSeq.Add(1))
	require.NoError(t, tx.QueryRow(bg, `INSERT INTO event (slug, title, category_id, organizer_name, status)
      VALUES ($1, 'Đêm nhạc', $2, 'BTC', 'ON_SALE') RETURNING id::text`, s.Slug, cat).Scan(&s.EventID))
	require.NoError(t, tx.QueryRow(bg, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      VALUES ($1, $2, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING id::text`,
		s.EventID, venue).Scan(&s.ShowID))
	require.NoError(t, tx.QueryRow(bg, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity,
        max_per_order, sale_starts_at, sale_ends_at)
      VALUES ($1, 1, 'GA', 'Vé thường', 500000, 'GA', $2, 10, now() - interval '1 hour', now() + interval '1 day')
      RETURNING id::text`, s.ShowID, o.Capacity).Scan(&s.TTID))
	if o.Seats > 0 {
		require.NoError(t, tx.QueryRow(bg, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode,
          sale_starts_at, sale_ends_at) VALUES ($1, 2, 'VIP', 'VIP', 900000, 'SEATED', now() - interval '1 hour',
          now() + interval '1 day') RETURNING id::text`, s.ShowID).Scan(&s.SeatedID))
		var sec string
		require.NoError(t, tx.QueryRow(bg, `INSERT INTO venue_section (venue_id, code, name) VALUES ($1, 'A', 'A')
          RETURNING id::text`, venue).Scan(&sec))
		for p := 0; p < o.Seats; p++ {
			var seat, ss string
			require.NoError(t, tx.QueryRow(bg, `INSERT INTO seat (venue_id, section_id, row_label, seat_number, row_order, pos_in_row)
              VALUES ($1, $2, 'A', $3, 0, $4) RETURNING id::text`, venue, sec, strconv.Itoa(p+1), p).Scan(&seat))
			require.NoError(t, tx.QueryRow(bg, `INSERT INTO show_seat (show_id, seat_id, idx, section_id, row_label, seat_number,
                row_order, pos_in_row, rank, ticket_type_id, status)
              VALUES ($1, $2, $3, $4, 'A', $5, 0, $3, $3, $6, 'available') RETURNING id::text`,
				s.ShowID, seat, p, sec, strconv.Itoa(p+1), s.SeatedID).Scan(&ss))
			s.Seats = append(s.Seats, ss)
		}
		_, err := tx.Exec(bg, `UPDATE show SET has_seating = true, seats_materialized_at = now() WHERE id = $1`, s.ShowID)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit(bg))
	project(t, pool, s.EventID)
	return s
}

// orderView mirrors OrderView for decoding responses.
type orderView struct {
	OrderID   string `json:"orderId"`
	Status    string `json:"status"`
	ShowID    string `json:"showId"`
	EventSlug string `json:"eventSlug"`
	Items     []struct {
		TicketTypeID string  `json:"ticketTypeId"`
		Name         string  `json:"name"`
		SeatLabel    *string `json:"seatLabel"`
		UnitPrice    string  `json:"unitPrice"`
	} `json:"items"`
	Pricing struct {
		Subtotal, PaymentFee, Discount, Total string
	} `json:"pricing"`
	ExpiresAt time.Time         `json:"expiresAt"`
	Payments  []json.RawMessage `json:"payments"`
}

func viewOf(t *testing.T, r *httptest.ResponseRecorder) orderView {
	t.Helper()
	var v orderView
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &v), r.Body.String())
	return v
}

func (e *env) create(b buyerT, key, body string) *httptest.ResponseRecorder {
	return e.doBody(http.MethodPost, "/v1/me/orders", body, map[string]string{"Authorization": b.auth, "Idempotency-Key": key})
}

func (e *env) cancel(b buyerT, orderID, key string) *httptest.ResponseRecorder {
	return e.doBody(http.MethodPost, "/v1/me/orders/"+orderID+"/cancel", "", map[string]string{"Authorization": b.auth, "Idempotency-Key": key})
}

func (e *env) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.pool.QueryRow(bg, sql, args...).Scan(&n))
	return n
}

func (e *env) held(t *testing.T, ttID string) int {
	return e.count(t, `SELECT held_count FROM ticket_type WHERE id = $1`, ttID)
}

func TestCheckout(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	e.seedCfg(t, cfgOpts{state: "OFF"})
	t.Cleanup(func() { checkInvariants(t, e.pool) })

	t.Run("TestCreateOrder201", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		b := e.buyer(t)
		r := e.create(b, "key-201", gaBody(s, 2))
		require.Equal(t, 201, r.Code, r.Body.String())
		v := viewOf(t, r)
		require.Equal(t, OrderID(b.cid, "key-201"), v.OrderID)
		require.Equal(t, "PENDING_PAYMENT", v.Status)
		require.Equal(t, s.ShowID, v.ShowID)
		require.Equal(t, s.Slug, v.EventSlug)
		require.Len(t, v.Items, 2)
		for _, it := range v.Items {
			require.Equal(t, s.TTID, it.TicketTypeID)
			require.Equal(t, "Vé thường", it.Name)
			require.Nil(t, it.SeatLabel)
			require.Equal(t, "500000", it.UnitPrice)
		}
		require.Equal(t, "1000000", v.Pricing.Subtotal)
		require.Equal(t, "0", v.Pricing.PaymentFee)
		require.Equal(t, "0", v.Pricing.Discount)
		require.Equal(t, "1000000", v.Pricing.Total)
		require.WithinDuration(t, time.Now().Add(600*time.Second), v.ExpiresAt, 30*time.Second)
		require.NotNil(t, v.Payments)
		require.Empty(t, v.Payments)
		require.Contains(t, r.Body.String(), `"payments":[]`)
		require.Contains(t, r.Body.String(), `"refunds":[]`)

		// order, hold, job, outbox and idempotency row: all written by one transaction (same xmin)
		var status, holdID, holdStatus, orderXmin, holdXmin string
		var total int64
		require.NoError(t, e.pool.QueryRow(bg, `SELECT o.status::text, o.hold_id::text, o.total_amount, o.xmin::text,
            h.status::text, h.xmin::text FROM orders o JOIN hold h ON h.id = o.hold_id AND h.order_id = o.id WHERE o.id = $1`,
			v.OrderID).Scan(&status, &holdID, &total, &orderXmin, &holdStatus, &holdXmin))
		require.Equal(t, "PENDING_PAYMENT", status)
		require.Equal(t, "ACTIVE", holdStatus)
		require.Equal(t, int64(1_000_000), total)
		require.Equal(t, orderXmin, holdXmin)
		var jobXmin, jobQueue string
		var runAtOK bool
		require.NoError(t, e.pool.QueryRow(bg, `SELECT j.xmin::text, j.queue, j.run_at = h.expires_at + interval '2 seconds'
            FROM job j JOIN hold h ON 'hold:' || h.id::text = j.dedupe_key WHERE h.id = $1`, holdID).Scan(&jobXmin, &jobQueue, &runAtOK))
		require.Equal(t, orderXmin, jobXmin)
		require.Equal(t, QueueHoldExpire, jobQueue)
		require.True(t, runAtOK)
		var obXmin, obCustomer string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT xmin::text, payload->>'customerId' FROM outbox
            WHERE type = 'order.created' AND payload->>'orderId' = $1`, v.OrderID).Scan(&obXmin, &obCustomer))
		require.Equal(t, orderXmin, obXmin)
		require.Equal(t, b.cid, obCustomer)
		// the event contract (dticket.events.v1.OrderCreated, strict: no unknown field) with what the waiting
		// room's carried projection needs: the event, the hold's expiry (and admissionJti, "" here: no queue)
		var created []byte
		var holdExp time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT o.payload, h.expires_at FROM outbox o JOIN hold h ON h.id = $2
            WHERE o.type = 'order.created' AND o.payload->>'orderId' = $1`, v.OrderID, holdID).Scan(&created, &holdExp))
		var oc eventsv1.OrderCreated
		require.NoError(t, protojson.Unmarshal(created, &oc), string(created))
		require.Equal(t, s.EventID, oc.GetEventId())
		require.Empty(t, oc.GetAdmissionJti())
		require.True(t, holdExp.Equal(oc.GetHoldExpiresAt().AsTime()), "%v vs %v", holdExp, oc.GetHoldExpiresAt().AsTime())
		var idXmin, idStatus string
		var idCode int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT xmin::text, status, response_status FROM idempotency_key
            WHERE scope = $1 AND key = 'key-201'`, "customer:"+b.cid).Scan(&idXmin, &idStatus, &idCode))
		require.Equal(t, orderXmin, idXmin)
		require.Equal(t, "COMPLETED", idStatus)
		require.Equal(t, 201, idCode)
		require.Equal(t, 2, e.count(t, `SELECT count(*) FROM order_item WHERE order_id = $1`, v.OrderID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM order_status_history
            WHERE order_id = $1 AND from_status IS NULL AND to_status = 'PENDING_PAYMENT'`, v.OrderID))
		require.Equal(t, 2, e.held(t, s.TTID))

		// GET answers the same view
		g := e.do(http.MethodGet, "/v1/me/orders/"+v.OrderID, map[string]string{"Authorization": b.auth})
		require.Equal(t, 200, g.Code)
		require.JSONEq(t, r.Body.String(), g.Body.String())
	})

	t.Run("TestCreateOrderSeats", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{Seats: 4})
		b := e.buyer(t)
		r := e.create(b, "k", fmt.Sprintf(`{"showId":%q,"seats":[%q,%q,%q]}`, s.ShowID, s.Seats[1], s.Seats[0], s.Seats[1]))
		require.Equal(t, 201, r.Code, r.Body.String())
		v := viewOf(t, r)
		require.Len(t, v.Items, 2) // duplicates deduped
		labels := []string{*v.Items[0].SeatLabel, *v.Items[1].SeatLabel}
		require.ElementsMatch(t, []string{"A-1", "A-2"}, labels)
		require.Equal(t, "1800000", v.Pricing.Total)
		g := e.do(http.MethodGet, "/v1/me/orders/"+v.OrderID, map[string]string{"Authorization": b.auth})
		require.JSONEq(t, r.Body.String(), g.Body.String())
	})

	t.Run("TestCreateOrderReplaySameKey", func(t *testing.T) {
		b := e.buyer(t)
		first := e.create(b, "same", gaBody(e.show, 1))
		require.Equal(t, 201, first.Code, first.Body.String())
		again := e.create(b, "same", gaBody(e.show, 1))
		require.Equal(t, 201, again.Code)
		require.Equal(t, "true", again.Header().Get("Idempotent-Replayed"))
		require.JSONEq(t, first.Body.String(), again.Body.String())
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE customer_id = $1`, b.cid))
		// another body under the same key
		other := e.create(b, "same", gaBody(e.show, 2))
		require.Equal(t, 422, other.Code)
		require.Equal(t, "IDEMPOTENCY_KEY_REUSED", errOf(t, other).Error.Code)
	})

	t.Run("TestCreateOrderOtherKeyActiveExists", func(t *testing.T) {
		b := e.buyer(t)
		first := e.create(b, "tab-1", gaBody(e.show, 1))
		require.Equal(t, 201, first.Code, first.Body.String())
		r := e.create(b, "tab-2", gaBody(e.show, 1))
		require.Equal(t, 409, r.Code, r.Body.String())
		eb := errOf(t, r)
		require.Equal(t, "ACTIVE_ORDER_EXISTS", eb.Error.Code)
		require.Equal(t, viewOf(t, first).OrderID, eb.Error.Details["orderId"])
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE customer_id = $1`, b.cid))
	})

	t.Run("TestCreateOrderLostIdempotencyRow", func(t *testing.T) {
		b := e.buyer(t)
		first := e.create(b, "lost", gaBody(e.show, 1))
		require.Equal(t, 201, first.Code, first.Body.String())
		id := viewOf(t, first).OrderID
		_, err := e.pool.Exec(bg, `DELETE FROM idempotency_key WHERE scope = $1`, "customer:"+b.cid)
		require.NoError(t, err)
		// hold still ACTIVE: CreateHold answers ACTIVE_ORDER_EXISTS with our own deterministic id → 200
		r := e.create(b, "lost", gaBody(e.show, 1))
		require.Equal(t, 200, r.Code, r.Body.String())
		require.JSONEq(t, first.Body.String(), r.Body.String())
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM idempotency_key WHERE scope = $1 AND status = 'COMPLETED'
            AND response_status = 200`, "customer:"+b.cid))

		// hold no longer ACTIVE (order cancelled): the hold INSERT hits hold.order_id UNIQUE (23505) → 200
		require.Equal(t, 200, e.cancel(b, id, "c1").Code)
		_, err = e.pool.Exec(bg, `DELETE FROM idempotency_key WHERE scope = $1`, "customer:"+b.cid)
		require.NoError(t, err)
		held := e.held(t, e.show.TTID)
		r = e.create(b, "lost", gaBody(e.show, 1))
		require.Equal(t, 200, r.Code, r.Body.String())
		v := viewOf(t, r)
		require.Equal(t, id, v.OrderID)
		require.Equal(t, "CANCELLED", v.Status)
		require.Equal(t, held, e.held(t, e.show.TTID)) // nothing held again
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE customer_id = $1`, b.cid))
	})

	t.Run("TestCreateOrderOrphanHold", func(t *testing.T) {
		// a hold carrying our deterministic order id without its order row (never written by orders):
		// 409 ACTIVE_ORDER_EXISTS {orderId}, not 500
		b := e.buyer(t)
		id := OrderID(b.cid, "orphan")
		_, err := e.pool.Exec(bg, `INSERT INTO hold (order_id, show_id, customer_id, expires_at, total_qty)
            VALUES ($1, $2, $3, now() + interval '10 minutes', 1)`, id, e.show.ShowID, b.cid)
		require.NoError(t, err)
		defer func() {
			_, err := e.pool.Exec(bg, `DELETE FROM hold WHERE order_id = $1`, id)
			require.NoError(t, err)
		}()
		r := e.create(b, "orphan", gaBody(e.show, 1))
		require.Equal(t, 409, r.Code, r.Body.String())
		eb := errOf(t, r)
		require.Equal(t, "ACTIVE_ORDER_EXISTS", eb.Error.Code)
		require.Equal(t, id, eb.Error.Details["orderId"])
	})

	t.Run("TestCreateOrderSalesClosed", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		cancelShowRows(t, e.pool, s.ShowID)
		b := e.buyer(t)
		r := e.create(b, "k", gaBody(s, 1))
		require.Equal(t, 409, r.Code, r.Body.String())
		require.Equal(t, "SALES_CLOSED", errOf(t, r).Error.Code)
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM hold WHERE customer_id = $1`, b.cid))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM orders WHERE customer_id = $1`, b.cid))
		// unknown show: the same answer
		r = e.create(b, "k2", gaBody(seededShow{ShowID: uuid.NewString(), TTID: s.TTID}, 1))
		require.Equal(t, 409, r.Code, r.Body.String())
		require.Equal(t, "SALES_CLOSED", errOf(t, r).Error.Code)
	})

	t.Run("TestCreateOrderRollbackLeavesNothing", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{Seats: 3})
		a, b := e.buyer(t), e.buyer(t)
		r := e.create(a, "k", fmt.Sprintf(`{"showId":%q,"seats":[%q]}`, s.ShowID, s.Seats[0]))
		require.Equal(t, 201, r.Code, r.Body.String())
		// b wants a free seat, a taken one, and GA tickets: all or nothing
		r = e.create(b, "k", fmt.Sprintf(`{"showId":%q,"seats":[%q,%q],"items":[{"ticketTypeId":%q,"qty":2}]}`,
			s.ShowID, s.Seats[1], s.Seats[0], s.TTID))
		require.Equal(t, 409, r.Code, r.Body.String())
		eb := errOf(t, r)
		require.Equal(t, "SEAT_UNAVAILABLE", eb.Error.Code)
		require.Equal(t, []any{s.Seats[0]}, eb.Error.Details["unavailableSeatIds"])
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM hold WHERE customer_id = $1`, b.cid))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM orders WHERE customer_id = $1`, b.cid))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM job WHERE payload->>'orderId' = $1`, OrderID(b.cid, "k")))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM outbox WHERE payload->>'customerId' = $1`, b.cid))
		require.Equal(t, 0, e.count(t, `SELECT coalesce(sum(held_qty), 0) FROM customer_show_quota WHERE customer_id = $1`, b.cid))
		require.Equal(t, 0, e.held(t, s.TTID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM show_seat WHERE id = $1 AND status = 'available'`, s.Seats[1]))
		// the 4xx is recorded for the key (07 §4.1)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM idempotency_key WHERE scope = $1 AND status = 'COMPLETED'
            AND response_status = 409`, "customer:"+b.cid))
	})

	t.Run("TestCreateOrderValidation", func(t *testing.T) {
		b := e.buyer(t)
		tt := e.show.TTID
		for name, body := range map[string]string{
			"unknown field":     fmt.Sprintf(`{"showId":%q,"items":[{"ticketTypeId":%q,"qty":1}],"promoCode":"X"}`, e.show.ShowID, tt),
			"unknown item key":  fmt.Sprintf(`{"showId":%q,"items":[{"ticketTypeId":%q,"qty":1,"x":1}]}`, e.show.ShowID, tt),
			"no items or seats": fmt.Sprintf(`{"showId":%q}`, e.show.ShowID),
			"empty lists":       fmt.Sprintf(`{"showId":%q,"items":[],"seats":[]}`, e.show.ShowID),
			"qty 0":             fmt.Sprintf(`{"showId":%q,"items":[{"ticketTypeId":%q,"qty":0}]}`, e.show.ShowID, tt),
			"qty 51":            fmt.Sprintf(`{"showId":%q,"items":[{"ticketTypeId":%q,"qty":51}]}`, e.show.ShowID, tt),
			"bad show id":       `{"showId":"nope","items":[]}`,
			"bad ticket type":   fmt.Sprintf(`{"showId":%q,"items":[{"ticketTypeId":"x","qty":1}]}`, e.show.ShowID),
			"bad seat id":       fmt.Sprintf(`{"showId":%q,"seats":["x"]}`, e.show.ShowID),
			"not json":          `{`,
			"trailing data":     fmt.Sprintf(`{"showId":%q,"seats":[%q]} {}`, e.show.ShowID, uuid.NewString()),
			"too many items":    fmt.Sprintf(`{"showId":%q,"items":[%s]}`, e.show.ShowID, repeat(fmt.Sprintf(`{"ticketTypeId":%q,"qty":1}`, tt), 21)),
			"too many seats":    fmt.Sprintf(`{"showId":%q,"seats":[%s]}`, e.show.ShowID, repeat(strconv.Quote(uuid.NewString()), 51)),
		} {
			r := e.create(b, "v-"+name, body)
			require.Equal(t, 400, r.Code, "%s: %s", name, r.Body.String())
			require.Equal(t, "VALIDATION_FAILED", errOf(t, r).Error.Code, name)
		}
		r := e.doBody(http.MethodPost, "/v1/me/orders", gaBody(e.show, 1), map[string]string{"Authorization": b.auth})
		require.Equal(t, 400, r.Code)
		require.Equal(t, "IDEMPOTENCY_KEY_REQUIRED", errOf(t, r).Error.Code)
	})

	t.Run("TestCreateOrderBusy", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		tx, err := e.pool.Begin(bg)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(bg) }()
		_, err = tx.Exec(bg, `SELECT 1 FROM ticket_type WHERE id = $1 FOR UPDATE`, s.TTID)
		require.NoError(t, err)
		b := e.buyer(t)
		r := e.create(b, "k", gaBody(s, 1))
		require.Equal(t, 503, r.Code, r.Body.String())
		require.Equal(t, "INVENTORY_BUSY", errOf(t, r).Error.Code)
		require.Equal(t, "1", r.Header().Get("Retry-After"))
		require.NoError(t, tx.Rollback(bg))
		// a 5xx releases the key: the retry runs again
		r = e.create(b, "k", gaBody(s, 1))
		require.Equal(t, 201, r.Code, r.Body.String())
	})

	t.Run("TestCancelOrder", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{Seats: 2})
		b := e.buyer(t)
		r := e.create(b, "k", fmt.Sprintf(`{"showId":%q,"seats":[%q],"items":[{"ticketTypeId":%q,"qty":2}]}`,
			s.ShowID, s.Seats[0], s.TTID))
		require.Equal(t, 201, r.Code, r.Body.String())
		id := viewOf(t, r).OrderID
		require.Equal(t, 2, e.held(t, s.TTID))

		c := e.cancel(b, id, "cancel-1")
		require.Equal(t, 200, c.Code, c.Body.String())
		v := viewOf(t, c)
		require.Equal(t, "CANCELLED", v.Status)
		require.Equal(t, id, v.OrderID)
		require.Equal(t, 0, e.held(t, s.TTID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM show_seat WHERE id = $1 AND status = 'available'`, s.Seats[0]))
		require.Equal(t, 0, e.count(t, `SELECT held_qty FROM customer_show_quota WHERE customer_id = $1`, b.cid))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM hold WHERE order_id = $1 AND status = 'RELEASED'
            AND end_reason = 'CUSTOMER_CANCEL'`, id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM order_status_history WHERE order_id = $1
            AND from_status = 'PENDING_PAYMENT' AND to_status = 'CANCELLED' AND reason = 'CUSTOMER_CANCEL' AND actor_type = 'CUSTOMER'`, id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE id = $1 AND cancelled_at IS NOT NULL AND version = 1`, id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.cancelled' AND payload->>'orderId' = $1
            AND payload->>'customerId' = $2 AND payload->>'showId' = $3`, id, b.cid, s.ShowID))

		// cancelling again (new key): same view, nothing changes
		again := e.cancel(b, id, "cancel-2")
		require.Equal(t, 200, again.Code, again.Body.String())
		require.JSONEq(t, c.Body.String(), again.Body.String())
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM order_status_history WHERE order_id = $1 AND to_status = 'CANCELLED'`, id))
		// same key: replay
		rep := e.cancel(b, id, "cancel-1")
		require.Equal(t, 200, rep.Code)
		require.Equal(t, "true", rep.Header().Get("Idempotent-Replayed"))
		// after cancelling, a new order for the show is possible
		require.Equal(t, 201, e.create(b, "k-new", gaBody(s, 1)).Code)

		// PAID / EXPIRED → 409 ORDER_NOT_CANCELLABLE
		for _, st := range []string{"PAID", "EXPIRED"} {
			o := e.buyer(t)
			r := e.create(o, "k", gaBody(s, 1))
			require.Equal(t, 201, r.Code, r.Body.String())
			oid := viewOf(t, r).OrderID
			_, err := e.pool.Exec(bg, `UPDATE orders SET status = $2::order_status WHERE id = $1`, oid, st)
			require.NoError(t, err)
			c := e.cancel(o, oid, "c")
			require.Equal(t, 409, c.Code, c.Body.String())
			eb := errOf(t, c)
			require.Equal(t, "ORDER_NOT_PENDING", eb.Error.Code)
			require.Equal(t, st, eb.Error.Details["status"])
			require.Equal(t, 1, e.count(t, `SELECT count(*) FROM hold WHERE order_id = $1 AND status = 'ACTIVE'`, oid))
			// undo the shortcut (a PAID order without sold tickets breaks invariant I3)
			_, err = e.pool.Exec(bg, `UPDATE orders SET status = 'PENDING_PAYMENT' WHERE id = $1`, oid)
			require.NoError(t, err)
		}
		// cancel needs a key
		nokey := e.doBody(http.MethodPost, "/v1/me/orders/"+id+"/cancel", "", map[string]string{"Authorization": b.auth})
		require.Equal(t, 400, nokey.Code)
	})

	t.Run("TestCancelAfterShowCancelled", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		b := e.buyer(t)
		r := e.create(b, "k", gaBody(s, 1))
		require.Equal(t, 201, r.Code, r.Body.String())
		cancelShowRows(t, e.pool, s.ShowID)
		c := e.cancel(b, viewOf(t, r).OrderID, "c")
		require.Equal(t, 200, c.Code, c.Body.String())
		require.Equal(t, "CANCELLED", viewOf(t, c).Status)
	})

	t.Run("TestGetOtherCustomer404", func(t *testing.T) {
		a, b := e.buyer(t), e.buyer(t)
		r := e.create(a, "k", gaBody(e.show, 1))
		require.Equal(t, 201, r.Code, r.Body.String())
		id := viewOf(t, r).OrderID
		for _, url := range []string{"/v1/me/orders/" + id, "/v1/me/orders/" + uuid.NewString(), "/v1/me/orders/not-a-uuid"} {
			g := e.do(http.MethodGet, url, map[string]string{"Authorization": b.auth})
			require.Equal(t, 404, g.Code, url)
			require.Equal(t, "ORDER_NOT_FOUND", errOf(t, g).Error.Code)
		}
		c := e.cancel(b, id, "k")
		require.Equal(t, 404, c.Code, c.Body.String())
		require.Equal(t, "ORDER_NOT_FOUND", errOf(t, c).Error.Code)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE id = $1 AND status = 'PENDING_PAYMENT'`, id))
	})

	t.Run("TestCreateOrderConcurrent", func(t *testing.T) {
		s := seedShow(t, e.pool, showOpts{})
		// same key from two tabs at once, and other keys at once: exactly one order, one hold
		b := e.buyer(t)
		const n = 8
		res := make([]*httptest.ResponseRecorder, n)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range res {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				key := "same"
				if i%2 == 1 {
					key = fmt.Sprintf("other-%d", i)
				}
				res[i] = e.create(b, key, gaBody(s, 1))
			}()
		}
		close(start)
		wg.Wait()
		created := 0
		for _, r := range res {
			switch r.Code {
			case 201, 200:
				created++
				_ = viewOf(t, r)
			case 409:
				code := errOf(t, r).Error.Code
				require.Contains(t, []string{"ACTIVE_ORDER_EXISTS", "IDEMPOTENCY_IN_PROGRESS"}, code, r.Body.String())
			default:
				t.Fatalf("unexpected %d %s", r.Code, r.Body.String())
			}
		}
		require.GreaterOrEqual(t, created, 1)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE customer_id = $1`, b.cid))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM hold WHERE customer_id = $1`, b.cid))
		require.Equal(t, 1, e.held(t, s.TTID))
	})

	t.Run("TestBlockedCustomer403", func(t *testing.T) {
		b := e.buyer(t)
		e.blocked.Store(b.cid, true)
		r := e.create(b, "k", gaBody(e.show, 1))
		require.Equal(t, 403, r.Code, r.Body.String())
		require.Equal(t, "ACCOUNT_BLOCKED", errOf(t, r).Error.Code)

		// phone not verified (or no customer row at all) → 403 PHONE_NOT_VERIFIED, nothing held
		u := e.buyer(t)
		_, err := e.pool.Exec(bg, `UPDATE identity.customer SET phone_verified_at = NULL WHERE id = $1`, u.cid)
		require.NoError(t, err)
		ghost := e.token(t, uuid.NewString())
		for _, by := range []buyerT{u, ghost} {
			r := e.create(by, "k", gaBody(e.show, 1))
			require.Equal(t, 403, r.Code, r.Body.String())
			require.Equal(t, "PHONE_NOT_VERIFIED", errOf(t, r).Error.Code)
			require.Equal(t, 0, e.count(t, `SELECT count(*) FROM hold WHERE customer_id = $1`, by.cid))
		}

		// blocked in PG while the blocklist cache / Redis marker does not say so yet (the 1 s window, or the
		// marker lost): the customer row is the authority, and the answer is ACCOUNT_BLOCKED, not "verify your
		// phone" (SEC-20 got PHONE_NOT_VERIFIED, which sends the buyer to the phone step)
		l := e.buyer(t)
		_, err = e.pool.Exec(bg, `UPDATE identity.customer SET status = 'locked' WHERE id = $1`, l.cid)
		require.NoError(t, err)
		r = e.create(l, "k", gaBody(e.show, 1))
		require.Equal(t, 403, r.Code, r.Body.String())
		require.Equal(t, "ACCOUNT_BLOCKED", errOf(t, r).Error.Code)
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM hold WHERE customer_id = $1`, l.cid))
	})
}

func checkInvariants(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	tx, err := pool.BeginTx(bg, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(bg) }()
	v, err := inventory.CheckInvariants(bg, tx)
	require.NoError(t, err)
	require.Empty(t, v)
}

func repeat(s string, n int) string {
	out := s
	for i := 1; i < n; i++ {
		out += "," + s
	}
	return out
}
