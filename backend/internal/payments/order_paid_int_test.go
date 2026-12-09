//go:build int

package payments

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
)

// order.paid (the proto contract, decoded with protojson as ticketing does) carries the order snapshot read in
// the paying transaction: every field equals the order's rows (buyer e-mail from orders.buyer_email, not the
// account), and in TICKETING_MODE=service payments queues nothing of ticketing.
func TestOrderPaidCarriesSnapshot(t *testing.T) {
	e := startEnv(t)
	t.Cleanup(func() { e.healthy(t) })
	s := seedShow(t, e.pool, 100)
	o := e.newOrder(t, s, 2)
	_, err := e.pool.Exec(bg, `UPDATE orders SET buyer_email = 'Tickets@Example.com', buyer_name = 'Người mua' WHERE id = $1`, o.id)
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `UPDATE show SET name = 'Suất tối' WHERE id = $1`, s.ShowID)
	require.NoError(t, err)
	// the snapshot reads commerce's projection: catalog's next snapshot carries the show's name
	_, err = e.pool.Exec(bg, `UPDATE event SET state_version = state_version + 1 WHERE id = $1`, s.EventID)
	require.NoError(t, err)
	project(t, e.pool, s.EventID)
	a := e.attempt(t, o)
	out, err := e.svc.Apply(bg, success(a, SourceIPN))
	require.NoError(t, err)
	require.Equal(t, Applied, out)

	var raw []byte
	require.NoError(t, e.pool.QueryRow(bg, `SELECT payload FROM outbox WHERE type = 'order.paid' AND key = $1`, o.id).Scan(&raw))
	var ev eventsv1.OrderPaid
	require.NoError(t, protojson.Unmarshal(raw, &ev), string(raw)) // strict: every key is a field of the proto

	var code, cust, eventID, showID, email, name, title, showName, venue string
	var total int64
	var paidAt, startsAt time.Time
	require.NoError(t, e.pool.QueryRow(bg, `SELECT o.code, o.customer_id::text, o.event_id::text, o.show_id::text, o.buyer_email,
        o.buyer_name, o.total_amount, o.paid_at, e.title, s.name, s.starts_at, v.name
      FROM orders o JOIN show s ON s.id = o.show_id JOIN event e ON e.id = o.event_id JOIN venue v ON v.id = s.venue_id
      WHERE o.id = $1`, o.id).Scan(&code, &cust, &eventID, &showID, &email, &name, &total, &paidAt, &title, &showName, &startsAt, &venue))
	require.Equal(t, o.id, ev.OrderId)
	require.Equal(t, cust, ev.CustomerId)
	require.Equal(t, showID, ev.ShowId)
	require.Equal(t, eventID, ev.EventId)
	require.Equal(t, a.id, ev.PaidAttemptId)
	require.Equal(t, a.amount, ev.Total)
	require.False(t, ev.Late)

	sn := ev.Snapshot
	require.NotNil(t, sn)
	require.Equal(t, o.id, sn.OrderId)
	require.Equal(t, code, sn.OrderCode)
	require.Equal(t, cust, sn.CustomerId)
	require.Equal(t, eventID, sn.EventId)
	require.Equal(t, showID, sn.ShowId)
	require.Equal(t, "Tickets@Example.com", sn.BuyerEmail, "orders.buyer_email, not the account's "+o.b.cid+"@test.local")
	require.Equal(t, email, sn.BuyerEmail)
	require.NotEmpty(t, name)
	require.Empty(t, sn.BuyerName, "not sent: nothing in ticketing or the e-mail uses it (PII kept off the topic)")
	require.Equal(t, title, sn.EventTitle)
	require.Equal(t, showName, sn.ShowName)
	require.True(t, startsAt.Equal(sn.ShowStartsAt.AsTime()), "%v vs %v", startsAt, sn.ShowStartsAt.AsTime())
	require.True(t, paidAt.Equal(sn.PaidAt.AsTime()))
	require.Equal(t, venue, sn.VenueName)
	// from commerce's sale projection since Task 12: catalog's snapshot carries the venue's province
	require.Equal(t, "TP. Hồ Chí Minh", sn.VenueAddress, "province 79")
	require.Equal(t, total, sn.Total)

	type item struct {
		ID, TT, TTName    string
		Seat, Zone, Seat2 *string
		Price             int64
		SeqNo             int32
	}
	rows, err := e.pool.Query(bg, `SELECT oi.id::text, oi.ticket_type_id::text, tt.name, oi.seat_label, tt.zone_code,
        oi.show_seat_id::text, oi.unit_price, tt.seq_no
      FROM order_item oi JOIN ticket_type tt ON tt.id = oi.ticket_type_id WHERE oi.order_id = $1 ORDER BY oi.created_at, oi.id`, o.id)
	require.NoError(t, err)
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (item, error) {
		var it item
		return it, r.Scan(&it.ID, &it.TT, &it.TTName, &it.Seat, &it.Zone, &it.Seat2, &it.Price, &it.SeqNo)
	})
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Len(t, sn.Items, 2)
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	for i, it := range items {
		got := sn.Items[i]
		require.Equal(t, it.ID, got.OrderItemId)
		require.Equal(t, it.TT, got.TicketTypeId)
		require.Equal(t, it.TTName, got.TicketTypeName)
		require.Equal(t, str(it.Seat), got.SeatLabel)
		require.Equal(t, str(it.Zone), got.ZoneCode)
		require.Equal(t, str(it.Seat2), got.ShowSeatId)
		require.Equal(t, it.Price, got.UnitPrice)
		require.NotZero(t, it.SeqNo)
		require.Equal(t, it.SeqNo, got.TicketTypeNo, "ticket_type.seq_no: the QR's ticket type number")
	}

	// TICKETING_MODE=service: ticketing takes the order from Kafka; nothing of it in payments' tx
	require.Equal(t, 0, e.count(t, `SELECT count(*) FROM commerce.job WHERE queue = 'tickets.issue'`),
		"no tickets.issue in commerce's job table")
	require.Equal(t, 0, e.count(t, `SELECT count(*) FROM ticketing.job WHERE payload->>'orderId' = $1`, o.id))
	require.Equal(t, 0, e.count(t, `SELECT count(*) FROM ticketing.order_snapshot WHERE order_id = $1`, o.id))
}

// A sale projection without the event's display (a placeholder row: a command touched the event before its
// first snapshot) does not fail the payment: the order becomes PAID, order.paid carries empty display fields,
// and that is counted (dticket_order_snapshot_incomplete_total).
func TestOrderPaidWithoutProjectionDisplay(t *testing.T) {
	e := startEnv(t)
	t.Cleanup(func() { e.healthy(t) })
	s := seedShow(t, e.pool, 100)
	o := e.newOrder(t, s, 1)
	_, err := e.pool.Exec(bg, `UPDATE sale_event SET title = NULL WHERE id = $1`, s.EventID)
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `UPDATE sale_show SET venue_name = NULL, starts_at = NULL WHERE id = $1`, s.ShowID)
	require.NoError(t, err)
	before := IncompleteSnapshots()
	a := e.attempt(t, o)
	out, err := e.svc.Apply(bg, success(a, SourceIPN))
	require.NoError(t, err)
	require.Equal(t, Applied, out)
	var st string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT status::text FROM orders WHERE id = $1`, o.id).Scan(&st))
	require.Equal(t, "PAID", st)
	var raw []byte
	require.NoError(t, e.pool.QueryRow(bg, `SELECT payload FROM outbox WHERE type = 'order.paid' AND key = $1`, o.id).Scan(&raw))
	var ev eventsv1.OrderPaid
	require.NoError(t, protojson.Unmarshal(raw, &ev), string(raw))
	require.Empty(t, ev.Snapshot.EventTitle)
	require.Empty(t, ev.Snapshot.VenueName)
	require.Len(t, ev.Snapshot.Items, 1, "the order's own data is complete")
	require.GreaterOrEqual(t, IncompleteSnapshots(), before+1)
}
