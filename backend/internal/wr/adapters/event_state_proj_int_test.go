//go:build int

package adapters_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/pg"
)

// The waitingroom.event-state handler (Task 14): a catalog.event.state lands in waitingroom.event_state with the
// earliest sale start of its non-cancelled shows' ticket types; a CANCELLED state ends the event's live gate
// (audited by the handler's actor); a record whose event id is not its key, or without a version, is permanent
// (the group blocks); other types are ignored.
func TestEventStateProjectionHandle(t *testing.T) {
	pool, err := platform.NewPGPool(bg, testkit.WaitingRoomURL(t, testkit.StartPG(t)), 4, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	repo := pg.NewRepo(pool)
	actor := uuid.NewString()
	h := &adapters.EventStateProjection{Repo: repo, Actor: actor}
	ev := uuid.NewString()
	rec := func(typ, key string, st *eventsv1.EventState) kafkax.Record {
		b, err := protojson.Marshal(st)
		require.NoError(t, err)
		return kafkax.Record{Key: key, Value: b, Headers: map[string]string{kafkax.HeaderEventType: typ, kafkax.HeaderEventID: uuid.NewString()}}
	}
	early, late, cancelled := time.Now().Add(time.Hour).UTC().Truncate(time.Second), time.Now().Add(48*time.Hour).UTC().Truncate(time.Second),
		time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	state := func(version int64, status string) *eventsv1.EventState {
		return &eventsv1.EventState{EventId: ev, Version: version, Status: status, Shows: []*eventsv1.ShowState{
			{ShowId: uuid.NewString(), Status: "SCHEDULED", TicketTypes: []*eventsv1.TicketTypeState{
				{TicketTypeId: uuid.NewString(), SaleStartsAt: timestamppb.New(late)}, {TicketTypeId: uuid.NewString(), SaleStartsAt: timestamppb.New(early)}}},
			{ShowId: uuid.NewString(), Status: "CANCELLED", TicketTypes: []*eventsv1.TicketTypeState{
				{TicketTypeId: uuid.NewString(), SaleStartsAt: timestamppb.New(cancelled)}}}}}
	}
	require.NoError(t, h.Handle(bg, rec("catalog.event.state", ev, state(2, "ON_SALE"))))
	got, err := repo.EventStateOf(bg, ev)
	require.NoError(t, err)
	require.Equal(t, "ON_SALE", got.Status)
	require.Equal(t, early, got.FirstSaleStart.UTC(), "the earliest sale start of the non-cancelled shows")

	sid := uuid.NewString()
	_, err = pool.Exec(bg, `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate, created_by, event_id)
		VALUES ($1, $2, 1, 'ACTIVE', now(), now(), 70, $3, $4)`, sid, ev, uuid.NewString(), ev)
	require.NoError(t, err)
	require.NoError(t, h.Handle(bg, rec("catalog.event.state", ev, state(1, "CANCELLED"))), "an older version")
	var st string
	require.NoError(t, pool.QueryRow(bg, `SELECT state FROM waiting_room_session WHERE id = $1`, sid).Scan(&st))
	require.Equal(t, "ACTIVE", st, "an older state changes nothing")
	require.NoError(t, h.Handle(bg, rec("catalog.event.state", ev, state(3, "CANCELLED"))))
	require.NoError(t, pool.QueryRow(bg, `SELECT state FROM waiting_room_session WHERE id = $1`, sid).Scan(&st))
	require.Equal(t, "ENDED", st)
	var who, reason string
	require.NoError(t, pool.QueryRow(bg, `SELECT actor::text, details->>'reason' FROM waitingroom.audit_log WHERE action = 'WR_GATE_OFF' AND target = $1`,
		ev).Scan(&who, &reason))
	require.Equal(t, []string{actor, "EVENT_CANCELLED"}, []string{who, reason})

	require.ErrorIs(t, h.Handle(bg, rec("catalog.event.state", uuid.NewString(), state(4, "ON_SALE"))), kafkax.ErrPermanent, "key ≠ event id")
	require.ErrorIs(t, h.Handle(bg, rec("catalog.event.state", ev, state(0, "ON_SALE"))), kafkax.ErrPermanent, "no version")
	require.ErrorIs(t, h.Handle(bg, kafkax.Record{Key: ev, Value: []byte("{"), Headers: map[string]string{kafkax.HeaderEventType: "catalog.event.state"}}),
		kafkax.ErrPermanent, "undecodable")
	require.NoError(t, h.Handle(bg, rec("catalog.event.cancelled", ev, state(9, "ON_SALE"))), "not a type of the group")
	cfg := h.Config([]string{"127.0.0.1:1"})
	require.Equal(t, []any{"waitingroom.event-state", true, false}, []any{cfg.Group, cfg.Blocking, cfg.DLQ})
}
