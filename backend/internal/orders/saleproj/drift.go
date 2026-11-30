package saleproj

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Drift kinds (commerce -check-projection).
const (
	// DriftMissing: a catalog event commerce has no row for.
	DriftMissing = "missing"
	// DriftVersion: commerce's row is below the event's state_version (a snapshot not applied).
	DriftVersion = "version"
	// DriftDescriptive: same version, but a descriptive column differs (event or show; a show missing from
	// commerce counts here too).
	DriftDescriptive = "descriptive"
	// DriftSaleState: stopped / cancelled (event) or a show's CANCELLED differ: a command and catalog's record
	// of it disagree (a failure between the two transactions that the admin has not retried).
	DriftSaleState = "sale_state"
)

// DriftSettle is how long a catalog change may be in flight (relay lag, or the gap between commerce's command
// and catalog's transaction) before it counts.
const DriftSettle = 30 * time.Second

// Drift compares commerce's sale projection with the catalog tables: the number of events (or shows, for the
// show columns) per kind. Events changed within DriftSettle are left out. It reads both schemas, so since the
// catalog extraction (plan services-split Task 12) neither service's role can run it: it is the audit
// `commerce -check-projection` (an owner DSN), no longer a periodic task of commerce.
func Drift(ctx context.Context, pool *pgxpool.Pool) (map[string]int, error) {
	var missing, version, descEvent, saleEvent, descShow, saleShow int
	err := pool.QueryRow(ctx, `WITH e AS (
         SELECT e.id, e.state_version, e.status::text AS status, e.sale_stopped_at IS NOT NULL AS stopped, e.title, e.slug,
                e.hold_ttl_seconds, e.max_tickets_per_customer_per_show AS max_per
           FROM catalog.event e WHERE e.updated_at < now() - make_interval(secs => $1::double precision)
       ), j AS (
         SELECT e.*, se.id AS sid, se.version, se.status AS sstatus, se.sale_stopped, se.cancelled, se.title AS stitle,
                se.slug AS sslug, se.hold_ttl_seconds AS sttl, se.max_per_customer_per_show AS smax
           FROM e LEFT JOIN commerce.sale_event se ON se.id = e.id
       )
       SELECT count(*) FILTER (WHERE sid IS NULL),
              count(*) FILTER (WHERE sid IS NOT NULL AND version < state_version),
              count(*) FILTER (WHERE sid IS NOT NULL AND version >= state_version
                AND (sstatus IS DISTINCT FROM status OR stitle IS DISTINCT FROM title OR sslug IS DISTINCT FROM slug
                     OR sttl IS DISTINCT FROM hold_ttl_seconds OR smax IS DISTINCT FROM max_per)
                AND cancelled = (status = 'CANCELLED')),
              count(*) FILTER (WHERE sid IS NOT NULL AND (sale_stopped <> stopped OR cancelled <> (status = 'CANCELLED')))
         FROM j`, DriftSettle.Seconds()).Scan(&missing, &version, &descEvent, &saleEvent)
	if err != nil {
		return nil, err
	}
	// the shows of events whose version is applied (an unapplied one is DriftVersion already)
	err = pool.QueryRow(ctx, `WITH s AS (
         SELECT s.id, s.status::text AS status, s.starts_at, v.name AS venue_name, s.max_tickets_per_customer AS max_per,
                CASE WHEN s.seatmap_view_box IS NULL THEN NULL ELSE to_jsonb(s.seatmap_view_box) END AS box
           FROM catalog.show s JOIN catalog.venue v ON v.id = s.venue_id JOIN catalog.event e ON e.id = s.event_id
           JOIN commerce.sale_event se ON se.id = e.id AND se.version >= e.state_version
          WHERE e.updated_at < now() - make_interval(secs => $1::double precision)
       )
       SELECT count(*) FILTER (WHERE ss.id IS NULL OR ((ss.status = 'CANCELLED') = (s.status = 'CANCELLED')
                AND (ss.status IS DISTINCT FROM s.status OR ss.starts_at IS DISTINCT FROM s.starts_at
                     OR ss.venue_name IS DISTINCT FROM s.venue_name OR ss.max_per_customer IS DISTINCT FROM s.max_per
                     OR ss.seatmap_view_box IS DISTINCT FROM s.box))),
              count(*) FILTER (WHERE ss.id IS NOT NULL AND (ss.status = 'CANCELLED') IS DISTINCT FROM (s.status = 'CANCELLED'))
         FROM s LEFT JOIN commerce.sale_show ss ON ss.id = s.id`, DriftSettle.Seconds()).Scan(&descShow, &saleShow)
	if err != nil {
		return nil, err
	}
	return map[string]int{DriftMissing: missing, DriftVersion: version, DriftDescriptive: descEvent + descShow,
		DriftSaleState: saleEvent + saleShow}, nil
}
