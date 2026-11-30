package inventory

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dticket/backend/internal/outbox"
)

// ReleaseHold gives a hold's tickets back (01 §3.5). Idempotent: false when the hold is unknown or no longer
// ACTIVE, and then nothing else is touched. reason "" (the expiry path) → status EXPIRED / end_reason EXPIRED
// when expires_at <= now(), else RELEASED / UNSPECIFIED; a reason ('CUSTOMER_CANCEL', 'PAYMENT_FAILED',
// 'SHOW_CANCELLED', 'ADMIN') → RELEASED with that end_reason.
func ReleaseHold(ctx context.Context, tx pgx.Tx, holdID, reason string) (bool, error) {
	ok, err := releaseHold(ctx, tx, holdID, reason)
	return ok, mapErr(err, false)
}

func releaseHold(ctx context.Context, tx pgx.Tx, holdID, reason string) (bool, error) {
	var showID, customerID, orderID string
	err := tx.QueryRow(ctx, `SELECT show_id::text, customer_id::text, order_id::text FROM hold WHERE id = $1`, holdID).
		Scan(&showID, &customerID, &orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := lockQuota(ctx, tx, showID, customerID); err != nil {
		return false, err
	}
	var rsn *string
	if reason != "" {
		rsn = &reason
	}
	var status, endReason string
	var total int
	err = tx.QueryRow(ctx, `UPDATE hold
         SET status = CASE WHEN $2::text IS NULL AND expires_at <= now() THEN 'EXPIRED'::hold_status
                           ELSE 'RELEASED'::hold_status END,
             end_reason = coalesce($2::text, CASE WHEN expires_at <= now() THEN 'EXPIRED' ELSE 'UNSPECIFIED' END),
             ended_at = now(), updated_at = now()
       WHERE id = $1 AND status = 'ACTIVE'
      RETURNING status::text, end_reason, total_qty`, holdID, rsn).Scan(&status, &endReason, &total)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	lines, err := holdLines(ctx, tx, holdID)
	if err != nil {
		return false, err
	}
	seated := 0
	for _, l := range lines {
		if l.Mode != "GA" {
			seated += l.Qty
			continue
		}
		if err := adjustLine(ctx, tx, l, -l.Qty, 0); err != nil {
			return false, err
		}
	}
	if seated > 0 {
		tag, err := tx.Exec(ctx, `WITH s AS (SELECT id FROM show_seat WHERE hold_id = $1 ORDER BY id FOR UPDATE)
          UPDATE show_seat t SET status = 'available', hold_id = NULL, version = t.version + 1, updated_at = now()
            FROM s WHERE t.id = s.id AND t.status = 'held'`, holdID)
		if err != nil {
			return false, err
		}
		if int(tag.RowsAffected()) != seated {
			return false, fmt.Errorf("inventory: hold %s releases %d seats, holds %d", holdID, tag.RowsAffected(), seated)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_show_quota SET held_qty = held_qty - $3, updated_at = now()
      WHERE show_id = $1 AND customer_id = $2`, showID, customerID, total); err != nil {
		return false, err
	}
	if err := outbox.Add(ctx, tx, "hold", holdKey(orderID, holdID), "inventory.hold.released", map[string]any{
		"holdId": holdID, "orderId": orderID, "status": status, "reason": endReason,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// ConvertHoldToSold moves an ACTIVE hold to sold in orders' PENDING_PAYMENT → PAID tx (01 §3.5). false when the
// hold is no longer ACTIVE (orders then takes the LATE branch → Reacquire). expires_at is not checked: an
// ACTIVE hold still owns its tickets.
func ConvertHoldToSold(ctx context.Context, tx pgx.Tx, holdID, orderID string) (bool, error) {
	ok, err := convertHoldToSold(ctx, tx, holdID, orderID)
	return ok, mapErr(err, false)
}

func convertHoldToSold(ctx context.Context, tx pgx.Tx, holdID, orderID string) (bool, error) {
	var showID, customerID string
	err := tx.QueryRow(ctx, `SELECT show_id::text, customer_id::text FROM hold WHERE id = $1`, holdID).Scan(&showID, &customerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := lockQuota(ctx, tx, showID, customerID); err != nil {
		return false, err
	}
	var holdOrder string
	var total int
	err = tx.QueryRow(ctx, `UPDATE hold SET status = 'CONVERTED', ended_at = now(), end_reason = 'PAID', updated_at = now()
       WHERE id = $1 AND status = 'ACTIVE'
      RETURNING order_id::text, total_qty`, holdID).Scan(&holdOrder, &total)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if holdOrder != orderID {
		return false, fmt.Errorf("inventory: hold %s belongs to order %s, not %s", holdID, holdOrder, orderID)
	}
	lines, err := holdLines(ctx, tx, holdID)
	if err != nil {
		return false, err
	}
	seated := 0
	for _, l := range lines {
		if l.Mode != "GA" {
			seated += l.Qty
			continue
		}
		if err := adjustLine(ctx, tx, l, -l.Qty, l.Qty); err != nil {
			return false, err
		}
	}
	if seated > 0 {
		tag, err := tx.Exec(ctx, `WITH s AS (SELECT id FROM show_seat WHERE hold_id = $1 ORDER BY id FOR UPDATE)
          UPDATE show_seat t SET status = 'sold', order_id = $2, hold_id = NULL, version = t.version + 1, updated_at = now()
            FROM s WHERE t.id = s.id AND t.status = 'held'`, holdID, orderID)
		if err != nil {
			return false, err
		}
		if int(tag.RowsAffected()) != seated {
			return false, fmt.Errorf("inventory: hold %s converts %d seats, holds %d", holdID, tag.RowsAffected(), seated)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_show_quota SET held_qty = held_qty - $3, sold_qty = sold_qty + $3, updated_at = now()
      WHERE show_id = $1 AND customer_id = $2`, showID, customerID, total); err != nil {
		return false, err
	}
	if err := outbox.Add(ctx, tx, "hold", holdKey(orderID, holdID), "inventory.hold.converted", map[string]any{
		"holdId": holdID, "orderId": orderID, "showId": showID,
	}); err != nil {
		return false, err
	}
	return true, nil
}

// adjustLine applies held/sold deltas for one GA hold line: on its bucket when the type is bucketed, else on
// ticket_type.
func adjustLine(ctx context.Context, tx pgx.Tx, l line, held, sold int) error {
	var tag pgconn.CommandTag
	var err error
	if l.Buckets > 1 {
		tag, err = tx.Exec(ctx, `UPDATE ticket_type_bucket SET held_count = held_count + $3, sold_count = sold_count + $4, updated_at = now()
          WHERE ticket_type_id = $1 AND bucket_no = $2`, l.TicketTypeID, l.BucketNo, held, sold)
	} else {
		tag, err = tx.Exec(ctx, `UPDATE ticket_type SET held_count = held_count + $2, sold_count = sold_count + $3, updated_at = now()
          WHERE id = $1 AND mode = 'GA'`, l.TicketTypeID, held, sold)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("inventory: counter row for %s/%d not found", l.TicketTypeID, l.BucketNo)
	}
	return nil
}

// Reacquire sells directly, without a hold, for a late-paid order whose hold already ended (01 §3.5): all or
// nothing inside SAVEPOINT inv_reacquire; false = not enough room (the tx is left as before the call). The old
// hold is not touched. Status / sale window are not checked (the customer paid within a valid hold); capacity
// is. Seats wait for locks (rare path).
func Reacquire(ctx context.Context, tx pgx.Tx, showID, orderID, customerID string, items []ReacquireItem) (bool, error) {
	ok, err := reacquire(ctx, tx, showID, orderID, customerID, items)
	return ok, mapErr(err, true)
}

func reacquire(ctx context.Context, tx pgx.Tx, showID, orderID, customerID string, items []ReacquireItem) (bool, error) {
	if len(items) == 0 {
		return false, errors.New("inventory: Reacquire without items")
	}
	ga := map[string]int{}
	var seatIDs []string
	ttIDs := map[string]bool{}
	for _, it := range items {
		ttIDs[it.TicketTypeID] = true
		if it.ShowSeatID != nil {
			seatIDs = append(seatIDs, *it.ShowSeatID)
		} else {
			ga[it.TicketTypeID]++
		}
	}
	ids := make([]string, 0, len(ttIDs))
	for id := range ttIDs {
		ids = append(ids, id)
	}
	tts, err := readTicketTypes(ctx, tx, showID, ids)
	if err != nil {
		return false, err
	}
	gaIDs := make([]string, 0, len(ga))
	for id := range ga {
		if tts[id].Mode != "GA" {
			return false, fmt.Errorf("inventory: Reacquire: %s is SEATED but has no seat", id)
		}
		gaIDs = append(gaIDs, id)
	}
	sort.Strings(gaIDs)
	sort.Strings(seatIDs)

	if _, err := tx.Exec(ctx, `SAVEPOINT inv_reacquire`); err != nil {
		return false, err
	}
	undo := func() (bool, error) {
		_, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT inv_reacquire`)
		return false, err
	}
	if err := lockQuota(ctx, tx, showID, customerID); err != nil {
		return false, err
	}
	for _, id := range gaIDs {
		q := ga[id]
		if tts[id].Buckets > 1 {
			_, ok, err := pickBucket(ctx, tx, id, q, 0, tts[id].Buckets, "sold_count", false)
			if err != nil {
				return false, err
			}
			if !ok {
				return undo()
			}
			continue
		}
		tag, err := tx.Exec(ctx, `UPDATE ticket_type SET sold_count = sold_count + $3, updated_at = now()
          WHERE id = $1 AND show_id = $2 AND mode = 'GA' AND held_count + sold_count + $3 <= capacity`, id, showID, q)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() != 1 {
			return undo()
		}
	}
	if len(seatIDs) > 0 {
		tag, err := tx.Exec(ctx, `WITH locked AS (
            SELECT id FROM show_seat WHERE show_id = $1 AND id = ANY($2::uuid[]) AND status = 'available'
             ORDER BY id FOR UPDATE)
          UPDATE show_seat t SET status = 'sold', order_id = $3, version = t.version + 1, updated_at = now()
            FROM locked WHERE t.id = locked.id AND t.status = 'available'`, showID, seatIDs, orderID)
		if err != nil {
			return false, err
		}
		if int(tag.RowsAffected()) != len(seatIDs) {
			return undo()
		}
	}
	// No limit check: the customer paid for these within a valid hold.
	if _, err := tx.Exec(ctx, `INSERT INTO customer_show_quota AS q (show_id, customer_id, sold_qty) VALUES ($1, $2, $3)
      ON CONFLICT (show_id, customer_id) DO UPDATE SET sold_qty = q.sold_qty + EXCLUDED.sold_qty, updated_at = now()`,
		showID, customerID, len(items)); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT inv_reacquire`); err != nil {
		return false, err
	}
	if err := outbox.Add(ctx, tx, "order", orderID, "inventory.sold.reacquired", map[string]any{"orderId": orderID, "showId": showID}); err != nil {
		return false, err
	}
	return true, nil
}

// ReleaseSold gives back every live (not REFUNDED) order_item of a refunded / voided order (01 §3.5):
// restock=true → GA sold_count -= qty, seats sold → available; restock=false → GA capacity and sold_count -= qty,
// seats sold → blocked/ADMIN. Quota sold_qty -= qty either way.
//
// Precondition: the whole order, once. It is not idempotent on its own: callers MUST gate it with the order's
// status transition taken under orders FOR UPDATE, and mark the order_items REFUNDED in the same tx (invariant
// I3 relies on it; a later call then finds no live item and changes nothing). Partial refunds are not
// supported here.
func ReleaseSold(ctx context.Context, tx pgx.Tx, orderID string, restock bool) error {
	return mapErr(releaseSold(ctx, tx, orderID, restock), false)
}

func releaseSold(ctx context.Context, tx pgx.Tx, orderID string, restock bool) error {
	var showID, customerID string
	if err := tx.QueryRow(ctx, `SELECT show_id::text, customer_id::text FROM orders WHERE id = $1`, orderID).
		Scan(&showID, &customerID); err != nil {
		return fmt.Errorf("inventory: ReleaseSold order %s: %w", orderID, err)
	}
	rows, err := tx.Query(ctx, `SELECT oi.ticket_type_id::text, oi.show_seat_id::text, tt.mode::text, tt.inventory_buckets
      FROM order_item oi JOIN ticket_type tt ON tt.id = oi.ticket_type_id
     WHERE oi.order_id = $1 AND oi.status <> 'REFUNDED'`, orderID)
	if err != nil {
		return err
	}
	type it struct {
		TT      string
		Seat    *string
		Mode    string
		Buckets int
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (it, error) {
		var v it
		return v, r.Scan(&v.TT, &v.Seat, &v.Mode, &v.Buckets)
	})
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return nil
	}
	ga, buckets := map[string]int{}, map[string]int{}
	var seatIDs []string
	for _, v := range list {
		if v.Seat != nil {
			seatIDs = append(seatIDs, *v.Seat)
		} else if v.Mode == "GA" {
			ga[v.TT]++
			buckets[v.TT] = v.Buckets
		}
	}
	gaIDs := make([]string, 0, len(ga))
	for id := range ga {
		gaIDs = append(gaIDs, id)
	}
	sort.Strings(gaIDs)

	if err := lockQuota(ctx, tx, showID, customerID); err != nil {
		return err
	}
	total := len(seatIDs)
	for _, id := range gaIDs {
		q := ga[id]
		total += q
		capDelta := 0
		if !restock {
			capDelta = q
		}
		if buckets[id] > 1 {
			if !restock {
				if _, err := tx.Exec(ctx, `UPDATE ticket_type SET capacity = capacity - $2, updated_at = now() WHERE id = $1`, id, q); err != nil {
					return err
				}
			}
			if err := releaseSoldBuckets(ctx, tx, id, q, restock); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE ticket_type SET sold_count = sold_count - $2, capacity = capacity - $3, updated_at = now()
          WHERE id = $1 AND mode = 'GA'`, id, q, capDelta); err != nil {
			return err
		}
	}
	if len(seatIDs) > 0 {
		status, block := "available", (*string)(nil)
		if !restock {
			admin := "ADMIN"
			status, block = "blocked", &admin
		}
		sort.Strings(seatIDs)
		tag, err := tx.Exec(ctx, `WITH s AS (SELECT id FROM show_seat WHERE order_id = $1 AND id = ANY($2::uuid[]) AND status = 'sold'
            ORDER BY id FOR UPDATE)
          UPDATE show_seat t SET status = $3::show_seat_status, block_reason = $4, order_id = NULL,
                 version = t.version + 1, updated_at = now()
            FROM s WHERE t.id = s.id AND t.status = 'sold'`, orderID, seatIDs, status, block)
		if err != nil {
			return err
		}
		if int(tag.RowsAffected()) != len(seatIDs) { // the quota decrement below counts these seats
			return fmt.Errorf("inventory: releaseSold order %s: %d of %d seats are sold to it", orderID, tag.RowsAffected(), len(seatIDs))
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE customer_show_quota SET sold_qty = sold_qty - $3, updated_at = now()
      WHERE show_id = $1 AND customer_id = $2`, showID, customerID, total); err != nil {
		return err
	}
	return outbox.Add(ctx, tx, "order", orderID, "inventory.sold.released", map[string]any{
		"orderId": orderID, "showId": showID, "restock": restock,
	})
}

// holdKey is the outbox key of a hold event: its order, or the hold itself for an orphan hold (no order).
// Hold events are unrouted (never published), the key only has to be non-empty.
func holdKey(orderID, holdID string) string {
	if orderID != "" {
		return orderID
	}
	return holdID
}
