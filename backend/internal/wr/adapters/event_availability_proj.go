package adapters

// status.events from the waiting room's own projection (plan services-split Task 13, #27; AVAILABILITY_SOURCE=
// projection, the default; tables = PgEventAvailability, the rollback). The consumer group
// waitingroom.availability keeps waitingroom.event_availability, one row per event:
//   - payload.event ← catalog.event.state (dticket.catalog.event-state.v1, key event id): slug, title, status,
//     listed, the first scheduled show's start, and per show whether it is SCHEDULED and its ACTIVE GA and its
//     SEATED ticket types; applied when its version is not older than the row's (the same version again, as the
//     event-state backfill republishes it, is a no-op rewrite).
//   - payload.shows.<showId> ← inventory.availability (dticket.commerce.availability.v1, key show id, every
//     500 ms per changed show): per ticket type capacity / available; applied when its asOf is newer than the
//     show's. Aggregated per event at read time.
// ProjEventAvailability computes the same labels as PgEventAvailability's SQL (TestAvailabilityFromProjection):
// GA = the ACTIVE GA types of the scheduled shows (capacity, what is left); seated = the seats assigned to a
// SEATED type of the scheduled shows (their count, the available ones). One difference: the table version
// counts a blocked seat in the total, the snapshot does not (a LOW threshold a few seats apart).

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
)

const (
	// AvailabilityGroup is the consumer group (DLQ after 5 tries: a later snapshot replaces a lost one).
	AvailabilityGroup = "waitingroom.availability"
	// TopicAvailability is commerce's availability topic (key show id, compacted).
	TopicAvailability = "dticket.commerce.availability.v1"
	// TopicEventState is catalog's event state topic (key event id, compacted).
	TopicEventState = "dticket.catalog.event-state.v1"

	availabilityType = "inventory.availability"
	eventStateType   = "catalog.event.state"
)

// AvailabilitySource is AVAILABILITY_SOURCE for the queue: where status.events comes from.
type AvailabilitySource string

const (
	// AvailabilityFromProjection (the default; the zero value): waitingroom.event_availability.
	AvailabilityFromProjection AvailabilitySource = "projection"
	// AvailabilityFromTables (the rollback): catalog's and commerce's tables (needs
	// ops/grant-commerce-outbox-to-wr.sql for svc_waitingroom).
	AvailabilityFromTables AvailabilitySource = "tables"
)

// Tables reports whether s is the tables rollback.
func (s AvailabilitySource) Tables() bool { return s == AvailabilityFromTables }

// projShow is one show of payload.event.
type projShow struct {
	Scheduled bool     `json:"scheduled"`
	GA        []string `json:"ga,omitempty"`     // ACTIVE GA ticket types
	Seated    []string `json:"seated,omitempty"` // SEATED ticket types (any status)
}

// projEvent is payload.event.
type projEvent struct {
	Slug        string              `json:"slug"`
	Title       string              `json:"title"`
	Status      string              `json:"status"`
	Listed      bool                `json:"listed"`
	FirstShowAt *int64              `json:"firstShowAt,omitempty"` // ms, the earliest SCHEDULED show
	Shows       map[string]projShow `json:"shows"`
}

// projTT is one ticket type of payload.shows.<id>.tt.
type projTT struct {
	Capacity  int64 `json:"c"`
	Available int64 `json:"a"`
}

// projAvail is payload.shows.<id>.
type projAvail struct {
	AsOf int64             `json:"asOf"`
	TT   map[string]projTT `json:"tt"`
}

type projPayload struct {
	Event *projEvent           `json:"event"`
	Shows map[string]projAvail `json:"shows"`
}

// Execer is a pool or a transaction.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// ApplyEventStateAvailability stores st's part of status.events (version guard: not older than the row's).
func ApplyEventStateAvailability(ctx context.Context, db Execer, st *eventsv1.EventState) error {
	ev := projEvent{Slug: st.GetSlug(), Title: st.GetTitle(), Status: st.GetStatus(), Listed: st.IsListed == nil || st.GetIsListed(),
		Shows: map[string]projShow{}}
	for _, sh := range st.GetShows() {
		ps := projShow{Scheduled: sh.GetStatus() == "SCHEDULED"}
		if ps.Scheduled && sh.GetStartsAt() != nil {
			if ms := sh.GetStartsAt().AsTime().UnixMilli(); ev.FirstShowAt == nil || ms < *ev.FirstShowAt {
				ev.FirstShowAt = &ms
			}
		}
		for _, tt := range sh.GetTicketTypes() {
			switch {
			case tt.GetMode() == "GA" && tt.GetStatus() == "ACTIVE":
				ps.GA = append(ps.GA, tt.GetTicketTypeId())
			case tt.GetMode() == "SEATED":
				ps.Seated = append(ps.Seated, tt.GetTicketTypeId())
			}
		}
		ev.Shows[sh.GetShowId()] = ps
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = db.Exec(ctx, `INSERT INTO waitingroom.event_availability AS p (event_id, payload, version)
      VALUES ($1, jsonb_build_object('event', $2::jsonb), $3)
      ON CONFLICT (event_id) DO UPDATE SET payload = jsonb_set(p.payload, '{event}', $2::jsonb), version = EXCLUDED.version,
        updated_at = now()
      WHERE p.version <= EXCLUDED.version`, st.GetEventId(), string(b), st.GetVersion())
	return err
}

// ApplyShowAvailability stores one show's snapshot under its event (asOf guard per show).
func ApplyShowAvailability(ctx context.Context, db Execer, a *eventsv1.Availability) error {
	pa := projAvail{AsOf: a.GetAsOf(), TT: map[string]projTT{}}
	for _, tt := range a.GetTicketTypes() {
		pa.TT[tt.GetTicketTypeId()] = projTT{Capacity: tt.GetCapacity(), Available: tt.GetAvailable()}
	}
	b, err := json.Marshal(pa)
	if err != nil {
		return err
	}
	_, err = db.Exec(ctx, `INSERT INTO waitingroom.event_availability AS p (event_id, payload, as_of)
      VALUES ($1, jsonb_build_object('shows', jsonb_build_object($2::text, $3::jsonb)), $4)
      ON CONFLICT (event_id) DO UPDATE SET
        payload = jsonb_set(p.payload, '{shows}', coalesce(p.payload->'shows', '{}'::jsonb) || jsonb_build_object($2::text, $3::jsonb)),
        as_of = greatest(p.as_of, EXCLUDED.as_of), updated_at = now()
      WHERE coalesce((p.payload->'shows'->$2::text->>'asOf')::bigint, 0) < $4`, a.GetEventId(), a.GetShowId(), string(b), a.GetAsOf())
	return err
}

// AvailabilityProjection is the consumer of the group.
type AvailabilityProjection struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
}

// Config is the kafkax consumer of the group.
func (p *AvailabilityProjection) Config(brokers []string) kafkax.ConsumerConfig {
	log := p.Log
	if log == nil {
		log = slog.Default()
	}
	return kafkax.ConsumerConfig{Brokers: brokers, Group: AvailabilityGroup, Topics: []string{TopicAvailability, TopicEventState},
		DLQ: true, Handle: p.Handle, Log: log}
}

// Handle applies one record. An undecodable record, or one whose id is not its key, is kafkax.ErrPermanent.
func (p *AvailabilityProjection) Handle(ctx context.Context, r kafkax.Record) error {
	switch r.EventType() {
	case availabilityType:
		var a eventsv1.Availability
		if err := orderUnmarshal.Unmarshal(r.Value, &a); err != nil {
			return fmt.Errorf("waitingroom availability: decode: %v: %w", err, kafkax.ErrPermanent)
		}
		if a.GetShowId() != r.Key || !validUUID(a.GetEventId()) || a.GetAsOf() <= 0 {
			return fmt.Errorf("waitingroom availability: snapshot of key %q is malformed: %w", r.Key, kafkax.ErrPermanent)
		}
		return ApplyShowAvailability(ctx, p.Pool, &a)
	case eventStateType:
		var st eventsv1.EventState
		if err := orderUnmarshal.Unmarshal(r.Value, &st); err != nil {
			return fmt.Errorf("waitingroom event state: decode: %v: %w", err, kafkax.ErrPermanent)
		}
		if st.GetEventId() != r.Key || !validUUID(st.GetEventId()) {
			return fmt.Errorf("waitingroom event state: state of key %q is malformed: %w", r.Key, kafkax.ErrPermanent)
		}
		return ApplyEventStateAvailability(ctx, p.Pool, &st)
	}
	return nil
}

// ProjEventAvailability is status.events read from waitingroom.event_availability: the listed events ON_SALE
// or SOLD_OUT, soonest first, at most 20, labelled by AvailabilityStatus. Cached 5 s; a failed read keeps the
// last good list (as PgEventAvailability).
type ProjEventAvailability struct {
	pool  *pgxpool.Pool
	clock func() int64

	mu    sync.Mutex
	has   bool
	at    int64
	cache []EventAvailability
}

func NewProjEventAvailability(pool *pgxpool.Pool, clock func() int64) *ProjEventAvailability {
	if clock == nil {
		clock = func() int64 { return time.Now().UnixMilli() }
	}
	return &ProjEventAvailability{pool: pool, clock: clock}
}

func (p *ProjEventAvailability) List(ctx context.Context) ([]EventAvailability, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.clock()
	if p.has && now-p.at < eventCacheMs {
		return append([]EventAvailability{}, p.cache...), nil
	}
	list, err := p.read(ctx)
	if err != nil {
		list = p.cache
	}
	if list == nil {
		list = []EventAvailability{}
	}
	p.has, p.at, p.cache = true, now, list
	return append([]EventAvailability{}, list...), nil
}

func (p *ProjEventAvailability) read(ctx context.Context) ([]EventAvailability, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	rows, err := p.pool.Query(ctx, `SELECT event_id::text, payload FROM waitingroom.event_availability
      WHERE payload->'event'->>'status' IN ('ON_SALE', 'SOLD_OUT') AND (payload->'event'->>'listed')::boolean`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type row struct {
		e     EventAvailability
		first *int64
	}
	var all []row
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var pl projPayload
		if err := json.Unmarshal(raw, &pl); err != nil || pl.Event == nil {
			continue
		}
		left, total := pl.counts()
		all = append(all, row{e: EventAvailability{EventID: id, Slug: pl.Event.Slug, Title: pl.Event.Title,
			Status: AvailabilityStatus(pl.Event.Status, left, total)}, first: pl.Event.FirstShowAt})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// ORDER BY first_show_at NULLS LAST, id (uuid order = the canonical text's)
	sort.Slice(all, func(i, j int) bool {
		a, b := all[i], all[j]
		switch {
		case a.first == nil && b.first == nil:
		case a.first == nil:
			return false
		case b.first == nil:
			return true
		case *a.first != *b.first:
			return *a.first < *b.first
		}
		return uuidLess(a.e.EventID, b.e.EventID)
	})
	out := make([]EventAvailability, 0, min(len(all), 20))
	for i := 0; i < len(all) && i < 20; i++ {
		out = append(out, all[i].e)
	}
	return out, nil
}

func uuidLess(a, b string) bool {
	ua, ea := uuid.Parse(a)
	ub, eb := uuid.Parse(b)
	if ea != nil || eb != nil {
		return a < b
	}
	for i := range ua {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return false
}

// counts is what is left and the total over the scheduled shows: their ACTIVE GA types and their SEATED types.
func (pl projPayload) counts() (left, total int64) {
	for sid, sh := range pl.Event.Shows {
		if !sh.Scheduled {
			continue
		}
		av := pl.Shows[sid]
		for _, list := range [][]string{sh.GA, sh.Seated} {
			for _, tt := range list {
				x := av.TT[tt]
				total += x.Capacity
				left += max(x.Available, 0)
			}
		}
	}
	return left, total
}
