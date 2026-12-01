package tickets

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/outbox"
)

// Void reasons (ticket.void_reason, ticket.voided reason).
const (
	VoidRefund        = "REFUND"
	VoidShowCancelled = "SHOW_CANCELLED"
	VoidAdmin         = "ADMIN"
)

// TypeVoided is the outbox type of the event written once per voided ticket (topic
// dticket.ticketing.ticket.v1, key orderId: in order with the order's tickets.issued).
const TypeVoided = "ticket.voided"

// refundKindSaleCancelled is the commerce refund kind of a show / event cancel (orders.cancel_show).
const refundKindSaleCancelled = "SALE_CANCELLED"

// voidReasonOf maps an order.refunded refund kind to the void reason: SALE_CANCELLED → SHOW_CANCELLED,
// anything else (CUSTOMER, a kind ticketing does not know, none) → REFUND.
func voidReasonOf(refundKind string) string {
	if refundKind == refundKindSaleCancelled {
		return VoidShowCancelled
	}
	return VoidRefund
}

// voidedPayload is the ticket.voided payload (the protojson of dticket.events.v1.TicketVoided).
type voidedPayload struct {
	TicketID    string `json:"ticketId"`
	OrderID     string `json:"orderId"`
	OrderItemID string `json:"orderItemId"`
	ShowID      string `json:"showId"`
	Reason      string `json:"reason"`
}

// VoidOrderTickets voids, in tx (search_path = the ticketing schema), the live tickets of orderID: those of
// itemIDs, or all of them when itemIDs is nil (an empty non-nil list voids nothing). Lock order: the
// order_state row (FOR UPDATE), then the ticket rows by ascending id. VALID → VOID always; CHECKED_IN → VOID
// only for SHOW_CANCELLED (logged alert=P1); a CHECKED_IN ticket under any other reason is left as it is and
// logged alert=P1 (someone refunded a ticket that was used). Each voided ticket takes a new change_seq and
// writes one ticket.voided. Returns how many tickets it voided; a ticket already VOID is not counted, so a
// replay writes nothing.
func VoidOrderTickets(ctx context.Context, tx pgx.Tx, orderID uuid.UUID, itemIDs []uuid.UUID, reason string) (int, error) {
	return voidTickets(ctx, tx, slog.Default(), orderID, itemIDs, reason)
}

func voidTickets(ctx context.Context, tx pgx.Tx, log *slog.Logger, orderID uuid.UUID, itemIDs []uuid.UUID, reason string) (int, error) {
	switch reason {
	case VoidRefund, VoidShowCancelled, VoidAdmin:
	default:
		return 0, fmt.Errorf("tickets: unknown void reason %q", reason)
	}
	if itemIDs != nil && len(itemIDs) == 0 {
		return 0, nil
	}
	if _, err := lockOrderState(ctx, tx, orderID.String()); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil // no order state: tickets.issue never ran for it, so there is no ticket
		}
		return 0, err
	}
	rows, err := tx.Query(ctx, `SELECT id, order_item_id, show_id, status FROM ticket
      WHERE order_id = $1 AND status IN ('VALID', 'CHECKED_IN') AND ($2::uuid[] IS NULL OR order_item_id = ANY ($2))
      ORDER BY id FOR UPDATE`, orderID, itemIDs)
	if err != nil {
		return 0, err
	}
	type tk struct {
		id, item, show uuid.UUID
		status         string
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (tk, error) {
		var t tk
		return t, r.Scan(&t.id, &t.item, &t.show, &t.status)
	})
	if err != nil {
		return 0, err
	}
	var void []tk
	for _, t := range all {
		if t.status == "CHECKED_IN" {
			if reason != VoidShowCancelled {
				log.Error("tickets: refund of a checked-in ticket, ticket kept CHECKED_IN", "alert", "P1", "ticketId", t.id,
					"orderId", orderID, "orderItemId", t.item, "reason", reason)
				continue
			}
			log.Error("tickets: checked-in ticket voided, show cancelled", "alert", "P1", "ticketId", t.id,
				"orderId", orderID, "orderItemId", t.item)
		}
		void = append(void, t)
	}
	for _, t := range void {
		if _, err := tx.Exec(ctx, `UPDATE ticket SET status = 'VOID', voided_at = now(), void_reason = $2,
            change_seq = nextval('ticket_change_seq') WHERE id = $1`, t.id, reason); err != nil {
			return 0, err
		}
		if err := outbox.Add(ctx, tx, "tickets", orderID.String(), "ticket.voided", voidedPayload{TicketID: t.id.String(),
			OrderID: orderID.String(), OrderItemID: t.item.String(), ShowID: t.show.String(), Reason: reason}); err != nil {
			return 0, err
		}
	}
	if len(void) > 0 {
		log.Info("tickets voided", "orderId", orderID, "count", len(void), "reason", reason)
	}
	return len(void), nil
}
