//go:build int

package adapters_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/inventory/availability"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/migrations"
)

// AVAILABILITY_SOURCE=projection gives status.events the same labels as the tables version
// (PgEventAvailability, the rollback) on the seeded DB: the projection is built from the very snapshots the two
// topics carry (catalog.BuildEventState, availability.Snapshot) through the consumer's apply functions.
// Variety on top of the dev seed: LOW and SOLD_OUT by counters, a PAUSED GA type, a cancelled show, a seated
// event, an unlisted event and a not-yet-on-sale one.
func TestAvailabilityFromProjection(t *testing.T) {
	base := testkit.StartPG(t)
	require.NoError(t, migrations.Seed(bg, base))
	owner, err := platform.NewPGPool(bg, base, 4, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(owner.Close)
	curl, err := platform.WithSearchPath(base, "commerce")
	require.NoError(t, err)
	commerce, err := platform.NewPGPool(bg, curl, 4, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(commerce.Close)
	cat := testkit.CatalogPool(t, owner)

	for _, q := range []string{
		// Mùa Hạ: 100 of 1200 left → LOW
		`UPDATE commerce.ticket_type SET sold_count = capacity WHERE id = '01900000-0000-7000-8000-000000000111'`,
		`UPDATE commerce.ticket_type SET sold_count = 100 WHERE id = '01900000-0000-7000-8000-000000000112'`,
		// Liên hoan: show 2 cancelled; show 1's VIP paused (left out of the GA totals) → AVAILABLE
		`UPDATE catalog.show SET status = 'CANCELLED' WHERE id = '01900000-0000-7000-8000-000000000023'`,
		`UPDATE catalog.ticket_type SET status = 'PAUSED' WHERE id = '01900000-0000-7000-8000-000000000122'`,
		`UPDATE commerce.ticket_type SET status = 'PAUSED' WHERE id = '01900000-0000-7000-8000-000000000122'`,
		`UPDATE commerce.ticket_type SET sold_count = 500 WHERE id = '01900000-0000-7000-8000-000000000121'`,
		// Đại nhạc hội: on sale and sold out
		`UPDATE catalog.event SET status = 'ON_SALE' WHERE id = '01900000-0000-7000-8000-000000000013'`,
		`UPDATE commerce.ticket_type SET sold_count = capacity WHERE show_id = '01900000-0000-7000-8000-000000000024'`,
		// a seated event: 9 of 10 seats sold → LOW
		`INSERT INTO catalog.event (id, slug, title, category_id, organizer_name, status, first_show_at)
		   VALUES ('01900000-0000-7000-8000-000000000014', 'ghe-ngoi', 'Ghế ngồi', '01900000-0000-7000-8000-000000000001', 'BTC',
		   'ON_SALE', now() + interval '20 days')`,
		`INSERT INTO catalog.show (id, event_id, venue_id, starts_at, ends_at) VALUES ('01900000-0000-7000-8000-000000000025',
		   '01900000-0000-7000-8000-000000000014', '01900000-0000-7000-8000-000000000002', now() + interval '20 days', now() + interval '21 days')`,
		`INSERT INTO catalog.ticket_type (id, show_id, seq_no, code, name, price, mode, sale_starts_at, sale_ends_at)
		   VALUES ('01900000-0000-7000-8000-000000000151', '01900000-0000-7000-8000-000000000025', 1, 'S', 'Ghế', 100, 'SEATED', now(), now() + interval '9 days')`,
		`INSERT INTO commerce.ticket_type (id, show_id, seq_no, code, name, price, mode, sale_starts_at, sale_ends_at)
		   VALUES ('01900000-0000-7000-8000-000000000151', '01900000-0000-7000-8000-000000000025', 1, 'S', 'Ghế', 100, 'SEATED', now(), now() + interval '9 days')`,
		`INSERT INTO commerce.show_seat (show_id, seat_id, idx, section_id, row_label, seat_number, row_order, pos_in_row, rank, ticket_type_id, status, order_id)
		   SELECT '01900000-0000-7000-8000-000000000025', gen_random_uuid(), g, gen_random_uuid(), 'A', g::text, 0, g, g,
		          '01900000-0000-7000-8000-000000000151', CASE WHEN g < 9 THEN 'sold' ELSE 'available' END::commerce.show_seat_status,
		          CASE WHEN g < 9 THEN gen_random_uuid() END FROM generate_series(0, 9) g`,
		// unlisted and on sale: never shown
		`INSERT INTO catalog.event (id, slug, title, category_id, organizer_name, status, is_listed, first_show_at)
		   VALUES ('01900000-0000-7000-8000-000000000015', 'an-hien', 'Sự kiện ẩn', '01900000-0000-7000-8000-000000000001', 'BTC', 'ON_SALE', false, now() + interval '5 days')`,
		`INSERT INTO commerce.sale_event (id, version) SELECT id, 1 FROM catalog.event ON CONFLICT DO NOTHING`,
		`INSERT INTO commerce.sale_show (id, event_id) SELECT id, event_id FROM catalog.show ON CONFLICT DO NOTHING`,
	} {
		_, err := owner.Exec(bg, q)
		require.NoError(t, err, q)
	}

	// the projection, as the waitingroom.availability consumer builds it from the two topics
	rows, err := owner.Query(bg, `SELECT id::text FROM catalog.event`)
	require.NoError(t, err)
	events, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	for _, id := range events {
		require.NoError(t, pgx.BeginFunc(bg, cat, func(tx pgx.Tx) error {
			st, err := catalog.BuildEventState(bg, tx, id)
			if err != nil {
				return err
			}
			return adapters.ApplyEventStateAvailability(bg, owner, st)
		}))
	}
	rows, err = owner.Query(bg, `SELECT id::text FROM commerce.sale_show ORDER BY id`)
	require.NoError(t, err)
	shows, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	snaps, err := availability.Snapshot(bg, commerce, shows, time.Now().UnixMilli())
	require.NoError(t, err)
	for _, a := range snaps {
		require.NoError(t, adapters.ApplyShowAvailability(bg, owner, a))
	}

	tables, err := adapters.NewPgEventAvailability(owner, nil).List(bg)
	require.NoError(t, err)
	proj, err := adapters.NewProjEventAvailability(owner, nil).List(bg)
	require.NoError(t, err)
	require.Equal(t, tables, proj)
	labels := map[string]string{}
	for _, e := range proj {
		labels[e.Slug] = e.Status
	}
	require.Equal(t, map[string]string{"dem-nhac-mua-ha": "LOW", "lien-hoan-am-nhac-thanh-pho": "AVAILABLE",
		"dai-nhac-hoi-cuoi-nam": "SOLD_OUT", "ghe-ngoi": "LOW"}, labels)

	// an older snapshot of a show changes nothing; a newer one does
	old := proto.Clone(snaps[0]).(*eventsv1.Availability)
	old.AsOf--
	old.TicketTypes = nil
	require.NoError(t, adapters.ApplyShowAvailability(bg, owner, old))
	again, err := adapters.NewProjEventAvailability(owner, nil).List(bg)
	require.NoError(t, err)
	require.Equal(t, proj, again)
}

// The waitingroom.availability handler: records of both topics land in the event's row; a record whose id is
// not its key is permanent (DLQ); other types are ignored. is_listed absent (a snapshot older than Task 13)
// reads as listed.
func TestAvailabilityProjectionHandle(t *testing.T) {
	pool, err := platform.NewPGPool(bg, testkit.StartPG(t), 4, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	h := &adapters.AvailabilityProjection{Pool: pool}
	ev, show, tt := "01900000-0000-7000-8000-0000000000e1", "01900000-0000-7000-8000-0000000000e2", "01900000-0000-7000-8000-0000000000e3"
	rec := func(typ, key string, m proto.Message) kafkax.Record {
		b, err := protojson.Marshal(m)
		require.NoError(t, err)
		return kafkax.Record{Key: key, Value: b, Headers: map[string]string{kafkax.HeaderEventType: typ}}
	}
	st := &eventsv1.EventState{EventId: ev, Version: 3, Status: "ON_SALE", Slug: "s", Title: "T", Shows: []*eventsv1.ShowState{{
		ShowId: show, Status: "SCHEDULED", StartsAt: timestamppb.Now(),
		TicketTypes: []*eventsv1.TicketTypeState{{TicketTypeId: tt, Mode: "GA", Status: "ACTIVE"}}}}}
	require.NoError(t, h.Handle(bg, rec("catalog.event.state", ev, st)))
	av := &eventsv1.Availability{ShowId: show, EventId: ev, AsOf: 10,
		TicketTypes: []*eventsv1.TicketTypeAvailability{{TicketTypeId: tt, Capacity: 100, Available: 5}}}
	require.NoError(t, h.Handle(bg, rec("inventory.availability", show, av)))
	require.ErrorIs(t, h.Handle(bg, rec("inventory.availability", ev, av)), kafkax.ErrPermanent)
	require.ErrorIs(t, h.Handle(bg, rec("catalog.event.state", show, st)), kafkax.ErrPermanent)
	require.NoError(t, h.Handle(bg, rec("catalog.event.cancelled", ev, st)), "not a type of the group")
	list, err := adapters.NewProjEventAvailability(pool, nil).List(bg)
	require.NoError(t, err)
	require.Equal(t, []adapters.EventAvailability{{EventID: ev, Slug: "s", Title: "T", Status: "LOW"}}, list)

	// an older version is ignored; an explicit is_listed=false hides the event
	old := proto.Clone(st).(*eventsv1.EventState)
	old.Version, old.Title = 2, "Old"
	require.NoError(t, h.Handle(bg, rec("catalog.event.state", ev, old)))
	hidden := proto.Clone(st).(*eventsv1.EventState)
	hidden.Version, hidden.IsListed = 4, proto.Bool(false)
	require.NoError(t, h.Handle(bg, rec("catalog.event.state", ev, hidden)))
	list, err = adapters.NewProjEventAvailability(pool, nil).List(bg)
	require.NoError(t, err)
	require.Empty(t, list)
}
