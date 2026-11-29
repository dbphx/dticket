package inventory

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/outbox"
)

// ttInfo is the non-locking read of a requested ticket type (01 §3.4, before SQL).
type ttInfo struct {
	ID, ShowID, Mode, Status string
	Price                    int64
	Min, Max, Buckets        int
	SaleStartsAt             time.Time
	Started, NotEnded        bool
}

// CreateHold holds tickets for one order (01 §3.4): GA items (steps 1–3), explicit seats (step 4a), SEATED items
// without seats as best available (step 4b, §3.7), outbox (step 5).
//
// On error the caller rolls its tx back (orders does; that is the contract). A request with seats (explicit or
// best available) also runs its writes inside SAVEPOINT inv_create_hold and rolls back to it on any error, so a
// lost seat race never leaves part of a hold (quota, GA counters, other seats) behind even in a tx that is kept;
// the GA-only path skips the savepoint (no extra round trips on the flash-sale hot path). A PostgreSQL error
// such as 40P01 / 55P03 is returned as is (wrapped for ErrBusy) so pgerr.TxRetry can retry.
func CreateHold(ctx context.Context, tx pgx.Tx, r HoldRequest) (Hold, error) {
	h, err := createHold(ctx, tx, r)
	if err != nil {
		return Hold{}, mapErr(err, true)
	}
	return h, nil
}

func createHold(ctx context.Context, tx pgx.Tx, r HoldRequest) (_ Hold, err error) {
	if r.TTL <= 0 || r.Limit <= 0 {
		return Hold{}, fmt.Errorf("inventory: CreateHold needs TTL > 0 and Limit > 0 (got %v, %d)", r.TTL, r.Limit)
	}
	if len(r.Items) == 0 && len(r.SeatIDs) == 0 {
		return Hold{}, quantityLimit("ORDER_MIN", 1, nil)
	}
	qty, _, err := mergeItems(r.Items) // GA qty, or best-available qty for a SEATED type
	if err != nil {
		return Hold{}, err
	}
	seatIDs, err := dedupeSeats(r.SeatIDs)
	if err != nil {
		return Hold{}, err
	}
	seatTT := map[string]string{} // show_seat id → ticket type at our read
	seatQty := map[string]int{}   // ticket type → explicit seats
	if len(seatIDs) > 0 {
		pre, err := readSeats(ctx, tx, r.ShowID, seatIDs)
		if err != nil {
			return Hold{}, err
		}
		for _, id := range seatIDs {
			tt := *pre[id].TicketTypeID
			seatTT[id] = tt
			seatQty[tt]++
		}
	}
	ids := unionSorted(qty, seatQty)
	tts, err := readTicketTypes(ctx, tx, r.ShowID, ids)
	if err != nil {
		return Hold{}, err
	}
	total := 0
	lineQty := make(map[string]int, len(ids))
	for _, id := range ids {
		tt := tts[id]
		if (tt.Mode != "GA" && tt.Mode != "SEATED") || (tt.Mode == "GA" && seatQty[id] > 0) {
			return Hold{}, invalidSeatSelection("SEAT_TICKET_TYPE")
		}
		if err := saleOpen(tt); err != nil {
			return Hold{}, err
		}
		q := qty[id] + seatQty[id]
		if q < tt.Min {
			return Hold{}, quantityLimit("ORDER_MIN", tt.Min, nil)
		}
		if q > tt.Max {
			return Hold{}, quantityLimit("ORDER_MAX", tt.Max, nil)
		}
		lineQty[id] = q
		total += q
	}

	if len(seatIDs) > 0 || hasSeated(tts, qty) {
		// Every statement so far only read; from here on writes, undone together on error.
		if _, err := tx.Exec(ctx, `SAVEPOINT inv_create_hold`); err != nil {
			return Hold{}, err
		}
		defer func() {
			if err != nil {
				if _, rb := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT inv_create_hold`); rb != nil {
					err = errors.Join(err, rb)
				}
				return
			}
			if _, rel := tx.Exec(ctx, `RELEASE SAVEPOINT inv_create_hold`); rel != nil {
				err = rel
			}
		}()
	}

	if total > r.Limit { // a brand-new quota row would skip the ON CONFLICT guard
		used, err := quotaUsed(ctx, tx, r.ShowID, r.CustomerID)
		if err != nil {
			return Hold{}, err
		}
		return Hold{}, quantityLimit("CUSTOMER_SHOW", r.Limit, &used)
	}

	// Cheap pre-check (no lock): the usual "second tab" case answers ACTIVE_ORDER_EXISTS before touching quota.
	if err := activeOrderExists(ctx, tx, r.ShowID, r.CustomerID); err != nil {
		return Hold{}, err
	}

	// Step 1 — customer quota (lock 1).
	var qHeld, qSold int
	err = tx.QueryRow(ctx, `INSERT INTO customer_show_quota AS q (show_id, customer_id, held_qty, sold_qty)
      VALUES ($1, $2, $3, 0)
      ON CONFLICT (show_id, customer_id) DO UPDATE
         SET held_qty = q.held_qty + EXCLUDED.held_qty, updated_at = now()
       WHERE q.held_qty + q.sold_qty + EXCLUDED.held_qty <= $4
      RETURNING held_qty, sold_qty`, r.ShowID, r.CustomerID, total, r.Limit).Scan(&qHeld, &qSold)
	if errors.Is(err, pgx.ErrNoRows) {
		used, err := quotaUsed(ctx, tx, r.ShowID, r.CustomerID)
		if err != nil {
			return Hold{}, err
		}
		return Hold{}, quantityLimit("CUSTOMER_SHOW", r.Limit, &used)
	}
	if err != nil {
		return Hold{}, err
	}
	// Step 2 — hold (lock 2). ON CONFLICT on the partial unique index keeps the tx usable for the lookup.
	hid, err := uuid.NewV7()
	if err != nil {
		return Hold{}, err
	}
	h := Hold{ID: hid.String()}
	err = tx.QueryRow(ctx, `INSERT INTO hold (id, order_id, show_id, customer_id, status, expires_at, total_qty)
      VALUES ($1, $2, $3, $4, 'ACTIVE', now() + make_interval(secs => $5::float8), $6)
      ON CONFLICT (show_id, customer_id) WHERE status = 'ACTIVE' DO NOTHING
      RETURNING expires_at`, h.ID, r.OrderID, r.ShowID, r.CustomerID, r.TTL.Seconds(), total).Scan(&h.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := activeOrderExists(ctx, tx, r.ShowID, r.CustomerID); err != nil {
			return Hold{}, err
		}
		return Hold{}, newErr(409, "ACTIVE_ORDER_EXISTS", map[string]any{})
	}
	if err != nil {
		return Hold{}, err
	}
	qtys := make([]int32, len(ids))
	for i, id := range ids {
		qtys[i] = int32(lineQty[id])
	}
	if _, err := tx.Exec(ctx, `INSERT INTO hold_line (hold_id, ticket_type_id, qty)
      SELECT $1, t.id, t.qty FROM unnest($2::uuid[], $3::int[]) AS t(id, qty)`, h.ID, ids, qtys); err != nil {
		return Hold{}, err
	}

	// Step 3 — GA counters (lock 3), ↑ ticket_type_id. ids is sorted. SEATED types have no counter.
	type evLine struct {
		TicketTypeID string `json:"ticketTypeId"`
		Qty          int    `json:"qty"`
		BucketNo     int    `json:"bucketNo"`
	}
	lines := make([]evLine, 0, len(ids))
	for _, id := range ids {
		tt, q := tts[id], lineQty[id]
		bucket := 0
		if tt.Mode == "GA" {
			if tt.Buckets > 1 {
				if bucket, err = holdBucket(ctx, tx, tt, q, r.CustomerID); err != nil {
					return Hold{}, err
				}
				if _, err := tx.Exec(ctx, `UPDATE hold_line SET bucket_no = $3 WHERE hold_id = $1 AND ticket_type_id = $2`,
					h.ID, id, bucket); err != nil {
					return Hold{}, err
				}
			} else if err := holdGA(ctx, tx, r.ShowID, tt, q); err != nil {
				return Hold{}, err
			}
			for i := 0; i < q; i++ {
				h.Items = append(h.Items, HeldItem{TicketTypeID: id, UnitPrice: tt.Price})
			}
		}
		lines = append(lines, evLine{id, q, bucket})
	}

	// Step 4a — the chosen seats (lock 4, SKIP LOCKED). A miss is rolled back by CreateHold's savepoint.
	var seats []heldSeat
	if len(seatIDs) > 0 {
		got, missing, err := takeSeats(ctx, tx, r.ShowID, h.ID, seatIDs, func(id string) string { return seatTT[id] })
		if err != nil {
			return Hold{}, err
		}
		if len(missing) > 0 {
			return Hold{}, seatUnavailable(missing)
		}
		seats = append(seats, got...)
	}
	// Step 4b — best available for SEATED items, ↑ ticket_type_id.
	for _, id := range ids {
		if tts[id].Mode == "SEATED" && qty[id] > 0 {
			got, err := bestAvailable(ctx, tx, r.ShowID, h.ID, id, qty[id])
			if err != nil {
				return Hold{}, err
			}
			seats = append(seats, got...)
		}
	}
	sortSeats(seats)
	seatIDsHeld := make([]string, len(seats))
	for i, s := range seats {
		id, label := s.ID, s.label()
		seatIDsHeld[i] = id
		h.Items = append(h.Items, HeldItem{TicketTypeID: s.TicketTypeID, ShowSeatID: &id, SeatLabel: &label,
			UnitPrice: tts[s.TicketTypeID].Price})
	}

	// Step 5 — outbox, same tx.
	if err := outbox.Add(ctx, tx, "hold", holdKey(r.OrderID, h.ID), "inventory.hold.created", map[string]any{
		"holdId": h.ID, "orderId": r.OrderID, "showId": r.ShowID, "customerId": r.CustomerID,
		"expiresAt": h.ExpiresAt, "totalQty": total, "lines": lines, "seatIds": seatIDsHeld,
	}); err != nil {
		return Hold{}, err
	}
	return h, nil
}

// hasSeated: some item asks for best-available seats.
func hasSeated(tts map[string]ttInfo, qty map[string]int) bool {
	for id, q := range qty {
		if q > 0 && tts[id].Mode == "SEATED" {
			return true
		}
	}
	return false
}

// unionSorted returns the keys of a and b, sorted ascending (lock order).
func unionSorted(a, b map[string]int) []string {
	set := map[string]bool{}
	for k := range a {
		set[k] = true
	}
	for k := range b {
		set[k] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// quotaUsed reads held + sold of the customer's quota row without locking (0 when there is none).
func quotaUsed(ctx context.Context, tx pgx.Tx, showID, customerID string) (int, error) {
	var used int
	err := tx.QueryRow(ctx, `SELECT held_qty + sold_qty FROM customer_show_quota WHERE show_id = $1 AND customer_id = $2`,
		showID, customerID).Scan(&used)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return used, err
}

// mergeItems sums quantities per ticket type and returns the ids sorted ascending (lock order).
func mergeItems(items []Item) (map[string]int, []string, error) {
	qty := map[string]int{}
	for _, it := range items {
		u, err := uuid.Parse(it.TicketTypeID)
		if err != nil {
			return nil, nil, ticketTypeNotFound(it.TicketTypeID)
		}
		if it.Qty <= 0 {
			return nil, nil, quantityLimit("ORDER_MIN", 1, nil)
		}
		qty[u.String()] += it.Qty
	}
	ids := make([]string, 0, len(qty))
	for id := range qty {
		ids = append(ids, id)
	}
	sort.Strings(ids) // canonical lowercase hex: string order = uuid order in Postgres
	return qty, ids, nil
}

func readTicketTypes(ctx context.Context, tx pgx.Tx, showID string, ids []string) (map[string]ttInfo, error) {
	rows, err := tx.Query(ctx, `SELECT id::text, show_id::text, mode::text, status, price, min_per_order, max_per_order,
        inventory_buckets, sale_starts_at, now() >= sale_starts_at, now() < sale_ends_at
      FROM ticket_type WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ttInfo, error) {
		var t ttInfo
		return t, r.Scan(&t.ID, &t.ShowID, &t.Mode, &t.Status, &t.Price, &t.Min, &t.Max, &t.Buckets,
			&t.SaleStartsAt, &t.Started, &t.NotEnded)
	})
	if err != nil {
		return nil, err
	}
	m := make(map[string]ttInfo, len(list))
	for _, t := range list {
		m[t.ID] = t
	}
	for _, id := range ids {
		if t, ok := m[id]; !ok || t.ShowID != showID {
			return nil, ticketTypeNotFound(id)
		}
	}
	return m, nil
}

func saleOpen(tt ttInfo) error {
	switch {
	case tt.Status != "ACTIVE":
		return salesClosed("PAUSED", nil)
	case !tt.Started:
		return salesClosed("NOT_STARTED", map[string]any{"saleStartsAt": tt.SaleStartsAt})
	case !tt.NotEnded:
		return salesClosed("ENDED", nil)
	}
	return nil
}

func activeOrderExists(ctx context.Context, tx pgx.Tx, showID, customerID string) error {
	var orderID string
	err := tx.QueryRow(ctx, `SELECT order_id::text FROM hold WHERE show_id = $1 AND customer_id = $2 AND status = 'ACTIVE'`,
		showID, customerID).Scan(&orderID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return newErr(409, "ACTIVE_ORDER_EXISTS", map[string]any{"orderId": orderID})
}

// holdGA is 01 §3.4 step 3 for an unbucketed GA type.
func holdGA(ctx context.Context, tx pgx.Tx, showID string, tt ttInfo, qty int) error {
	var remaining int
	err := tx.QueryRow(ctx, `UPDATE ticket_type
         SET held_count = held_count + $3, updated_at = now()
       WHERE id = $1 AND show_id = $2 AND mode = 'GA' AND status = 'ACTIVE'
         AND now() >= sale_starts_at AND now() < sale_ends_at
         AND held_count + sold_count + $3 <= capacity
      RETURNING capacity - held_count - sold_count`, tt.ID, showID, qty).Scan(&remaining)
	if errors.Is(err, pgx.ErrNoRows) {
		return classifyShortage(ctx, tx, tt.ID, qty)
	}
	return err
}

// classifyShortage explains a 0-row counter update without locking: SALES_CLOSED (paused / window moved
// under us), SOLD_OUT, or INSUFFICIENT_QUANTITY with details.remaining when remaining ≤ max_per_order. With
// buckets a hold takes one bucket, so when the total would fit but no single bucket does (fragmented),
// remaining is the most one order can get now: the largest bucket room.
func classifyShortage(ctx context.Context, tx pgx.Tx, ttID string, qty int) error {
	var t ttInfo
	var remaining, perOrder int
	err := tx.QueryRow(ctx, `SELECT tt.status, tt.sale_starts_at, now() >= tt.sale_starts_at, now() < tt.sale_ends_at,
        tt.max_per_order, b.total, b.best
      FROM ticket_type tt
      CROSS JOIN LATERAL (
        SELECT coalesce(sum(capacity - held_count - sold_count), 0)::int AS total,
               coalesce(max(capacity - held_count - sold_count), 0)::int AS best
          FROM ticket_type_bucket WHERE ticket_type_id = tt.id AND tt.inventory_buckets > 1
        HAVING tt.inventory_buckets > 1
        UNION ALL
        SELECT tt.capacity - tt.held_count - tt.sold_count, tt.capacity - tt.held_count - tt.sold_count
         WHERE tt.inventory_buckets = 1) b
     WHERE tt.id = $1`, ttID).
		Scan(&t.Status, &t.SaleStartsAt, &t.Started, &t.NotEnded, &t.Max, &remaining, &perOrder)
	if err != nil {
		return err
	}
	if err := saleOpen(t); err != nil {
		return err
	}
	if remaining <= 0 {
		return soldOut()
	}
	d := map[string]any{}
	if remaining >= qty { // fragmented buckets
		remaining = perOrder
	}
	if remaining < qty && remaining <= t.Max {
		d["remaining"] = remaining
	}
	return newErr(409, "INSUFFICIENT_QUANTITY", d)
}
