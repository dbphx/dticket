package adapters

// The gate's projection of catalog's events (plan services-split Task 14): consumer group waitingroom.event-state
// reads catalog.event.state (dticket.catalog.event-state.v1, key event id, compacted, from the start on a first
// start: it needs every event) into waitingroom.event_state (wr/pg ApplyEventState), which the gate switch reads,
// and ends an event's live session when the event becomes CANCELLED or ENDED (audited WR_GATE_OFF by the
// controller's system actor, reason EVENT_CANCELLED / EVENT_ENDED). Until Task 14 catalog wrote that end into
// the waiting room's table in its cancel transaction (svc_catalog's grant, now revoked).
//
// Blocking (no DLQ, alert=P1 while blocked): skipping a cancel would leave a cancelled event's gate on (its
// buyers queue for nothing; commerce refuses their orders anyway: the sale state is commerce's). The apply is
// idempotent (version guard, and ending "every non-ENDED session" twice ends nothing the second time).

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/wr/pg"
)

// EventStateGroup is the consumer group.
const EventStateGroup = "waitingroom.event-state"

// EventStateProjection is the consumer of the group. Actor is the audit actor of the WR_GATE_OFF it writes.
type EventStateProjection struct {
	Repo  *pg.Repo
	Actor string
	Log   *slog.Logger
}

// Config is the kafkax consumer of the group.
func (p *EventStateProjection) Config(brokers []string) kafkax.ConsumerConfig {
	return kafkax.ConsumerConfig{Brokers: brokers, Group: EventStateGroup, Topics: []string{TopicEventState},
		Blocking: true, Handle: p.Handle, Log: p.log()}
}

func (p *EventStateProjection) log() *slog.Logger {
	if p.Log == nil {
		return slog.Default()
	}
	return p.Log
}

// EventStateRow is what the gate keeps of st: its status, version and the earliest sale start of the ticket
// types of its non-cancelled shows (GateEventRow's opens_at floor, as the read of catalog's rows computed it).
func EventStateRow(st *eventsv1.EventState) pg.EventStateRow {
	row := pg.EventStateRow{EventID: st.GetEventId(), Status: st.GetStatus(), Version: st.GetVersion()}
	for _, sh := range st.GetShows() {
		if sh.GetStatus() == "CANCELLED" {
			continue
		}
		for _, tt := range sh.GetTicketTypes() {
			if tt.GetSaleStartsAt() == nil {
				continue
			}
			if t := tt.GetSaleStartsAt().AsTime().UTC(); row.FirstSaleStart == nil || t.Before(*row.FirstSaleStart) {
				row.FirstSaleStart = &t
			}
		}
	}
	return row
}

// Handle applies one record. An undecodable record, or one whose event id is not its key, is kafkax.ErrPermanent
// (the partition blocks: fix and replay, never skip). A failed apply is logged alert=P1 and retried.
func (p *EventStateProjection) Handle(ctx context.Context, r kafkax.Record) error {
	if t := r.EventType(); t != "" && t != eventStateType {
		return nil
	}
	var st eventsv1.EventState
	if err := orderUnmarshal.Unmarshal(r.Value, &st); err != nil {
		return fmt.Errorf("waitingroom event state: decode (event %s): %v: %w", r.EventID(), err, kafkax.ErrPermanent)
	}
	if st.GetEventId() != r.Key || !validUUID(st.GetEventId()) || st.GetVersion() <= 0 || st.GetStatus() == "" {
		return fmt.Errorf("waitingroom event state: state of key %q is malformed (event %s): %w", r.Key, r.EventID(), kafkax.ErrPermanent)
	}
	start := time.Now()
	_, ended, err := p.Repo.ApplyEventState(ctx, EventStateRow(&st), p.Actor)
	if err != nil {
		p.log().Error("waitingroom event state: apply failed, retrying", "alert", "P1", "eventId", st.GetEventId(),
			"version", st.GetVersion(), "status", st.GetStatus(), "err", err.Error())
		return err
	}
	for _, g := range ended {
		reason, _ := pg.GateEndReason(st.GetStatus())
		p.log().Info("gate off: the event left the sale", "eventId", st.GetEventId(), "sessionId", g.SessionID, "from", g.From,
			"reason", reason, "version", st.GetVersion(), "applyMs", time.Since(start).Milliseconds())
	}
	return nil
}
