package tickets

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/tickets/qr"
)

// QueueSignMissing is the periodic task (every 60 s, leased) that signs tickets stored without a QR: those
// issued before QR signing existed (migration 00004).
const QueueSignMissing = "tickets.sign_missing"

// signBatch bounds the tickets one SignMissing transaction signs.
const signBatch = 500

// SignMissing signs every ticket with qr_payload IS NULL, in transactions of signBatch tickets (FOR UPDATE
// SKIP LOCKED: a void or a check-in holding a ticket is not waited for; it is signed on the next run). The
// columns a legacy row lacks come from the order's stored snapshot when it is still there (owner, ticket
// type, number, name, seat, zone); ticket_type_no is 0 when the snapshot lacks it or is gone. The QR is the
// row's version and issued_at, signed with the active kid. A ticket that cannot be signed (a seat label over
// 24 bytes) is logged alert=P1 and left for the next run; the run moves past it by id, so a batch of them never
// stops the tickets after it from being signed. Returns how many it signed.
func (s *Service) SignMissing(ctx context.Context) (int, error) {
	if s.Signer == nil {
		return 0, errNoSigner
	}
	total := 0
	var after uuid.UUID // cursor by id: a batch full of unsignable tickets never stalls the run
	for {
		n, last, full, err := s.signBatch(ctx, after)
		total += n
		after = last
		if err != nil || !full {
			if total > 0 {
				s.log.Info("tickets.sign_missing: signed", "tickets", total)
			}
			return total, err
		}
	}
}

type unsignedTicket struct {
	id, show                          uuid.UUID
	item                              string
	issuedAt                          time.Time
	version                           int16
	owner, ttID, ttName, seatID, seat *string
	zone                              *string
	typeNo                            *int16
	snapshot                          []byte
}

// signBatch signs up to signBatch unsigned tickets with id > after; last is the highest id it read.
func (s *Service) signBatch(ctx context.Context, after uuid.UUID) (signed int, last uuid.UUID, full bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT t.id, t.show_id, t.order_item_id::text, t.issued_at, t.version, t.owner_customer_id::text,
            t.ticket_type_id::text, t.ticket_type_name, t.show_seat_id::text, t.seat_label, t.zone_code, t.ticket_type_no, p.payload
          FROM ticket t LEFT JOIN order_snapshot p ON p.order_id = t.order_id
          WHERE t.qr_payload IS NULL AND t.id > $2 ORDER BY t.id LIMIT $1 FOR UPDATE OF t SKIP LOCKED`, signBatch, after)
		if err != nil {
			return err
		}
		todo, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (unsignedTicket, error) {
			var t unsignedTicket
			return t, r.Scan(&t.id, &t.show, &t.item, &t.issuedAt, &t.version, &t.owner, &t.ttID, &t.ttName, &t.seatID, &t.seat,
				&t.zone, &t.typeNo, &t.snapshot)
		})
		if err != nil {
			return err
		}
		full = len(todo) == signBatch
		last = after
		for _, t := range todo {
			last = t.id
			ok, err := s.signOne(ctx, tx, t)
			if err != nil {
				return err
			}
			if ok {
				signed++
			}
		}
		return nil
	})
	if err != nil {
		return 0, after, false, err
	}
	return signed, last, full, nil
}

// signOne fills t's missing columns from its snapshot item and stores its signed QR.
func (s *Service) signOne(ctx context.Context, tx pgx.Tx, t unsignedTicket) (bool, error) {
	var snapOwner string
	var it *eventsv1.OrderSnapshotItem
	if t.snapshot != nil {
		var snap eventsv1.OrderSnapshot
		if err := unmarshal.Unmarshal(t.snapshot, &snap); err == nil {
			snapOwner = snap.GetCustomerId()
			for _, x := range snap.GetItems() {
				if x.GetOrderItemId() == t.item {
					it = x
					break
				}
			}
		}
	}
	or := func(cur *string, snap string) string {
		if cur != nil {
			return *cur
		}
		return snap
	}
	owner := or(t.owner, snapOwner)
	ttID, ttName := or(t.ttID, it.GetTicketTypeId()), or(t.ttName, it.GetTicketTypeName())
	seatID, seat, zone := or(t.seatID, it.GetShowSeatId()), or(t.seat, it.GetSeatLabel()), or(t.zone, it.GetZoneCode())
	typeNo := ticketTypeNo(it.GetTicketTypeNo())
	if t.typeNo != nil {
		typeNo = ticketTypeNo(int32(*t.typeNo))
	}
	version := uint8(1)
	if t.version > 0 && t.version <= 255 {
		version = uint8(t.version)
	}
	text, err := s.Signer.Sign(qr.Payload{TicketID: t.id, ShowID: t.show, TypeNo: typeNo, Version: version,
		IssuedAt: t.issuedAt.UTC().Truncate(time.Second), Seat: seat})
	if err != nil {
		s.log.Error("tickets.sign_missing: ticket not signed; retried next run", "alert", "P1", "ticketId", t.id, "err", err)
		return false, nil
	}
	_, err = tx.Exec(ctx, `UPDATE ticket SET qr_payload = $2, signing_kid = $3, ticket_type_no = $4,
        owner_customer_id = nullif($5, '')::uuid, ticket_type_id = nullif($6, '')::uuid, ticket_type_name = nullif($7, ''),
        show_seat_id = nullif($8, '')::uuid, seat_label = nullif($9, ''), zone_code = nullif($10, ''),
        change_seq = nextval('ticketing.ticket_change_seq')
      WHERE id = $1`, t.id, text, int16(s.Signer.ActiveKid()), int16(typeNo), owner, ttID, ttName, seatID, seat, zone)
	return err == nil, err
}
