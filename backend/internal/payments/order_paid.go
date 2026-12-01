package payments

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/platform/metrics"
	"github.com/dticket/backend/internal/tickets"
)

// orderPaid is the order.paid payload: the protojson of dticket.events.v1.OrderPaid (JSON names of its
// fields; amounts as decimal strings, orders.Money).
type orderPaid struct {
	OrderID       string         `json:"orderId"`
	CustomerID    string         `json:"customerId"`
	AdmissionJti  *string        `json:"admissionJti"`
	ShowID        string         `json:"showId"`
	EventID       string         `json:"eventId"`
	Total         orders.Money   `json:"total"`
	PaidAttemptID string         `json:"paidAttemptId"`
	Late          bool           `json:"late"`
	Snapshot      *orderSnapshot `json:"snapshot"`
}

// orderSnapshot is dticket.events.v1.OrderSnapshot: what ticketing issues and mails the tickets from.
type orderSnapshot struct {
	OrderID      string         `json:"orderId"`
	OrderCode    string         `json:"orderCode"`
	CustomerID   string         `json:"customerId"`
	EventID      string         `json:"eventId"`
	ShowID       string         `json:"showId"`
	BuyerEmail   string         `json:"buyerEmail,omitempty"`
	Items        []snapshotItem `json:"items"`
	PaidAt       *time.Time     `json:"paidAt,omitempty"`
	EventTitle   string         `json:"eventTitle"`
	ShowName     string         `json:"showName,omitempty"`
	ShowStartsAt time.Time      `json:"showStartsAt"`
	VenueName    string         `json:"venueName"`
	VenueAddress string         `json:"venueAddress,omitempty"`
	Total        orders.Money   `json:"total"`
}

type snapshotItem struct {
	OrderItemID    string       `json:"orderItemId"`
	TicketTypeID   string       `json:"ticketTypeId"`
	TicketTypeName string       `json:"ticketTypeName"`
	ShowSeatID     string       `json:"showSeatId,omitempty"`
	SeatLabel      string       `json:"seatLabel,omitempty"`
	UnitPrice      orders.Money `json:"unitPrice"`
	ZoneCode       string       `json:"zoneCode,omitempty"`
	// TicketTypeNo is ticket_type.seq_no: the ticket type's short number in its show, carried in the QR.
	TicketTypeNo int32 `json:"ticketTypeNo"`
}

// readSnapshot reads the order snapshot of orderID in tx: the order, the display of its event and show from
// commerce's sale projection (sale_event / sale_show: catalog's event-state snapshots; catalog's own tables
// are another service's since plan services-split Task 12), its live items with their ticket type names and
// zones (commerce's inventory rows carry catalog's definition columns). In the tx that makes the order PAID,
// after the total and paid_at are final. venue_address is the projection's (empty: catalog has no street
// address yet).
func readSnapshot(ctx context.Context, tx pgx.Tx, orderID string) (*orderSnapshot, error) {
	s := &orderSnapshot{}
	var email, showName, title, venue, address *string
	var starts *time.Time
	var total int64
	if err := tx.QueryRow(ctx, `SELECT o.id::text, o.code, o.customer_id::text, o.event_id::text, o.show_id::text,
        o.buyer_email, o.paid_at, o.total_amount, e.title, s.name, s.starts_at, s.venue_name, s.venue_address
      FROM orders o LEFT JOIN sale_show s ON s.id = o.show_id LEFT JOIN sale_event e ON e.id = o.event_id
      WHERE o.id = $1`, orderID).Scan(&s.OrderID, &s.OrderCode, &s.CustomerID, &s.EventID, &s.ShowID, &email,
		&s.PaidAt, &total, &title, &showName, &starts, &venue, &address); err != nil {
		return nil, fmt.Errorf("order snapshot: %w", err)
	}
	if title == nil || starts == nil || venue == nil {
		// a placeholder row (a command's, before the event's first snapshot), or none: the projection has no
		// display yet. The payment goes on (failing it would loop the IPN); the ticket shows what is known.
		registerSnapshotMetrics()
		incompleteSnapshots.Add(1)
		slog.Default().Warn("order.paid snapshot without the event's display (no sale projection yet), sent with empty fields",
			"orderId", s.OrderID, "showId", s.ShowID, "eventId", s.EventID)
	}
	s.BuyerEmail, s.ShowName = deref(email), deref(showName)
	s.EventTitle, s.VenueName, s.VenueAddress = deref(title), deref(venue), deref(address)
	if starts != nil {
		s.ShowStartsAt = *starts
	}
	s.Total = orders.Money(total)
	s.ShowStartsAt = s.ShowStartsAt.UTC()
	if s.PaidAt != nil {
		t := s.PaidAt.UTC()
		s.PaidAt = &t
	}
	rows, err := tx.Query(ctx, `SELECT oi.id::text, oi.ticket_type_id::text, tt.name, oi.show_seat_id::text, oi.seat_label,
        oi.unit_price, tt.zone_code, tt.seq_no
      FROM order_item oi JOIN ticket_type tt ON tt.id = oi.ticket_type_id
      WHERE oi.order_id = $1 AND oi.status = 'ACTIVE' ORDER BY oi.created_at, oi.id`, orderID)
	if err != nil {
		return nil, err
	}
	s.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (snapshotItem, error) {
		var it snapshotItem
		var seatID, seat, zone *string
		var price int64
		err := r.Scan(&it.OrderItemID, &it.TicketTypeID, &it.TicketTypeName, &seatID, &seat, &price, &zone, &it.TicketTypeNo)
		it.ShowSeatID, it.SeatLabel, it.ZoneCode, it.UnitPrice = deref(seatID), deref(seat), deref(zone), orders.Money(price)
		return it, err
	})
	return s, err
}

// incompleteSnapshots counts order.paid snapshots sent without the event's display
// (dticket_order_snapshot_incomplete_total).
var (
	incompleteSnapshots atomic.Int64
	snapshotMetricsOnce sync.Once
)

func registerSnapshotMetrics() {
	snapshotMetricsOnce.Do(func() {
		metrics.CounterFunc("dticket_order_snapshot_incomplete_total",
			"order.paid snapshots sent without the event / show display: commerce's sale projection had none yet.",
			func() float64 { return float64(incompleteSnapshots.Load()) })
	})
}

// IncompleteSnapshots is the value of dticket_order_snapshot_incomplete_total (tests).
func IncompleteSnapshots() int64 { return incompleteSnapshots.Load() }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ticketsInProcess hands the paid order to ticketing in tx (tickets.AcceptInProcess: snapshot, state PAID at
// the seq of order.paid outbox row id, the tickets.issue job), so the tickets do not wait for Kafka.
func (s *Service) ticketsInProcess(ctx context.Context, tx pgx.Tx, id string, snap *orderSnapshot) error {
	var seq int64
	if err := tx.QueryRow(ctx, `SELECT seq FROM outbox WHERE id = $1`, id).Scan(&seq); err != nil {
		return err
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	// payments' outbox is commerce's (search_path commerce): the relay sends it with dt-seq-src "commerce"
	return tickets.AcceptInProcess(ctx, tx, b, tickets.Version{Src: "commerce", Seq: seq}, s.now())
}
