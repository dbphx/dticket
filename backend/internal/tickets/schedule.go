package tickets

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
)

// Show schedule projection (ticketing.show_schedule, migrations/ticketing/00007): the current start of each
// show, from catalog.event.state, so a rescheduled show is shown at its new time in "Vé của tôi" and gets
// check-in devices that live until after its new start. The order snapshot's showStartsAt is the fallback.
const (
	// ScheduleGroup is the consumer group of the projection (blocking, like every state projection: a skipped
	// snapshot would leave an old start until the next change of the event).
	ScheduleGroup = "ticketing.show-schedule"
	// TopicEventState is catalog's event state topic (key = event id, compacted).
	TopicEventState = "dticket.catalog.event-state.v1"
	// EventStateType is catalog's snapshot type (catalog.StateEventType; ticketing does not import catalog).
	EventStateType = "catalog.event.state"
)

// ScheduleProjection applies catalog.event.state to show_schedule.
type ScheduleProjection struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
}

// Config is the kafkax consumer of the group: blocking (no DLQ), from the topic's start on a first run (the
// compacted topic backfills every show).
func (p *ScheduleProjection) Config(brokers []string) kafkax.ConsumerConfig {
	return kafkax.ConsumerConfig{Brokers: brokers, Group: ScheduleGroup, Topics: []string{TopicEventState},
		Blocking: true, Handle: p.Handle, Log: p.log()}
}

func (p *ScheduleProjection) log() *slog.Logger {
	if p.Log == nil {
		return slog.Default()
	}
	return p.Log
}

// Handle applies one record (version guard: idempotent, a replay of an older state changes nothing). A
// payload that does not decode, or a state of another event than the key, is kafkax.ErrPermanent (the
// partition blocks: fix and replay). A show without an id or a start is skipped (logged); the others apply.
func (p *ScheduleProjection) Handle(ctx context.Context, r kafkax.Record) error {
	if t := r.EventType(); t != "" && t != EventStateType {
		return nil
	}
	var st eventsv1.EventState
	if err := unmarshal.Unmarshal(r.Value, &st); err != nil {
		return fmt.Errorf("ticketing show schedule: decode (event %s): %v: %w", r.EventID(), err, kafkax.ErrPermanent)
	}
	if _, err := uuid.Parse(st.GetEventId()); err != nil || st.GetEventId() != r.Key || st.GetVersion() <= 0 {
		return fmt.Errorf("ticketing show schedule: state of key %q is malformed (event %s): %w", r.Key, r.EventID(), kafkax.ErrPermanent)
	}
	n, err := ApplyShowSchedule(ctx, p.Pool, &st, p.log())
	if err == nil && n > 0 {
		p.log().Debug("ticketing show schedule applied", "eventId", st.GetEventId(), "version", st.GetVersion(), "shows", n)
	}
	return err
}

// execer is a pool or a transaction.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// ApplyShowSchedule upserts the start of every show of st whose row is older than st.Version (or missing);
// it returns how many rows changed. A show with a malformed id or no start is skipped.
func ApplyShowSchedule(ctx context.Context, db execer, st *eventsv1.EventState, log *slog.Logger) (int64, error) {
	if log == nil {
		log = slog.Default()
	}
	var ids []uuid.UUID
	var starts []time.Time
	for _, sh := range st.GetShows() {
		id, err := uuid.Parse(sh.GetShowId())
		if err != nil || sh.GetStartsAt() == nil || !sh.GetStartsAt().IsValid() {
			log.Warn("ticketing show schedule: show skipped (no id or start)", "eventId", st.GetEventId(), "showId", sh.GetShowId())
			continue
		}
		ids = append(ids, id)
		starts = append(starts, sh.GetStartsAt().AsTime())
	}
	if len(ids) == 0 {
		return 0, nil
	}
	tag, err := db.Exec(ctx, `INSERT INTO show_schedule (show_id, event_id, starts_at, version)
	  SELECT s.id, $3, s.starts_at, $4 FROM unnest($1::uuid[], $2::timestamptz[]) AS s(id, starts_at)
	  ON CONFLICT (show_id) DO UPDATE SET event_id = EXCLUDED.event_id, starts_at = EXCLUDED.starts_at,
	    version = EXCLUDED.version, updated_at = now()
	  WHERE show_schedule.version < EXCLUDED.version`, ids, starts, st.GetEventId(), st.GetVersion())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// queryRower is a pool or a transaction.
type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ScheduledStart is show's start from show_schedule; ok = false when ticketing has no row for it yet (the
// caller falls back to the order snapshot's showStartsAt).
func ScheduledStart(ctx context.Context, db queryRower, show uuid.UUID) (at time.Time, ok bool, err error) {
	err = db.QueryRow(ctx, `SELECT starts_at FROM show_schedule WHERE show_id = $1`, show).Scan(&at)
	if err == pgx.ErrNoRows {
		return time.Time{}, false, nil
	}
	return at, err == nil, err
}

// ParseShowStart parses an order snapshot's showStartsAt (RFC 3339, as protojson writes it); nil when absent
// or malformed, so one bad snapshot never fails a read.
func ParseShowStart(v *string) *time.Time {
	if v == nil {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, *v)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}
