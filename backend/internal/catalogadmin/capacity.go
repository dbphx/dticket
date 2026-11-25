package catalogadmin

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

const maxBuckets = 64

// applyCapacity is the bucket-aware part of a ticket type PATCH (spec 07 §5.2, 01 §3.8). The caller holds
// event → show → ticket_type FOR UPDATE (lockTT). It validates a new capacity and / or a new inventory_buckets
// against held + sold, and keeps ticket_type_bucket rows in step; the ticket_type columns themselves are written
// by the caller. Lock order here: ticket_type (held) → every bucket ↑ bucket_no.
//
//   - inventory_buckets changes only when held + sold = 0 (ticket type and all buckets): the old rows are
//     deleted and n new rows are created splitting the capacity (remainder to the lowest bucket_no); none when n = 1.
//   - capacity with n > 1: capacity_i := committed_i + equal share of (newCapacity − Σ committed), remainder to
//     the lowest bucket_no, so capacity_i ≥ committed_i and Σ capacity_i = newCapacity.
//   - capacity with n = 1: newCapacity ≥ held + sold of the ticket type row.
func applyCapacity(ctx context.Context, t pgx.Tx, id string, capacity, buckets *int64) error {
	if capacity == nil && buckets == nil {
		return nil
	}
	var n int
	var mode string
	var curCap *int64
	var ttCommitted int64
	if err := t.QueryRow(ctx, `SELECT inventory_buckets, mode::text, capacity, held_count + sold_count
      FROM ticket_type WHERE id = $1`, id).Scan(&n, &mode, &curCap, &ttCommitted); err != nil {
		return err
	}
	if mode == "SEATED" {
		what := "capacity: a SEATED ticket type has no capacity: its seats are assigned on the seat map"
		if capacity == nil {
			what = "inventoryBuckets: a SEATED ticket type has no inventory buckets"
		}
		return fail(400, "VALIDATION_FAILED", "Invalid request.", map[string]any{"issues": []string{what}})
	}
	// every bucket, ↑ bucket_no (07 §5.2)
	rows, err := t.Query(ctx, `SELECT bucket_no, held_count + sold_count FROM ticket_type_bucket
      WHERE ticket_type_id = $1 ORDER BY bucket_no FOR UPDATE`, id)
	if err != nil {
		return err
	}
	committedBy, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (int64, error) {
		var no int16
		var c int64
		return c, r.Scan(&no, &c)
	})
	if err != nil {
		return err
	}
	committed := ttCommitted
	for _, c := range committedBy {
		committed += c
	}
	newCap := int64(0)
	if capacity != nil {
		newCap = *capacity
	} else if curCap != nil {
		newCap = *curCap
	}
	if capacity != nil && newCap < committed {
		return fail(409, "CAPACITY_BELOW_COMMITTED", "Capacity cannot go below the tickets held and sold.",
			map[string]any{"committed": committed})
	}

	if buckets != nil && int(*buckets) != n {
		if committed > 0 {
			return fail(409, "BUCKETS_CHANGE_NEEDS_EMPTY", "Inventory buckets can only change while nothing is held or sold.",
				map[string]any{"committed": committed})
		}
		if _, err := t.Exec(ctx, `DELETE FROM ticket_type_bucket WHERE ticket_type_id = $1`, id); err != nil {
			return err
		}
		if *buckets > 1 {
			return insertBuckets(ctx, t, id, newCap, int(*buckets))
		}
		return nil
	}
	if capacity == nil || n <= 1 {
		return nil
	}
	// n > 1: redistribute the free space over the locked buckets
	if len(committedBy) != n {
		return errors.New("catalogadmin: ticket type has inventory_buckets > 1 but a different number of bucket rows")
	}
	free := newCap - committed
	q, rem := free/int64(n), free%int64(n)
	for i, c := range committedBy {
		share := q
		if int64(i) < rem {
			share++
		}
		if _, err := t.Exec(ctx, `UPDATE ticket_type_bucket SET capacity = $3 WHERE ticket_type_id = $1 AND bucket_no = $2`,
			id, i, c+share); err != nil {
			return err
		}
	}
	return nil
}

// insertBuckets splits capacity into n rows, the remainder going to the lowest bucket_no (same split as
// inventory.InitBuckets).
func insertBuckets(ctx context.Context, t pgx.Tx, id string, capacity int64, n int) error {
	_, err := t.Exec(ctx, `INSERT INTO ticket_type_bucket (ticket_type_id, bucket_no, capacity)
      SELECT $1, g, $2::int / $3::int + CASE WHEN g < $2::int % $3::int THEN 1 ELSE 0 END
        FROM generate_series(0, $3::int - 1) g`, id, capacity, n)
	return err
}
