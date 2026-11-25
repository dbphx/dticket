package inventory

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// Violation is one row returned by an invariant query of 01 §8.3: Invariant names the check, Ref the row.
type Violation struct {
	Invariant string
	Ref       string
}

// invariants are the 01 §8.3 queries (each returns one text column, the offending row), plus the bucket
// counterparts §3.8 implies. I5 (seat ↔ ticket) is skipped: tickets (spec 03) are out of scope.
var invariants = []struct{ name, sql string }{
	{"I1 GA oversold", `SELECT id::text FROM ticket_type WHERE mode = 'GA' AND held_count + sold_count > capacity`},
	{"I1 bucket oversold", `SELECT ticket_type_id::text || '/' || bucket_no FROM ticket_type_bucket
      WHERE held_count + sold_count > capacity`},
	{"I1 buckets ≠ ticket_type", `SELECT tt.id::text FROM ticket_type tt
      LEFT JOIN (SELECT ticket_type_id, count(*) n, sum(capacity) c FROM ticket_type_bucket GROUP BY 1) b ON b.ticket_type_id = tt.id
     WHERE tt.mode = 'GA' AND tt.inventory_buckets > 1
       AND (coalesce(b.n, 0) <> tt.inventory_buckets OR coalesce(b.c, 0) <> tt.capacity
            OR tt.held_count <> 0 OR tt.sold_count <> 0)`},
	{"I2 held_count ≠ ACTIVE holds", `SELECT tt.id::text FROM ticket_type tt
      LEFT JOIN (SELECT hl.ticket_type_id, sum(hl.qty) q FROM hold_line hl JOIN hold h ON h.id = hl.hold_id
                  WHERE h.status = 'ACTIVE' GROUP BY 1) a ON a.ticket_type_id = tt.id
     WHERE tt.mode = 'GA' AND tt.inventory_buckets = 1 AND tt.held_count <> coalesce(a.q, 0)`},
	{"I2 bucket held_count ≠ ACTIVE holds", `SELECT b.ticket_type_id::text || '/' || b.bucket_no FROM ticket_type_bucket b
      JOIN ticket_type tt ON tt.id = b.ticket_type_id
      LEFT JOIN (SELECT hl.ticket_type_id, hl.bucket_no, sum(hl.qty) q FROM hold_line hl JOIN hold h ON h.id = hl.hold_id
                  WHERE h.status = 'ACTIVE' GROUP BY 1, 2) a ON a.ticket_type_id = b.ticket_type_id AND a.bucket_no = b.bucket_no
     WHERE tt.inventory_buckets > 1 AND b.held_count <> coalesce(a.q, 0)`},
	{"I2 hold line on a missing bucket", `SELECT DISTINCT hl.ticket_type_id::text || '/' || hl.bucket_no FROM hold_line hl
      JOIN hold h ON h.id = hl.hold_id JOIN ticket_type tt ON tt.id = hl.ticket_type_id
      LEFT JOIN ticket_type_bucket b ON b.ticket_type_id = hl.ticket_type_id AND b.bucket_no = hl.bucket_no
     WHERE h.status = 'ACTIVE' AND tt.mode = 'GA' AND tt.inventory_buckets > 1 AND b.ticket_type_id IS NULL`},
	// I3: GA sold = live order_items of paid orders (the "view of 02": orders PAID / FULFILLED /
	// PARTIALLY_REFUNDED, items not REFUNDED). Convert / reacquire run in orders' → PAID tx; releaseSold runs
	// in the tx that marks the items REFUNDED.
	{"I3 sold_count ≠ paid order items", `SELECT tt.id::text FROM ticket_type tt
      LEFT JOIN (SELECT ticket_type_id, sum(sold_count) s FROM ticket_type_bucket GROUP BY 1) b
             ON b.ticket_type_id = tt.id AND tt.inventory_buckets > 1
      LEFT JOIN (SELECT oi.ticket_type_id, count(*) n FROM order_item oi JOIN orders o ON o.id = oi.order_id
                  WHERE o.status IN ('PAID','FULFILLED','PARTIALLY_REFUNDED') AND oi.status <> 'REFUNDED'
                  GROUP BY 1) a ON a.ticket_type_id = tt.id
     WHERE tt.mode = 'GA' AND coalesce(b.s, tt.sold_count) <> coalesce(a.n, 0)`},
	{"I4 held seat without ACTIVE hold", `SELECT s.id::text FROM show_seat s LEFT JOIN hold h ON h.id = s.hold_id
     WHERE s.status = 'held' AND (h.id IS NULL OR h.status <> 'ACTIVE')`},
	{"I4 SEATED line ≠ held seats", `SELECT h.id::text FROM hold h JOIN hold_line hl ON hl.hold_id = h.id
      JOIN ticket_type tt ON tt.id = hl.ticket_type_id
     WHERE h.status = 'ACTIVE' AND tt.mode = 'SEATED'
       AND hl.qty <> (SELECT count(*) FROM show_seat WHERE hold_id = h.id AND ticket_type_id = tt.id)`},
	{"I6 quota ≠ ACTIVE holds", `SELECT q.show_id::text || '/' || q.customer_id FROM customer_show_quota q
      LEFT JOIN (SELECT show_id, customer_id, sum(total_qty) q FROM hold WHERE status = 'ACTIVE' GROUP BY 1, 2) a
             USING (show_id, customer_id)
     WHERE q.held_qty <> coalesce(a.q, 0)`},
}

// CheckInvariants runs I1–I4 and I6 of 01 §8.3 and returns every offending row (empty = healthy). Run it in a
// REPEATABLE READ tx (or on a quiet database) to get one consistent snapshot across the queries.
func CheckInvariants(ctx context.Context, q pgxQuerier) ([]Violation, error) {
	var out []Violation
	for _, inv := range invariants {
		rows, err := q.Query(ctx, inv.sql)
		if err != nil {
			return nil, fmt.Errorf("invariant %s: %w", inv.name, err)
		}
		refs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, fmt.Errorf("invariant %s: %w", inv.name, err)
		}
		for _, r := range refs {
			out = append(out, Violation{Invariant: inv.name, Ref: r})
		}
	}
	return out, nil
}
