package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/outbox"
	"github.com/dticket/backend/internal/tickets/qr"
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

// errNoSigner: tickets.issue / tickets.sign_missing ran without signing keys (TICKET_SIGNING_*: dev only, the
// service refuses to start without them elsewhere). The job fails and is retried: a ticket is never stored
// without its signed QR.
var errNoSigner = errors.New("tickets: no ticket signing keys (TICKET_SIGNING_KEYS, TICKET_SIGNING_ACTIVE_KID): not issued, retried")

// Service runs tickets.issue on a pool whose search_path is the ticketing schema.
type Service struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	now  func() time.Time
	// OnIssued, when set, runs with each new tickets.issued (IssuedHook). Set before Register.
	OnIssued IssuedHook
	// Signer signs each ticket's QR in the issuing tx (spec 03 §2.3 step 5). nil: tickets.issue and
	// tickets.sign_missing fail and are retried (never an unsigned ticket). Set before Register.
	Signer *qr.Signer
}

func NewService(pool *pgxpool.Pool, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{pool: pool, log: log, now: time.Now}
}

// Register adds the tickets.issue handler and the periodic tickets.sign_missing (every 60 s, leased: one
// instance at a time).
func (s *Service) Register(r *jobs.Runner) {
	r.Handle(QueueIssue, s.HandleIssue, time.Minute, 4)
	r.Every(QueueSignMissing, time.Minute, func(ctx context.Context) error {
		if s.Signer == nil {
			return nil // logged by HandleIssue's retries and at start; nothing can be signed
		}
		_, err := s.SignMissing(ctx)
		return err
	})
}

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
	if s.Signer == nil {
		s.log.Warn("tickets.issue: no ticket signing keys, paid order without tickets; retried", "orderId", orderID)
		return errNoSigner
	}
	created := 0
	for _, it := range snap.GetItems() {
		ok, err := s.issueOne(ctx, tx, &snap, it)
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

// issueOne creates the ticket of an order item unless it has a live one (true when this call created it):
// VALID, version 1, owned by the buyer, with the snapshot's ticket type, seat and zone, and its QR signed with
// the active kid in this tx (a signing error fails the job: retried, never an unsigned ticket). A code
// collision (the insert did nothing and the item has no ticket) retries with a new code.
func (s *Service) issueOne(ctx context.Context, tx pgx.Tx, snap *eventsv1.OrderSnapshot, it *eventsv1.OrderSnapshotItem) (bool, error) {
	itemID := it.GetOrderItemId()
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ticket WHERE order_item_id = $1)`, itemID).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	id, err := uuid.NewV7()
	if err != nil {
		return false, err
	}
	showID, err := uuid.Parse(snap.GetShowId())
	if err != nil {
		return false, fmt.Errorf("tickets.issue: order %s: show id %q: %w", snap.GetOrderId(), snap.GetShowId(), err)
	}
	typeNo := ticketTypeNo(it.GetTicketTypeNo())
	issuedAt := s.now().UTC().Truncate(time.Second)
	text, err := s.Signer.Sign(qr.Payload{TicketID: id, ShowID: showID, TypeNo: typeNo, Version: 1, IssuedAt: issuedAt, Seat: it.GetSeatLabel()})
	if err != nil {
		s.log.Error("tickets.issue: QR not signed, paid order without tickets; retried", "alert", "P1", "orderId", snap.GetOrderId(),
			"orderItemId", itemID, "err", err)
		return false, fmt.Errorf("tickets.issue: sign ticket of item %s: %w", itemID, err)
	}
	for range codeTries {
		code, err := NewCode()
		if err != nil {
			return false, err
		}
		// a conflict on the live order_item_id (issued meanwhile) or on code (a collision): told apart below
		tag, err := tx.Exec(ctx, `INSERT INTO ticket (id, order_id, order_item_id, event_id, show_id, code, owner_customer_id,
            ticket_type_id, ticket_type_no, ticket_type_name, show_seat_id, seat_label, zone_code, signing_kid, qr_payload, issued_at)
          VALUES ($1, $2, $3, $4, $5, $6, nullif($7, '')::uuid, nullif($8, '')::uuid, $9, nullif($10, ''), nullif($11, '')::uuid,
            nullif($12, ''), nullif($13, ''), $14, $15, $16)
          ON CONFLICT DO NOTHING`, id, snap.GetOrderId(), itemID, snap.GetEventId(), snap.GetShowId(), code, snap.GetCustomerId(),
			it.GetTicketTypeId(), int16(typeNo), it.GetTicketTypeName(), it.GetShowSeatId(), it.GetSeatLabel(), it.GetZoneCode(),
			int16(s.Signer.ActiveKid()), text, issuedAt)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() == 1 {
			return true, nil
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ticket WHERE order_item_id = $1)`, itemID).Scan(&exists); err != nil {
			return false, err
		}
		if exists {
			return false, nil
		}
	}
	return false, fmt.Errorf("tickets.issue: no free ticket code after %d tries", codeTries)
}

// ticketTypeNo is the QR's ticket_type_no of a snapshot item: commerce's seq_no (smallint); 0 when unknown (a
// snapshot written before the field) or out of range.
func ticketTypeNo(n int32) uint16 {
	if n < 0 || n > 32767 {
		return 0
	}
	return uint16(n)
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
	rows, err := tx.Query(ctx, `SELECT id::text, order_item_id::text, code FROM ticket WHERE order_id = $1
        AND status IN ('VALID', 'CHECKED_IN')`, snap.GetOrderId())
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
