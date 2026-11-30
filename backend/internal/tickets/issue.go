package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/outbox"
)

// QueueIssue is the job that issues the tickets of a paid order.
const QueueIssue = "tickets.issue"

// TypeIssued is the outbox type of the event HandleIssue writes once per order (topic
// dticket.ticketing.ticket.v1, key orderId).
const TypeIssued = "tickets.issued"

// codeTries bounds the retries on a ticket code collision (50 bits: a collision is already very unlikely).
const codeTries = 8

type issueJob struct {
	OrderID string `json:"orderId"`
}

// errNotYet: the job ran without its order's snapshot or state. Every live path (the order consumer, the
// in-process hand-over) writes them in the job's transaction, and migration 00028 adopted the legacy jobs, so
// this is a job that could not be adopted (alert P1, logged on each run). The runner retries it with backoff.
var errNotYet = errors.New("tickets.issue: order snapshot not received yet")

// IssuedHook runs in HandleIssue's transaction with the tickets.issued event, when the tickets were created
// by this run (TICKETING_MODE=inprocess with NOTIFICATION_MODE=inprocess: the monolith queues the e-mail
// without waiting for Kafka). It must be idempotent: the Kafka consumer of the event may run it again.
type IssuedHook func(ctx context.Context, tx pgx.Tx, ev *eventsv1.TicketsIssued) error

// Service runs tickets.issue on a pool whose search_path is the ticketing schema.
type Service struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	now  func() time.Time
	// OnIssued, when set, runs with each new tickets.issued (IssuedHook). Set before Register.
	OnIssued IssuedHook
}

func NewService(pool *pgxpool.Pool, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{pool: pool, log: log, now: time.Now}
}

// Register adds the tickets.issue handler.
func (s *Service) Register(r *jobs.Runner) { r.Handle(QueueIssue, s.HandleIssue, time.Minute, 4) }

// HandleIssue, in one tx under the order_state row lock, reading only ticketing's own tables (order_state,
// order_snapshot, ticket; no join, nothing of commerce): an order whose state is not PAID / FULFILLED is
// left alone (refunded or cancelled before the job ran: no tickets); else one ticket per snapshot item is
// created once (ON CONFLICT on order_item_id), and when this run created them it writes tickets.issued
// (outbox, key orderId) with what the ticket e-mail shows. Idempotent: a re-run, or a second runner (the
// in-process one during a switch), finds the tickets and writes nothing, so there is one tickets.issued per
// order.
func (s *Service) HandleIssue(ctx context.Context, payload json.RawMessage) error {
	var j issueJob
	if err := json.Unmarshal(payload, &j); err != nil || j.OrderID == "" {
		s.log.Error("tickets.issue: bad payload", "payload", string(payload))
		return nil
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.issue(ctx, tx, j.OrderID) })
}

// lockOrderState reads the order's ticketing state FOR UPDATE: the row lock of the tickets.issued key
// (orderId), taken before the outbox insert (per-key order, TestOutboxAddAfterLock).
func lockOrderState(ctx context.Context, tx pgx.Tx, orderID string) (status string, err error) {
	err = tx.QueryRow(ctx, `SELECT status FROM order_state WHERE order_id = $1 FOR UPDATE`, orderID).Scan(&status)
	return status, err
}

func (s *Service) issue(ctx context.Context, tx pgx.Tx, orderID string) error {
	status, err := lockOrderState(ctx, tx, orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		// every live path writes the state with the job: only a legacy job 00028 could not adopt gets here
		s.log.Error("tickets.issue: no order state, paid order without tickets; retried", "alert", "P1", "orderId", orderID)
		return errNotYet
	}
	if err != nil {
		return err
	}
	if !issuable(status) {
		return nil
	}
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT payload FROM order_snapshot WHERE order_id = $1`, orderID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		s.log.Error("tickets.issue: no order snapshot, paid order without tickets; retried", "alert", "P1", "orderId", orderID)
		return errNotYet
	}
	if err != nil {
		return err
	}
	var snap eventsv1.OrderSnapshot
	if err := unmarshal.Unmarshal(raw, &snap); err != nil {
		s.log.Error("tickets.issue: undecodable snapshot", "orderId", orderID, "err", err)
		return nil // never retried: it cannot succeed
	}
	created := 0
	for _, it := range snap.GetItems() {
		ok, err := s.issueOne(ctx, tx, &snap, it.GetOrderItemId())
		if err != nil {
			return err
		}
		if ok {
			created++
		}
	}
	if created == 0 {
		return nil // issued by an earlier run (its tickets.issued went out with it), or no items
	}
	ev, err := s.issued(ctx, tx, &snap)
	if err != nil {
		return err
	}
	if err := outbox.Add(ctx, tx, "tickets", orderID, "tickets.issued", ev); err != nil {
		return err
	}
	if s.OnIssued == nil {
		return nil
	}
	// the hook gets the event as a consumer decodes it from the record
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	var pe eventsv1.TicketsIssued
	if err := unmarshal.Unmarshal(b, &pe); err != nil {
		return fmt.Errorf("tickets.issue: event: %w", err)
	}
	return s.OnIssued(ctx, tx, &pe)
}

// issueOne creates the ticket of an order item unless it exists (true when this call created it); a code
// collision (the insert did nothing and no ticket of the item exists) retries with a new code.
func (s *Service) issueOne(ctx context.Context, tx pgx.Tx, snap *eventsv1.OrderSnapshot, itemID string) (bool, error) {
	for range codeTries {
		code, err := NewCode()
		if err != nil {
			return false, err
		}
		// a conflict on order_item_id (issued) or on code (a collision): told apart below
		tag, err := tx.Exec(ctx, `INSERT INTO ticket (order_id, order_item_id, event_id, show_id, code) VALUES ($1, $2, $3, $4, $5)
            ON CONFLICT DO NOTHING`, snap.GetOrderId(), itemID, snap.GetEventId(), snap.GetShowId(), code)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() == 1 {
			return true, nil
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ticket WHERE order_item_id = $1)`, itemID).Scan(&exists); err != nil {
			return false, err
		}
		if exists {
			return false, nil
		}
	}
	return false, fmt.Errorf("tickets.issue: no free ticket code after %d tries", codeTries)
}

// issuedPayload is the tickets.issued payload (the protojson of dticket.events.v1.TicketsIssued: field names
// are its JSON names; int64 as a decimal string).
type issuedPayload struct {
	OrderID      string         `json:"orderId"`
	CustomerID   string         `json:"customerId"`
	TicketIDs    []string       `json:"ticketIds"`
	EventID      string         `json:"eventId"`
	ShowID       string         `json:"showId"`
	BuyerEmail   string         `json:"buyerEmail,omitempty"`
	OrderCode    string         `json:"orderCode"`
	EventTitle   string         `json:"eventTitle"`
	ShowName     string         `json:"showName,omitempty"`
	ShowStartsAt *time.Time     `json:"showStartsAt,omitempty"`
	VenueName    string         `json:"venueName"`
	VenueAddress string         `json:"venueAddress,omitempty"`
	Total        string         `json:"total"`
	Tickets      []issuedTicket `json:"tickets"`
}

type issuedTicket struct {
	TicketID       string `json:"ticketId"`
	OrderItemID    string `json:"orderItemId"`
	Code           string `json:"code"`
	TicketTypeName string `json:"ticketTypeName"`
	SeatLabel      string `json:"seatLabel,omitempty"`
	ZoneCode       string `json:"zoneCode,omitempty"`
}

// issued is the tickets.issued event of snap: its tickets in snapshot item order with their codes.
func (s *Service) issued(ctx context.Context, tx pgx.Tx, snap *eventsv1.OrderSnapshot) (issuedPayload, error) {
	ev := issuedPayload{OrderID: snap.GetOrderId(), CustomerID: snap.GetCustomerId(), EventID: snap.GetEventId(),
		ShowID: snap.GetShowId(), BuyerEmail: snap.GetBuyerEmail(), OrderCode: snap.GetOrderCode(),
		EventTitle: snap.GetEventTitle(), ShowName: snap.GetShowName(), VenueName: snap.GetVenueName(),
		VenueAddress: snap.GetVenueAddress(), Total: strconv.FormatInt(snap.GetTotal(), 10)}
	if snap.GetShowStartsAt() != nil {
		t := snap.GetShowStartsAt().AsTime().UTC()
		ev.ShowStartsAt = &t
	}
	rows, err := tx.Query(ctx, `SELECT id::text, order_item_id::text, code FROM ticket WHERE order_id = $1`, snap.GetOrderId())
	if err != nil {
		return ev, err
	}
	type tk struct{ id, code string }
	byItem := map[string]tk{}
	for rows.Next() {
		var id, item, code string
		if err := rows.Scan(&id, &item, &code); err != nil {
			rows.Close()
			return ev, err
		}
		byItem[item] = tk{id, code}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ev, err
	}
	for _, it := range snap.GetItems() {
		t, ok := byItem[it.GetOrderItemId()]
		if !ok {
			return ev, fmt.Errorf("tickets.issue: item %s has no ticket", it.GetOrderItemId())
		}
		ev.TicketIDs = append(ev.TicketIDs, t.id)
		ev.Tickets = append(ev.Tickets, issuedTicket{TicketID: t.id, OrderItemID: it.GetOrderItemId(), Code: t.code,
			TicketTypeName: it.GetTicketTypeName(), SeatLabel: it.GetSeatLabel(), ZoneCode: it.GetZoneCode()})
	}
	return ev, nil
}
