package adapters

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PgEventAvailability is status.events (spec 06 §7.1) from the catalog (spec 01): the listed events on sale
// (or just sold out), soonest first, with AVAILABLE | LOW | SOLD_OUT from what is left of them — GA counters
// (with buckets) and the seats still free. Cached 5 s like the file source; a failed read keeps the last good
// list (the status page must not break because the catalog is slow).
type PgEventAvailability struct {
	pool  *pgxpool.Pool
	clock func() int64 // ms

	mu    sync.Mutex
	has   bool
	at    int64
	cache []EventAvailability
}

func NewPgEventAvailability(pool *pgxpool.Pool, clock func() int64) *PgEventAvailability {
	if clock == nil {
		clock = func() int64 { return time.Now().UnixMilli() }
	}
	return &PgEventAvailability{pool: pool, clock: clock}
}

// lowShare: at most this share of the tickets left reads as LOW ("sắp hết").
const lowShare = 0.1

// AvailabilityStatus is the label for what is left: SOLD_OUT at 0 (or the event says so), LOW at ≤ 10 %.
func AvailabilityStatus(eventStatus string, left, total int64) string {
	switch {
	case eventStatus == "SOLD_OUT" || (total > 0 && left <= 0):
		return "SOLD_OUT"
	case total > 0 && float64(left) <= float64(total)*lowShare:
		return "LOW"
	default:
		return "AVAILABLE"
	}
}

// eventAvailabilitySQL reads catalog's events / shows and commerce's counters across the schemas: the
// AVAILABILITY_SOURCE=tables rollback since plan services-split Task 13 (ProjEventAvailability is the default);
// svc_waitingroom then needs ops/grant-commerce-outbox-to-wr.sql.
const eventAvailabilitySQL = `
WITH ga AS (
  SELECT s.event_id, sum(tt.capacity)::bigint AS total,
         sum(greatest(tt.capacity - tt.held_count - tt.sold_count
           - coalesce((SELECT sum(b.held_count + b.sold_count) FROM commerce.ticket_type_bucket b WHERE b.ticket_type_id = tt.id), 0), 0))::bigint AS left_
    FROM commerce.ticket_type tt JOIN catalog.show s ON s.id = tt.show_id
   WHERE tt.mode = 'GA' AND tt.status = 'ACTIVE' AND s.status = 'SCHEDULED'
   GROUP BY s.event_id),
seated AS (
  SELECT s.event_id, count(*)::bigint AS total, count(*) FILTER (WHERE ss.status = 'available')::bigint AS left_
    FROM commerce.show_seat ss JOIN catalog.show s ON s.id = ss.show_id
   WHERE ss.ticket_type_id IS NOT NULL AND s.status = 'SCHEDULED'
   GROUP BY s.event_id)
SELECT e.id::text, e.slug, e.title, e.status::text,
       coalesce(ga.left_, 0) + coalesce(seated.left_, 0), coalesce(ga.total, 0) + coalesce(seated.total, 0)
  FROM catalog.event e LEFT JOIN ga ON ga.event_id = e.id LEFT JOIN seated ON seated.event_id = e.id
 WHERE e.status IN ('ON_SALE', 'SOLD_OUT') AND e.is_listed
 ORDER BY e.first_show_at NULLS LAST, e.id
 LIMIT 20`

func (p *PgEventAvailability) List(ctx context.Context) ([]EventAvailability, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock()
	if p.has && now-p.at < eventCacheMs {
		return append([]EventAvailability{}, p.cache...), nil
	}
	list, err := p.read(ctx)
	if err != nil {
		list = p.cache // keep the last good list
	}
	if list == nil {
		list = []EventAvailability{}
	}
	p.has, p.at, p.cache = true, now, list
	return append([]EventAvailability{}, list...), nil
}

func (p *PgEventAvailability) read(ctx context.Context) ([]EventAvailability, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := p.pool.Query(ctx, eventAvailabilitySQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EventAvailability{}
	for rows.Next() {
		var e EventAvailability
		var status string
		var left, total int64
		if err := rows.Scan(&e.EventID, &e.Slug, &e.Title, &status, &left, &total); err != nil {
			return nil, err
		}
		e.Status = AvailabilityStatus(status, left, total)
		out = append(out, e)
	}
	return out, rows.Err()
}
