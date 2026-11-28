package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/mail"
	"github.com/dticket/backend/internal/orders"
)

// QueueIssue is the job that issues the tickets of a paid order.
const QueueIssue = "tickets.issue"

// codeTries bounds the retries on a ticket code collision (50 bits: a collision is already very unlikely).
const codeTries = 8

type issueJob struct {
	OrderID string `json:"orderId"`
}

// Enqueue queues tickets.issue for orderID in the tx that makes it PAID (dedupe "tickets.issue:{orderId}": a
// replay is a no-op).
func Enqueue(ctx context.Context, tx pgx.Tx, orderID string, at time.Time) error {
	return jobs.Enqueue(ctx, tx, QueueIssue, QueueIssue+":"+orderID, issueJob{OrderID: orderID}, at)
}

// Service runs tickets.issue.
type Service struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	now  func() time.Time
}

func NewService(pool *pgxpool.Pool, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{pool: pool, log: log, now: time.Now}
}

// Register adds the tickets.issue handler.
func (s *Service) Register(r *jobs.Runner) { r.Handle(QueueIssue, s.HandleIssue, time.Minute, 4) }

// HandleIssue, in one tx under the order lock: an order not PAID is left alone; else one ticket per order item
// (one item per seat / per GA unit) is created once (ON CONFLICT on order_item_id), and when the order has a
// buyer e-mail the ticket e-mail is queued once (ON CONFLICT on order_id) with its email.send job.
// Idempotent: a re-run finds the tickets and the message and adds nothing.
func (s *Service) HandleIssue(ctx context.Context, payload json.RawMessage) error {
	var j issueJob
	if err := json.Unmarshal(payload, &j); err != nil || j.OrderID == "" {
		s.log.Error("tickets.issue: bad payload", "payload", string(payload))
		return nil
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error { return s.issue(ctx, tx, j.OrderID) })
}

type itemRow struct {
	id, typeName string
	seat, zone   *string
}

func (s *Service) issue(ctx context.Context, tx pgx.Tx, orderID string) error {
	o, err := orders.LockOrder(ctx, tx, orderID)
	if errors.Is(err, orders.ErrNotFound) {
		s.log.Warn("tickets.issue: no such order", "orderId", orderID)
		return nil
	}
	if err != nil {
		return err
	}
	if o.Status != orders.StatusPaid {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT oi.id::text, tt.name, oi.seat_label, tt.zone_code FROM order_item oi
        JOIN ticket_type tt ON tt.id = oi.ticket_type_id
        WHERE oi.order_id = $1 AND oi.status = 'ACTIVE' ORDER BY oi.created_at, oi.id`, o.ID)
	if err != nil {
		return err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (itemRow, error) {
		var it itemRow
		return it, r.Scan(&it.id, &it.typeName, &it.seat, &it.zone)
	})
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := s.issueOne(ctx, tx, o, it.id); err != nil {
			return err
		}
	}
	var email *string
	if err := tx.QueryRow(ctx, `SELECT buyer_email FROM orders WHERE id = $1`, o.ID).Scan(&email); err != nil {
		return err
	}
	if email == nil || *email == "" {
		return nil // no buyer e-mail: tickets only
	}
	to, ok := orders.NormalizeBuyerEmail(*email)
	if !ok { // never stored by the pay route; refuse anything else rather than mail it
		s.log.Error("tickets.issue: invalid buyer e-mail, no mail", "orderId", o.ID)
		return nil
	}
	m, err := s.mailOf(ctx, tx, o, items)
	if err != nil {
		return err
	}
	subject, html, text, err := mail.Render(m)
	if err != nil {
		return fmt.Errorf("tickets.issue: render: %w", err)
	}
	var msgID string
	err = tx.QueryRow(ctx, `INSERT INTO email_message (order_id, to_addr, subject, html, text) VALUES ($1, $2, $3, $4, $5)
        ON CONFLICT (order_id) DO NOTHING RETURNING id::text`, o.ID, to, subject, html, text).Scan(&msgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // queued by an earlier run (its email.send job went in with it)
	}
	if err != nil {
		return err
	}
	return mail.EnqueueSend(ctx, tx, msgID, s.now())
}

// issueOne creates the ticket of an order item unless it exists; a code collision (the insert did nothing
// and no ticket of the item exists) retries with a new code.
func (s *Service) issueOne(ctx context.Context, tx pgx.Tx, o orders.Order, itemID string) error {
	for range codeTries {
		code, err := NewCode()
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO ticket (order_id, order_item_id, event_id, show_id, code) VALUES ($1, $2, $3, $4, $5)
            ON CONFLICT DO NOTHING`, o.ID, itemID, o.EventID, o.ShowID, code)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			return nil
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ticket WHERE order_item_id = $1)`, itemID).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return nil
		}
	}
	return fmt.Errorf("tickets.issue: no free ticket code after %d tries", codeTries)
}

// mailOf reads what the e-mail shows: event, show, venue, the tickets with their codes, order code and total.
func (s *Service) mailOf(ctx context.Context, tx pgx.Tx, o orders.Order, items []itemRow) (mail.TicketMail, error) {
	m := mail.TicketMail{OrderCode: o.Code, OrderID: o.ID}
	var showName *string
	var province string
	if err := tx.QueryRow(ctx, `SELECT e.title, s.name, s.starts_at, v.name, v.province_code, o.total_amount
        FROM orders o JOIN show s ON s.id = o.show_id JOIN event e ON e.id = s.event_id JOIN venue v ON v.id = s.venue_id
        WHERE o.id = $1`, o.ID).Scan(&m.EventTitle, &showName, &m.StartsAt, &m.VenueName, &province, &m.Total); err != nil {
		return m, err
	}
	if showName != nil {
		m.ShowName = *showName
	}
	m.VenueProvince = mail.ProvinceName(province)
	rows, err := tx.Query(ctx, `SELECT order_item_id::text, code FROM ticket WHERE order_id = $1`, o.ID)
	if err != nil {
		return m, err
	}
	codes := map[string]string{}
	for rows.Next() {
		var item, code string
		if err := rows.Scan(&item, &code); err != nil {
			rows.Close()
			return m, err
		}
		codes[item] = code
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return m, err
	}
	for _, it := range items {
		l := mail.TicketLine{TypeName: it.typeName, Code: codes[it.id]}
		if it.seat != nil {
			l.Seat = *it.seat
		}
		if it.zone != nil {
			l.Zone = *it.zone
		}
		m.Tickets = append(m.Tickets, l)
	}
	return m, nil
}
