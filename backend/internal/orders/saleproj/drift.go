package saleproj

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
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

type catalogEvent struct {
	id, status, title, slug string
	version                 int64
	stopped                 bool
	ttl, maxPer             int
}

type catalogShow struct {
	id, eventID, status string
	startsAt            time.Time
	venue               string
	maxPer              *int
	box                 *string // jsonb text
}

type saleEvent struct {
	version             int64
	status, title, slug *string
	stopped, cancelled  bool
	ttl, maxPer         *int
}

type saleShow struct {
	status, venue *string
	startsAt      *time.Time
	maxPer        *int
	box           *string // jsonb text
}

// Drift compares commerce's sale projection with catalog's tables: the number of events (or shows, for the
// show columns) per kind. Events changed within DriftSettle are left out. catalog and commerce are pools on
// the two services' own databases (search_path catalog and commerce: the SQL is unqualified), read one after
// the other and compared here (each service has its own database since GO-API-147): the audit
// `commerce -check-projection`, with the owner DSNs CATALOG_OWNER_DATABASE_URL and COMMERCE_OWNER_DATABASE_URL.
//
// The two databases are read at different moments (catalog first, then commerce; no snapshot spans two
// databases), so a change committed in between can be counted once: a catalog change made after the catalog
// read and projected before the commerce read shows as descriptive drift (commerce newer than what was read),
// and a sale command committed in commerce between the reads (catalog records it in its own transaction right
// after) as sale-state drift. DriftSettle only filters catalog rows changed in the last 30 s, not these
// windows: a count that does not repeat on the next run is such a transient, not drift; act on repeated runs.
func Drift(ctx context.Context, catalog, commerce *pgxpool.Pool) (map[string]int, error) {
	settle := DriftSettle.Seconds()
	rows, err := catalog.Query(ctx, `SELECT id::text, state_version, status::text, sale_stopped_at IS NOT NULL, title, slug,
         hold_ttl_seconds, max_tickets_per_customer_per_show
       FROM event WHERE updated_at < now() - make_interval(secs => $1::double precision)`, settle)
	if err != nil {
		return nil, err
	}
	events, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (catalogEvent, error) {
		var e catalogEvent
		return e, r.Scan(&e.id, &e.version, &e.status, &e.stopped, &e.title, &e.slug, &e.ttl, &e.maxPer)
	})
	if err != nil {
		return nil, err
	}
	rows, err = catalog.Query(ctx, `SELECT s.id::text, s.event_id::text, s.status::text, s.starts_at, v.name,
         s.max_tickets_per_customer, CASE WHEN s.seatmap_view_box IS NULL THEN NULL ELSE to_jsonb(s.seatmap_view_box)::text END
       FROM show s JOIN venue v ON v.id = s.venue_id JOIN event e ON e.id = s.event_id
      WHERE e.updated_at < now() - make_interval(secs => $1::double precision)`, settle)
	if err != nil {
		return nil, err
	}
	shows, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (catalogShow, error) {
		var s catalogShow
		return s, r.Scan(&s.id, &s.eventID, &s.status, &s.startsAt, &s.venue, &s.maxPer, &s.box)
	})
	if err != nil {
		return nil, err
	}

	eventIDs := make([]string, len(events))
	for i, e := range events {
		eventIDs[i] = e.id
	}
	rows, err = commerce.Query(ctx, `SELECT id::text, version, status, sale_stopped, cancelled, title, slug, hold_ttl_seconds,
         max_per_customer_per_show FROM sale_event WHERE id = ANY($1::uuid[])`, eventIDs)
	if err != nil {
		return nil, err
	}
	sale := map[string]saleEvent{}
	var id string
	var se saleEvent
	if _, err := pgx.ForEachRow(rows, []any{&id, &se.version, &se.status, &se.stopped, &se.cancelled, &se.title, &se.slug,
		&se.ttl, &se.maxPer}, func() error {
		sale[id] = se
		return nil
	}); err != nil {
		return nil, err
	}
	showIDs := make([]string, len(shows))
	for i, s := range shows {
		showIDs[i] = s.id
	}
	rows, err = commerce.Query(ctx, `SELECT id::text, status, starts_at, venue_name, max_per_customer, seatmap_view_box::text
       FROM sale_show WHERE id = ANY($1::uuid[])`, showIDs)
	if err != nil {
		return nil, err
	}
	saleShows := map[string]saleShow{}
	var ss saleShow
	if _, err := pgx.ForEachRow(rows, []any{&id, &ss.status, &ss.startsAt, &ss.venue, &ss.maxPer, &ss.box}, func() error {
		saleShows[id] = ss
		return nil
	}); err != nil {
		return nil, err
	}

	d := map[string]int{DriftMissing: 0, DriftVersion: 0, DriftDescriptive: 0, DriftSaleState: 0}
	applied := map[string]bool{} // events whose version commerce applied: their shows are compared
	for _, e := range events {
		s, ok := sale[e.id]
		switch {
		case !ok:
			d[DriftMissing]++
			continue
		case s.version < e.version:
			d[DriftVersion]++
		default:
			applied[e.id] = true
			catCancelled := e.status == "CANCELLED"
			if s.cancelled == catCancelled && (!eqStr(s.status, e.status) || !eqStr(s.title, e.title) ||
				!eqStr(s.slug, e.slug) || !eqInt(s.ttl, &e.ttl) || !eqInt(s.maxPer, &e.maxPer)) {
				d[DriftDescriptive]++
			}
		}
		if s.stopped != e.stopped || s.cancelled != (e.status == "CANCELLED") {
			d[DriftSaleState]++
		}
	}
	for _, c := range shows {
		if !applied[c.eventID] {
			continue // an unapplied event is DriftVersion (or DriftMissing) already
		}
		s, ok := saleShows[c.id]
		if !ok {
			d[DriftDescriptive]++
			continue
		}
		catCancelled := c.status == "CANCELLED"
		// a show row without a status (a command's placeholder) disagrees on the sale state, never on the columns
		if s.status == nil || (*s.status == "CANCELLED") != catCancelled {
			d[DriftSaleState]++
			continue
		}
		if *s.status != c.status || s.startsAt == nil || !s.startsAt.Equal(c.startsAt) || !eqStr(s.venue, c.venue) ||
			!eqInt(s.maxPer, c.maxPer) || !eqPtr(s.box, c.box) {
			d[DriftDescriptive]++
		}
	}
	return d, nil
}

// eqStr: a nullable column equals a NOT NULL one (IS NOT DISTINCT FROM).
func eqStr(a *string, b string) bool { return a != nil && *a == b }

func eqInt(a, b *int) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func eqPtr(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
