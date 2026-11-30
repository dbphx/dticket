// Package availability publishes what is left to sell per show (plan services-split Task 11): every Period
// the shows whose ticket_type, ticket_type_bucket or show_seat rows changed since the last run get a fresh
// snapshot, inventory.availability on dticket.commerce.availability.v1 (key = show id, compacted). It is a
// periodic publisher, not the outbox: the snapshot is state, a newer one replaces an older one, and nothing
// on the buy path waits for it. Consumers keep the newest by as_of (catalog.availability, and the waiting
// room's from Task 13).
//
// One run at a time across instances (jobs.Runner.EveryMax, lease inventory.availability), so as_of, the
// database's clock_timestamp() at the start of the run, grows from run to run for every show. A changed row
// is found by its updated_at; a transaction may commit after a later run started, so each run looks back
// Overlap before the previous run's start (republishing a show is harmless). The first run of a process
// publishes every show.
package availability

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
)

const (
	// Topic is the availability topic (compacted, key = show id).
	Topic = "dticket.commerce.availability.v1"
	// EventType is the dt-event-type of a snapshot.
	EventType = "inventory.availability"
	// LeaseName is the periodic_lease of the publisher.
	LeaseName = "inventory.availability"
	// Period is how often it runs.
	Period = 500 * time.Millisecond
	// MaxRun bounds one run (the lease).
	MaxRun = 10 * time.Second
	// Overlap is how far before the previous run's start a run looks for changes: longer than any inventory
	// transaction (an admin write waits at most 5 s for its locks).
	Overlap = 10 * time.Second
	// batch is the most shows one snapshot query reads.
	batch = 200
)

// Producer publishes records synchronously (kafkax.Producer).
type Producer interface {
	PublishSync(ctx context.Context, msgs []kafkax.Message) error
}

// Publisher is the periodic availability publisher. Its zero mark makes the first Run publish every show.
type Publisher struct {
	Pool     *pgxpool.Pool
	Producer Producer
	Log      *slog.Logger

	mu       sync.Mutex
	mark     time.Time        // start of the last successful run (database time); zero: none yet
	lastAsOf map[string]int64 // per show, the as_of last published by this process
	warnedAt time.Time
}

// Run is one run: find the shows changed since mark − Overlap, snapshot them, publish one record per show
// (all changes of a show since the last run coalesce into it). A Kafka failure leaves the mark where it was,
// so the next run publishes the same shows again; it is logged at WARN at most every 30 s and not returned
// (the runner would log every 500 ms).
func (p *Publisher) Run(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var now time.Time
	if err := p.Pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	since := time.Unix(0, 0)
	if !p.mark.IsZero() {
		since = p.mark.Add(-Overlap)
	}
	shows, err := ChangedShows(ctx, p.Pool, since)
	if err != nil {
		return err
	}
	asOf := now.UnixMilli()
	for start := 0; start < len(shows); start += batch {
		ids := shows[start:min(start+batch, len(shows))]
		snaps, err := Snapshot(ctx, p.Pool, ids, asOf)
		if err != nil {
			return err
		}
		msgs := make([]kafkax.Message, 0, len(snaps))
		for _, a := range snaps {
			if last := p.lastAsOf[a.GetShowId()]; a.GetAsOf() <= last { // never backwards within this process
				a.AsOf = last + 1
			}
			m, err := Message(a)
			if err != nil {
				return err
			}
			msgs = append(msgs, m)
		}
		if err := p.Producer.PublishSync(ctx, msgs); err != nil { // also the run's deadline (MaxRun) with Kafka down
			if time.Since(p.warnedAt) > 30*time.Second {
				p.warnedAt = time.Now()
				p.log().Warn("availability: publish failed, retried next run", "shows", len(msgs), "err", err.Error())
			}
			return nil
		}
		if p.lastAsOf == nil {
			p.lastAsOf = map[string]int64{}
		}
		for _, a := range snaps {
			p.lastAsOf[a.GetShowId()] = a.GetAsOf()
		}
	}
	p.mark = now
	return nil
}

func (p *Publisher) log() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.Default()
}

// ChangedShows lists the shows (↑ id) with a ticket_type, ticket_type_bucket or show_seat row updated after
// since.
func ChangedShows(ctx context.Context, pool *pgxpool.Pool, since time.Time) ([]string, error) {
	rows, err := pool.Query(ctx, `SELECT show_id::text FROM ticket_type WHERE updated_at > $1
      UNION SELECT tt.show_id::text FROM ticket_type_bucket b JOIN ticket_type tt ON tt.id = b.ticket_type_id WHERE b.updated_at > $1
      UNION SELECT show_id::text FROM show_seat WHERE updated_at > $1
      ORDER BY 1`, since)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Snapshot reads the availability of shows at asOf: per ticket type its capacity and what is left (GA:
// capacity − held − sold over the type and its buckets, never below 0; SEATED: the seats assigned to it and
// those still available), and the show's available seats. A show commerce has no sale_show row for (no
// event) is left out.
func Snapshot(ctx context.Context, pool *pgxpool.Pool, showIDs []string, asOf int64) ([]*eventsv1.Availability, error) {
	out := []*eventsv1.Availability{}
	if len(showIDs) == 0 {
		return out, nil
	}
	byShow := map[string]*eventsv1.Availability{}
	rows, err := pool.Query(ctx, `SELECT ss.id::text, ss.event_id::text,
       (SELECT count(*) FROM show_seat x WHERE x.show_id = ss.id AND x.status = 'available')
     FROM commerce.sale_show ss WHERE ss.id = ANY($1::uuid[]) ORDER BY ss.id`, showIDs)
	if err != nil {
		return nil, err
	}
	var showID, eventID string
	var seats int64
	if _, err := pgx.ForEachRow(rows, []any{&showID, &eventID, &seats}, func() error {
		a := &eventsv1.Availability{ShowId: showID, EventId: eventID, AsOf: asOf, SeatsAvailable: seats}
		byShow[showID] = a
		out = append(out, a)
		return nil
	}); err != nil {
		return nil, err
	}
	trows, err := pool.Query(ctx, `SELECT tt.show_id::text, tt.id::text,
       CASE WHEN tt.mode = 'GA' THEN coalesce(tt.capacity, 0)
            ELSE (SELECT count(*) FROM show_seat x WHERE x.ticket_type_id = tt.id AND x.status IN ('available', 'held', 'sold')) END,
       CASE WHEN tt.mode = 'GA' THEN greatest(coalesce(tt.capacity, 0) - tt.held_count - tt.sold_count
              - coalesce((SELECT sum(b.held_count + b.sold_count) FROM ticket_type_bucket b WHERE b.ticket_type_id = tt.id), 0), 0)
            ELSE (SELECT count(*) FROM show_seat x WHERE x.ticket_type_id = tt.id AND x.status = 'available') END
     FROM ticket_type tt WHERE tt.show_id = ANY($1::uuid[]) ORDER BY tt.show_id, tt.id`, showIDs)
	if err != nil {
		return nil, err
	}
	var ttID string
	var capacity, available int64
	if _, err := pgx.ForEachRow(trows, []any{&showID, &ttID, &capacity, &available}, func() error {
		if a, ok := byShow[showID]; ok {
			a.TicketTypes = append(a.TicketTypes, &eventsv1.TicketTypeAvailability{TicketTypeId: ttID, Capacity: capacity, Available: available})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// Message is the Kafka record of a: key the show id, value its protojson, the event headers.
func Message(a *eventsv1.Availability) (kafkax.Message, error) {
	b, err := protojson.Marshal(a)
	if err != nil {
		return kafkax.Message{}, fmt.Errorf("availability: %w", err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return kafkax.Message{}, err
	}
	return kafkax.Message{Topic: Topic, Key: a.GetShowId(), Value: b, Headers: map[string]string{
		kafkax.HeaderEventID:    id.String(),
		kafkax.HeaderEventType:  EventType,
		kafkax.HeaderAggregate:  "show",
		kafkax.HeaderSchema:     string(proto.MessageName(a)),
		kafkax.HeaderOccurredAt: time.UnixMilli(a.GetAsOf()).UTC().Format("2006-01-02T15:04:05.000Z07:00"),
	}}, nil
}
