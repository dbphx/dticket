package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/mail"
	"github.com/dticket/backend/internal/outbox"
)

// StateEventType is the outbox type of the event state snapshot (topic dticket.catalog.event-state.v1, key
// eventId, compacted; consumer group commerce.catalog-projection).
const StateEventType = "catalog.event.state"

// Querier is a transaction (or a pool, for reads outside one).
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// BuildEventState reads the full state of one event and its shows (ordered by id) as the snapshot of
// catalog.event.state, at the event's current state_version. A missing event is pgx.ErrNoRows.
func BuildEventState(ctx context.Context, tx Querier, eventID string) (*eventsv1.EventState, error) {
	st := &eventsv1.EventState{}
	var stopped *time.Time
	var listed bool
	if err := tx.QueryRow(ctx, `SELECT id::text, state_version, status::text, slug, title, sale_stopped_at, hold_ttl_seconds,
       max_tickets_per_customer_per_show, is_listed FROM event WHERE id = $1`, eventID).Scan(&st.EventId, &st.Version, &st.Status,
		&st.Slug, &st.Title, &stopped, &st.HoldTtlSeconds, &st.MaxPerCustomerPerShow, &listed); err != nil {
		return nil, err
	}
	st.IsListed = &listed
	if stopped != nil {
		st.SaleStoppedAt = timestamppb.New(*stopped)
	}
	rows, err := tx.Query(ctx, `SELECT s.id::text, s.status::text, s.venue_id::text, s.starts_at, s.ends_at, v.name,
       s.max_tickets_per_customer, coalesce(s.seatmap_view_box, '{}'), coalesce(s.name, ''), v.province_code
     FROM show s JOIN venue v ON v.id = s.venue_id WHERE s.event_id = $1 ORDER BY s.id`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		sh := &eventsv1.ShowState{}
		var starts, ends time.Time
		var maxPer *int32
		var province string
		if err := rows.Scan(&sh.ShowId, &sh.Status, &sh.VenueId, &starts, &ends, &sh.VenueName, &maxPer, &sh.SeatmapViewBox, &sh.Name,
			&province); err != nil {
			return nil, err
		}
		// the venue has no street address: the ticket shows its province (the order.paid snapshot's venueAddress)
		sh.VenueAddress = mail.ProvinceName(province)
		sh.StartsAt, sh.EndsAt, sh.MaxPerCustomer = timestamppb.New(starts), timestamppb.New(ends), maxPer
		if len(sh.SeatmapViewBox) == 0 {
			sh.SeatmapViewBox = nil
		}
		st.Shows = append(st.Shows, sh)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	return st, addTicketTypes(ctx, tx, st)
}

// addTicketTypes adds each show's ticket type definitions (catalog's ticket_type, ↑ id) to st.
func addTicketTypes(ctx context.Context, tx Querier, st *eventsv1.EventState) error {
	byShow := make(map[string]*eventsv1.ShowState, len(st.Shows))
	for _, sh := range st.Shows {
		byShow[sh.ShowId] = sh
	}
	rows, err := tx.Query(ctx, `SELECT d.show_id::text, d.id::text, d.seq_no, d.code, d.name, d.description, d.price, d.mode::text,
       d.zone_code, d.status, d.sale_starts_at, d.sale_ends_at, d.sort_order, d.min_per_order, d.max_per_order,
       d.initial_capacity, d.inventory_buckets
     FROM ticket_type d JOIN show s ON s.id = d.show_id WHERE s.event_id = $1 ORDER BY d.id`, st.GetEventId())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		tt := &eventsv1.TicketTypeState{}
		var showID string
		var seq, minPer, maxPer, buckets int16
		var starts, ends time.Time
		var initial *int64
		if err := rows.Scan(&showID, &tt.TicketTypeId, &seq, &tt.Code, &tt.Name, &tt.Description, &tt.Price, &tt.Mode, &tt.ZoneCode,
			&tt.Status, &starts, &ends, &tt.SortOrder, &minPer, &maxPer, &initial, &buckets); err != nil {
			return err
		}
		tt.SeqNo, tt.MinPerOrder, tt.MaxPerOrder, tt.InventoryBuckets = int32(seq), int32(minPer), int32(maxPer), int32(buckets)
		tt.SaleStartsAt, tt.SaleEndsAt, tt.InitialCapacity = timestamppb.New(starts), timestamppb.New(ends), initial
		if sh, ok := byShow[showID]; ok {
			sh.TicketTypes = append(sh.TicketTypes, tt)
		}
	}
	return rows.Err()
}

// EmitEventState is the end of every catalog admin write of an event, its shows or its ticket types: in the
// write's transaction it bumps event.state_version and writes the new snapshot to the outbox as
// catalog.event.state. The caller holds the event row lock (catalogadmin.lockEvent, or the insert of a new
// event); the UPDATE takes it in any case before the outbox insert, so two writes of one event take their
// outbox seq in commit order (TestOutboxAddAfterLock). It returns the snapshot.
func EmitEventState(ctx context.Context, tx pgx.Tx, eventID string) (*eventsv1.EventState, error) {
	if _, err := tx.Exec(ctx, `UPDATE event SET state_version = state_version + 1, updated_at = now() WHERE id = $1`, eventID); err != nil {
		return nil, fmt.Errorf("event state: %w", err)
	}
	st, err := BuildEventState(ctx, tx, eventID)
	if err != nil {
		return nil, fmt.Errorf("event state: %w", err)
	}
	return st, addState(ctx, tx, st)
}

func addState(ctx context.Context, tx pgx.Tx, st *eventsv1.EventState) error {
	b, err := protojson.Marshal(st)
	if err != nil {
		return err
	}
	return outbox.Add(ctx, tx, "event", st.GetEventId(), "catalog.event.state", json.RawMessage(b)) // = StateEventType
}

// BackfillBatch is the batch size of BackfillEventState.
const BackfillBatch = 200

// BackfillEventState writes the current snapshot of every event to the outbox (cmd/migrate
// -backfill-event-state: seeds the compacted topic, and so commerce's projection, with the events that existed
// before the state events). Batches of batch events by id, one transaction each; the batch's rows are locked
// FOR SHARE before their outbox rows (a concurrent admin write of one of them waits, and its own snapshot gets
// the next seq and a higher version). The version is not bumped: a projection that has it already skips it.
// apply (nil = none) gets each snapshot after its batch committed: the monolith applies it to its own
// projection at once instead of waiting for Kafka. It returns the number of snapshots written.
func BackfillEventState(ctx context.Context, pool *pgxpool.Pool, batch int, apply func(context.Context, *eventsv1.EventState) error,
	log *slog.Logger) (int, error) {
	if batch <= 0 {
		batch = BackfillBatch
	}
	if log == nil {
		log = slog.Default()
	}
	after := "00000000-0000-0000-0000-000000000000"
	total := 0
	for {
		states, err := backfillBatch(ctx, pool, after, batch)
		if err != nil {
			return total, err
		}
		for _, st := range states {
			if apply != nil {
				if err := apply(ctx, st); err != nil {
					return total, fmt.Errorf("apply event %s: %w", st.GetEventId(), err)
				}
			}
			after = st.GetEventId()
		}
		total += len(states)
		if len(states) > 0 {
			log.Info("event state backfill", "written", total, "last", after)
		}
		if len(states) < batch {
			return total, nil
		}
	}
}

func backfillBatch(ctx context.Context, pool *pgxpool.Pool, after string, batch int) ([]*eventsv1.EventState, error) {
	var states []*eventsv1.EventState
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id::text FROM event WHERE id > $1 ORDER BY id LIMIT $2 FOR SHARE`, after, batch)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range ids {
			st, err := BuildEventState(ctx, tx, id)
			if err != nil {
				return err
			}
			if err := addState(ctx, tx, st); err != nil {
				return err
			}
			states = append(states, st)
		}
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return states, err
}
