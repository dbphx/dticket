package inventory

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"

	"github.com/jackc/pgx/v5"
)

// Bucketed GA inventory (01 §3.8): with inventory_buckets = N > 1 the counters live in N ticket_type_bucket
// rows and ticket_type.held_count / sold_count stay 0. A hold locks exactly one bucket.

// startBucket is the first bucket a customer probes: hash(customerId) % n (stable, spreads buyers).
func startBucket(customerID string, n int) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(customerID))
	return int(h.Sum32() % uint32(n))
}

const pickBucketSQL = `WITH pick AS (
    SELECT ticket_type_id, bucket_no FROM ticket_type_bucket
     WHERE ticket_type_id = $1 AND held_count + sold_count + $2::int <= capacity
     ORDER BY (bucket_no - $3::int + $4::int) %% $4::int
     LIMIT 1 FOR UPDATE %s
  )
  UPDATE ticket_type_bucket b SET %s = b.%s + $2, updated_at = now()
    FROM pick WHERE b.ticket_type_id = pick.ticket_type_id AND b.bucket_no = pick.bucket_no
     AND b.held_count + b.sold_count + $2 <= b.capacity
  RETURNING b.bucket_no`

// pickBucket adds qty to column (held_count / sold_count) of one bucket with room, probing from start in
// bucket_no order (rotated). skipLocked: SKIP LOCKED probe (hot path) vs. wait for the lock.
func pickBucket(ctx context.Context, tx pgx.Tx, ttID string, qty, start, n int, column string, skipLocked bool) (int, bool, error) {
	skip := ""
	if skipLocked {
		skip = "SKIP LOCKED"
	}
	var b int
	err := tx.QueryRow(ctx, fmt.Sprintf(pickBucketSQL, skip, column, column), ttID, qty, start, n).Scan(&b)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return b, err == nil, err
}

// holdBucket replaces step 3 of 01 §3.4 for a bucketed type: SKIP LOCKED probe from hash(customer) % n, then
// once more waiting for locks; still nothing → classify (SOLD_OUT / INSUFFICIENT_QUANTITY / SALES_CLOSED).
// The bucket SQL does not re-check ticket_type.status / sale window: a pause reaches ticket_type through
// commerce's ApplyEventState (catalog's push before the admin route answers), which takes sale_event FOR
// UPDATE first. Under SALE_STATE_SOURCE=projection that waits for our LockForSale FOR SHARE on sale_event, and
// our earlier non-locking read of the ticket type ran after that lock, so a pause that has answered is seen
// by every hold that starts after it. (Under the catalog rollback holds share-lock catalog's rows instead: the
// pause applies when the push does, and a bucketed hold that read ACTIVE just before may still complete.)
func holdBucket(ctx context.Context, tx pgx.Tx, tt ttInfo, qty int, customerID string) (int, error) {
	start := startBucket(customerID, tt.Buckets)
	for _, skip := range []bool{true, false} {
		b, ok, err := pickBucket(ctx, tx, tt.ID, qty, start, tt.Buckets, "held_count", skip)
		if err != nil || ok {
			return b, err
		}
	}
	return 0, classifyShortage(ctx, tx, tt.ID, qty)
}

// InitBuckets splits ticket_type.capacity evenly into inventory_buckets rows (the remainder goes to the lowest
// bucket_no), the admin step before ON_SALE (01 §3.8). Lock order: ticket_type FOR UPDATE, then buckets.
// Idempotent when the buckets already match; refuses when the type already has held / sold tickets.
func InitBuckets(ctx context.Context, tx pgx.Tx, ticketTypeID string) error {
	var n, capacity, held, sold int
	var mode string
	if err := tx.QueryRow(ctx, `SELECT mode::text, inventory_buckets, coalesce(capacity, 0), held_count, sold_count
      FROM ticket_type WHERE id = $1 FOR UPDATE`, ticketTypeID).Scan(&mode, &n, &capacity, &held, &sold); err != nil {
		return err
	}
	if mode != "GA" || n <= 1 {
		return fmt.Errorf("inventory: InitBuckets on %s: mode %s, %d bucket(s)", ticketTypeID, mode, n)
	}
	var count, sum int
	if err := tx.QueryRow(ctx, `SELECT count(*), coalesce(sum(capacity), 0) FROM ticket_type_bucket WHERE ticket_type_id = $1`,
		ticketTypeID).Scan(&count, &sum); err != nil {
		return err
	}
	if count > 0 {
		if count == n && sum == capacity {
			return nil
		}
		return fmt.Errorf("inventory: InitBuckets on %s: %d buckets with capacity %d already exist", ticketTypeID, count, sum)
	}
	if held+sold > 0 {
		return fmt.Errorf("inventory: InitBuckets on %s: %d tickets already held/sold", ticketTypeID, held+sold)
	}
	_, err := tx.Exec(ctx, `INSERT INTO ticket_type_bucket (ticket_type_id, bucket_no, capacity)
      SELECT $1, g, $2::int / $3::int + CASE WHEN g < $2::int % $3::int THEN 1 ELSE 0 END
        FROM generate_series(0, $3::int - 1) g`,
		ticketTypeID, capacity, n)
	return err
}

// releaseSoldBuckets removes qty sold tickets from a bucketed type. Sold tickets are fungible across buckets
// (an order_item does not record its bucket), so it takes them from buckets with sold_count > 0 in bucket_no
// order, locking every bucket ↑ bucket_no first. restock=false also removes the seats from capacity.
func releaseSoldBuckets(ctx context.Context, tx pgx.Tx, ttID string, qty int, restock bool) error {
	rows, err := tx.Query(ctx, `SELECT bucket_no, sold_count FROM ticket_type_bucket WHERE ticket_type_id = $1
      ORDER BY bucket_no FOR UPDATE`, ttID)
	if err != nil {
		return err
	}
	bs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]int, error) {
		var v [2]int
		return v, r.Scan(&v[0], &v[1])
	})
	if err != nil {
		return err
	}
	left := qty
	for _, b := range bs {
		take := min(left, b[1])
		if take == 0 {
			continue
		}
		capDelta := 0
		if !restock {
			capDelta = take
		}
		if _, err := tx.Exec(ctx, `UPDATE ticket_type_bucket SET sold_count = sold_count - $3, capacity = capacity - $4, updated_at = now()
          WHERE ticket_type_id = $1 AND bucket_no = $2`, ttID, b[0], take, capDelta); err != nil {
			return err
		}
		if left -= take; left == 0 {
			return nil
		}
	}
	return fmt.Errorf("inventory: releaseSold on %s: %d of %d sold tickets not found in buckets", ttID, left, qty)
}
