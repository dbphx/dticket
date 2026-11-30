package catalog

// Availability projection (plan services-split Task 11, Consumer groups: catalog.availability): commerce's
// periodic snapshots of what is left to sell per show (inventory.availability on
// dticket.commerce.availability.v1, key = show id) → catalog.availability_proj, newest as_of wins. The
// public event detail reads its ticket types' "available" there (AVAILABILITY_SOURCE=projection, the default;
// tables = the rollback, commerce's counters read directly). A failing record goes to the group's DLQ after
// 5 tries: a later snapshot of the same show replaces it anyway.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
)

const (
	AvailabilityGroup     = "catalog.availability"
	TopicAvailability     = "dticket.commerce.availability.v1"
	AvailabilityEventType = "inventory.availability"
)

// AvailabilitySource is AVAILABILITY_SOURCE: where the public catalog reads "available".
type AvailabilitySource string

const (
	// AvailabilityFromProjection (the default; the zero value): catalog.availability_proj.
	AvailabilityFromProjection AvailabilitySource = "projection"
	// AvailabilityFromTables (the rollback): commerce's ticket_type / ticket_type_bucket counters.
	AvailabilityFromTables AvailabilitySource = "tables"
)

// Projection reports whether s reads the projection (anything but tables: the zero value too).
func (s AvailabilitySource) Projection() bool { return s != AvailabilityFromTables }

// AvailabilityProjection is the consumer of the group.
type AvailabilityProjection struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
}

// Config is the kafkax consumer of the group (DLQ after 5 tries).
func (p *AvailabilityProjection) Config(brokers []string) kafkax.ConsumerConfig {
	return kafkax.ConsumerConfig{Brokers: brokers, Group: AvailabilityGroup, Topics: []string{TopicAvailability},
		DLQ: true, Handle: p.Handle, Log: p.Log}
}

var discardUnknown = protojson.UnmarshalOptions{DiscardUnknown: true}

// Handle applies one record (as_of guard: a redelivered or older snapshot changes nothing). An undecodable
// record, or one whose show is not its key, is kafkax.ErrPermanent (straight to the DLQ).
func (p *AvailabilityProjection) Handle(ctx context.Context, r kafkax.Record) error {
	if t := r.EventType(); t != "" && t != AvailabilityEventType {
		return nil
	}
	var a eventsv1.Availability
	if err := discardUnknown.Unmarshal(r.Value, &a); err != nil {
		return fmt.Errorf("catalog availability: decode: %v: %w", err, kafkax.ErrPermanent)
	}
	if _, err := uuid.Parse(a.GetShowId()); err != nil || a.GetShowId() != r.Key || a.GetAsOf() <= 0 {
		return fmt.Errorf("catalog availability: snapshot of key %q is malformed: %w", r.Key, kafkax.ErrPermanent)
	}
	if _, err := uuid.Parse(a.GetEventId()); err != nil {
		return fmt.Errorf("catalog availability: snapshot of show %s has no event: %w", r.Key, kafkax.ErrPermanent)
	}
	_, err := ApplyAvailability(ctx, p.Pool, &a)
	return err
}

// ttAvailability is one ticket type in availability_proj.ticket_types ({id: {capacity, available}}).
type ttAvailability struct {
	Capacity  int64 `json:"capacity"`
	Available int64 `json:"available"`
}

type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// ApplyAvailability stores a when it is newer than the show's row (as_of). applied is false for a same or
// older snapshot.
func ApplyAvailability(ctx context.Context, db execer, a *eventsv1.Availability) (applied bool, err error) {
	tts := make(map[string]ttAvailability, len(a.GetTicketTypes()))
	for _, t := range a.GetTicketTypes() {
		tts[t.GetTicketTypeId()] = ttAvailability{Capacity: t.GetCapacity(), Available: t.GetAvailable()}
	}
	b, err := json.Marshal(tts)
	if err != nil {
		return false, err
	}
	tag, err := db.Exec(ctx, `INSERT INTO catalog.availability_proj AS p (show_id, event_id, as_of, ticket_types, seats_available, updated_at)
      VALUES ($1, $2, $3, $4, $5, now())
      ON CONFLICT (show_id) DO UPDATE SET event_id = EXCLUDED.event_id, as_of = EXCLUDED.as_of, ticket_types = EXCLUDED.ticket_types,
        seats_available = EXCLUDED.seats_available, updated_at = now()
      WHERE p.as_of < EXCLUDED.as_of`, a.GetShowId(), a.GetEventId(), a.GetAsOf(), string(b), a.GetSeatsAvailable())
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
