package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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
        oi.unit_price, tt.zone_code
      FROM order_item oi JOIN ticket_type tt ON tt.id = oi.ticket_type_id
      WHERE oi.order_id = $1 AND oi.status = 'ACTIVE' ORDER BY oi.created_at, oi.id`, orderID)
	if err != nil {
		return nil, err
	}
	s.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (snapshotItem, error) {
		var it snapshotItem
		var seatID, seat, zone *string
		var price int64
		err := r.Scan(&it.OrderItemID, &it.TicketTypeID, &it.TicketTypeName, &seatID, &seat, &price, &zone)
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

// AdoptLegacyTicketJobs hands to ticketing the tickets.issue jobs that are still in the legacy job table (an
// api older than the ticketing extraction, still running during a rolling deploy, queued them after
// migration 00019 moved the rest) and gives a snapshot to the moved jobs whose order ticketing has none of
// (00019 moves job rows only: snapshots are built here, from the order's rows). Each order in its own tx:
// snapshot (ON CONFLICT DO NOTHING), order_state from the order's status (only when ticketing has none),
// the job in ticketing.job (dedupe key kept), the legacy row done. It reads and writes both schemas as the
// owner role: a transitional bridge of the monolith, removed with the in-process fallbacks (Task 17).
// Idempotent; returns the orders handled.
func AdoptLegacyTicketJobs(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) (int, error) {
	rows, err := pool.Query(ctx, `SELECT DISTINCT payload->>'orderId' FROM (
        SELECT payload FROM public.job WHERE queue = $1 AND done_at IS NULL
        UNION ALL
        SELECT j.payload FROM ticketing.job j WHERE j.queue = $1 AND j.done_at IS NULL
          AND NOT EXISTS (SELECT 1 FROM ticketing.order_snapshot s WHERE s.order_id = (j.payload->>'orderId')::uuid)
      ) p LIMIT 500`, tickets.QueueIssue)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[*string])
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		if id == nil || *id == "" {
			continue
		}
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return adoptOne(ctx, tx, *id) }); err != nil {
			log.Error("tickets: legacy job adoption failed", "orderId", *id, "err", err)
			if ctx.Err() == nil {
				giveUp(ctx, pool, log, *id, err)
			}
			continue
		}
		n++
	}
	if n > 0 {
		log.Warn("tickets: legacy tickets.issue jobs handed to ticketing", "orders", n)
	}
	return n, nil
}

// adoptTries bounds the adoption of one order's legacy job: each failed try counts an attempt on its job rows
// (both tables); at adoptTries the rows are marked done with the error, logged, and never picked again. An
// order that does not exist (a job whose order was never committed, a typo in a hand-made row) is given up
// at once.
const adoptTries = 5

// giveUp counts a failed adoption on the order's pending tickets.issue rows and ends them once they reached
// adoptTries (at once when the order does not exist).
func giveUp(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, orderID string, cause error) {
	limit := adoptTries
	if errors.Is(cause, orders.ErrNotFound) {
		limit = 0
	}
	for t, extra := range map[string]string{"public.job": "",
		// a moved job with a snapshot is ticketing's to run, not the adoption's
		"ticketing.job": ` AND NOT EXISTS (SELECT 1 FROM ticketing.order_snapshot s WHERE s.order_id::text = $2)`} {
		var ended int
		err := pool.QueryRow(ctx, `WITH u AS (UPDATE `+t+` SET attempts = attempts + 1, last_error = left($3, 500),
              done_at = CASE WHEN attempts + 1 >= $4 THEN now() END
            WHERE queue = $1 AND done_at IS NULL AND payload->>'orderId' = $2`+extra+`
            RETURNING done_at)
          SELECT count(*) FILTER (WHERE done_at IS NOT NULL) FROM u`, tickets.QueueIssue, orderID, "adoption: "+cause.Error(), limit).Scan(&ended)
		if err != nil {
			log.Error("tickets: legacy job adoption: count the failure", "orderId", orderID, "err", err)
			continue
		}
		if ended > 0 {
			log.Error("tickets: legacy tickets.issue job given up", "alert", "P1", "orderId", orderID, "table", t, "err", cause)
		}
	}
}

func adoptOne(ctx context.Context, tx pgx.Tx, orderID string) error {
	o, err := orders.LockOrder(ctx, tx, orderID)
	if err != nil {
		return err
	}
	snap, err := readSnapshot(ctx, tx, o.ID)
	if err != nil {
		return err
	}
	b, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ticketing.order_snapshot (order_id, payload) VALUES ($1, $2) ON CONFLICT (order_id) DO NOTHING`,
		o.ID, string(b)); err != nil {
		return err
	}
	// version_seq 0: any order event the consumer applies later is newer
	if _, err := tx.Exec(ctx, `INSERT INTO ticketing.order_state (order_id, status, version_seq) VALUES ($1, $2, 0)
        ON CONFLICT (order_id) DO NOTHING`, o.ID, string(o.Status)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO ticketing.job (queue, dedupe_key, payload, run_at)
        SELECT queue, dedupe_key, payload, now() FROM public.job WHERE queue = $1 AND done_at IS NULL AND payload->>'orderId' = $2
        ON CONFLICT (dedupe_key) DO NOTHING`, tickets.QueueIssue, o.ID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE public.job SET done_at = now(), locked_until = NULL,
        last_error = 'moved to ticketing.job' WHERE queue = $1 AND done_at IS NULL AND payload->>'orderId' = $2`, tickets.QueueIssue, o.ID)
	return err
}
