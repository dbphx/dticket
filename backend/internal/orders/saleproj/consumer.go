package saleproj

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
)

// Catalog projection consumer (plan services-split, Consumer groups: commerce.catalog-projection).
const (
	ProjectionGroup = "commerce.catalog-projection"
	TopicEventState = "dticket.catalog.event-state.v1"
	// StateEventType is catalog's snapshot type (catalog.StateEventType; commerce does not import catalog).
	StateEventType = "catalog.event.state"
)

var unmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

// Projection applies catalog.event.state to commerce's sale projection (ApplyEventState). The group blocks
// on a failing record (no DLQ, alert P1): skipping a state could leave commerce selling on an old one.
type Projection struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
}

// Config is the kafkax consumer of the group.
func (p *Projection) Config(brokers []string) kafkax.ConsumerConfig {
	return kafkax.ConsumerConfig{Brokers: brokers, Group: ProjectionGroup, Topics: []string{TopicEventState},
		Blocking: true, Handle: p.Handle, Log: p.Log}
}

// Handle applies one record (version guard: idempotent, a replay of an older state changes nothing). A
// payload that does not decode, or a state of another event than the key, is kafkax.ErrPermanent (the
// partition blocks: fix and replay, never skip).
func (p *Projection) Handle(ctx context.Context, r kafkax.Record) error {
	if t := r.EventType(); t != "" && t != StateEventType {
		return nil
	}
	var st eventsv1.EventState
	if err := unmarshal.Unmarshal(r.Value, &st); err != nil {
		return fmt.Errorf("catalog projection: decode (event %s): %v: %w", r.EventID(), err, kafkax.ErrPermanent)
	}
	if _, err := uuid.Parse(st.GetEventId()); err != nil || st.GetEventId() != r.Key || st.GetVersion() <= 0 || st.GetStatus() == "" {
		return fmt.Errorf("catalog projection: state of key %q is malformed (event %s): %w", r.Key, r.EventID(), kafkax.ErrPermanent)
	}
	for _, sh := range st.GetShows() {
		if _, err := uuid.Parse(sh.GetShowId()); err != nil || sh.GetStartsAt() == nil {
			return fmt.Errorf("catalog projection: show of key %q is malformed (event %s): %w", r.Key, r.EventID(), kafkax.ErrPermanent)
		}
	}
	if badTicketTypes(&st) {
		return fmt.Errorf("catalog projection: ticket type of key %q is malformed (event %s): %w", r.Key, r.EventID(), kafkax.ErrPermanent)
	}
	_, err := ApplyEventState(ctx, p.Pool, &st)
	return err
}
