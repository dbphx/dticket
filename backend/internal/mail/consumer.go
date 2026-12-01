package mail

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
)

// ConsumerGroup is the consumer group (and inbox consumer) of the ticket e-mail on dticket.ticketing.ticket.v1.
const ConsumerGroup = "notification"

// TopicTicket is the topic of tickets.issued (key = orderId).
const TopicTicket = "dticket.ticketing.ticket.v1"

// Schema holds email_message, the job table of email.send and the inbox of the group (plan services-split
// Task 6). ApplyIssued writes them schema-qualified: it also runs in a transaction whose search_path is
// ticketing (IssuedHook of the api's TICKETING_MODE=inprocess with NOTIFICATION_MODE=inprocess).
const Schema = "notification"

var unmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

// Consumer turns tickets.issued into the ticket e-mail (plan services-split, Consumer groups
// "notification"): email_message once per order (ON CONFLICT (order_id) DO NOTHING) with its email.send
// job, and the inbox row, in one transaction. Runs in cmd/notification, or in cmd/api with
// NOTIFICATION_MODE=inprocess (the rollback).
type Consumer struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	now  func() time.Time
	// WebBaseURL is the buyer web's origin, for the mail's {WebBaseURL}/tickets link (TicketMail.WebBaseURL).
	WebBaseURL string
}

// NewConsumer builds the handler on pool (search_path notification: its inbox).
func NewConsumer(pool *pgxpool.Pool, log *slog.Logger) *Consumer {
	if log == nil {
		log = slog.Default()
	}
	return &Consumer{pool: pool, log: log, now: time.Now}
}

// Config is the kafkax consumer of the group: DLQ after MaxTries (alert P1: a ticket e-mail is missing).
func (c *Consumer) Config(brokers []string) kafkax.ConsumerConfig {
	return kafkax.ConsumerConfig{Brokers: brokers, Group: ConsumerGroup, Topics: []string{TopicTicket}, DLQ: true,
		Handle: c.Handle, Log: c.log}
}

// Handle applies one record (kafkax.ConsumerConfig.Handle).
func (c *Consumer) Handle(ctx context.Context, r kafkax.Record) error {
	if r.EventType() != "tickets.issued" {
		return nil
	}
	var ev eventsv1.TicketsIssued
	if err := unmarshal.Unmarshal(r.Value, &ev); err != nil {
		return fmt.Errorf("notification: decode tickets.issued (event %s): %v: %w", r.EventID(), err, kafkax.ErrPermanent)
	}
	return pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		fresh, err := kafkax.Inbox(ctx, tx, ConsumerGroup, r.EventID())
		if err != nil || !fresh {
			return err
		}
		return ApplyIssued(ctx, tx, &ev, c.now(), c.log, c.WebBaseURL)
	})
}

// ApplyIssued queues the ticket e-mail of ev in tx: rendered from the event alone (no read of orders,
// catalog or ticketing), inserted once per order with its email.send job, its event and its ticket codes
// (sorted; the backoffice lists and filters by them). No buyer e-mail: nothing (tickets
// only). Idempotent: a second call for the order finds the message and adds nothing. webBase is the buyer
// web's origin (WEB_BASE_URL): the mail links to {webBase}/tickets.
func ApplyIssued(ctx context.Context, tx pgx.Tx, ev *eventsv1.TicketsIssued, now time.Time, log *slog.Logger, webBase string) error {
	if ev.GetBuyerEmail() == "" {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	to, ok := platform.NormalizeEmail(ev.GetBuyerEmail())
	if !ok { // never stored by the pay route; refuse anything else rather than mail it
		log.Error("notification: invalid buyer e-mail, no mail", "orderId", ev.GetOrderId())
		return nil
	}
	m := TicketMail{EventTitle: ev.GetEventTitle(), ShowName: ev.GetShowName(), VenueName: ev.GetVenueName(),
		VenueProvince: ev.GetVenueAddress(), OrderCode: ev.GetOrderCode(), OrderID: ev.GetOrderId(), Total: ev.GetTotal(),
		WebBaseURL: webBase}
	if ev.GetShowStartsAt() != nil {
		m.StartsAt = ev.GetShowStartsAt().AsTime()
	}
	codes := []string{}
	for _, t := range ev.GetTickets() {
		m.Tickets = append(m.Tickets, TicketLine{TypeName: t.GetTicketTypeName(), Seat: t.GetSeatLabel(), Zone: t.GetZoneCode(), Code: t.GetCode()})
		codes = append(codes, t.GetCode())
	}
	sort.Strings(codes)
	var eventID *string // "" (an older ticketing) → NULL
	if id := ev.GetEventId(); id != "" {
		eventID = &id
	}
	subject, html, text, err := Render(m)
	if err != nil {
		return fmt.Errorf("notification: render: %w", err)
	}
	var msgID string
	err = tx.QueryRow(ctx, `INSERT INTO `+pgx.Identifier{Schema, "email_message"}.Sanitize()+` (order_id, event_id, ticket_codes, to_addr, subject, html, text)
        VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (order_id) DO NOTHING RETURNING id::text`,
		ev.GetOrderId(), eventID, codes, to, subject, html, text).Scan(&msgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // queued earlier (its email.send job went in with it)
	}
	if err != nil {
		return err
	}
	return jobs.EnqueueIn(ctx, tx, Schema, QueueSend, QueueSend+":"+msgID, sendJob{MessageID: msgID}, now)
}
