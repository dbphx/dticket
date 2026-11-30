package admin

import (
	"context"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
)

// MaxBatch is the most shows (GetInventory) or events (GetEventSales) one read takes.
const MaxBatch = 200

// The admin reads (moved from catalogadmin's repo): a ticket type keeps its counters either in ticket_type (1
// bucket) or in ticket_type_bucket (inventory_buckets > 1, the ticket_type columns then stay 0), so the true
// count is the sum of both.
const (
	ttHeld = `(tt.held_count + coalesce((SELECT sum(b.held_count) FROM ticket_type_bucket b WHERE b.ticket_type_id = tt.id), 0))::bigint`
	ttSold = `(tt.sold_count + coalesce((SELECT sum(b.sold_count) FROM ticket_type_bucket b WHERE b.ticket_type_id = tt.id), 0))::bigint`
)

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// inventoryOf reads the inventory of the ticket types matching where (on ticket_type tt, argument $1).
func inventoryOf(ctx context.Context, q querier, where string, arg any) ([]*commercev1.TicketTypeInventory, error) {
	rows, err := q.Query(ctx, `SELECT tt.id::text, tt.show_id::text, tt.mode::text, tt.capacity::bigint, `+ttHeld+`, `+ttSold+`,
       tt.inventory_buckets FROM ticket_type tt WHERE `+where+` ORDER BY tt.show_id, tt.id`, arg)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*commercev1.TicketTypeInventory, error) {
		v := &commercev1.TicketTypeInventory{}
		var buckets int16
		if err := r.Scan(&v.TicketTypeId, &v.ShowId, &v.Mode, &v.Capacity, &v.Held, &v.Sold, &buckets); err != nil {
			return nil, err
		}
		v.InventoryBuckets = int32(buckets)
		if v.Capacity != nil {
			a := *v.Capacity - v.Held - v.Sold
			v.Available = &a
		}
		return v, nil
	})
}

func showIDs(ids []string) ([]string, error) {
	if len(ids) > MaxBatch {
		return nil, invalid("show_ids: at most 200")
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !validID(id) {
			return nil, invalid("show_ids: invalid item")
		}
		out = append(out, strings.ToLower(id))
	}
	return out, nil
}

// GetInventory reads the shows' ticket type counters and seat snapshots (sections with their seat and
// assigned counts, and the ticket types their seats are priced as). A show commerce does not know has no
// entries.
func (s *Service) GetInventory(ctx context.Context, ids []string) (*commercev1.GetInventoryResponse, error) {
	ids, err := showIDs(ids)
	if err != nil {
		return nil, err
	}
	out := &commercev1.GetInventoryResponse{}
	if len(ids) == 0 {
		return out, nil
	}
	if out.TicketTypes, err = inventoryOf(ctx, s.Pool, `tt.show_id = ANY($1::uuid[])`, ids); err != nil {
		return nil, err
	}
	byShow := map[string]*commercev1.ShowSeatInventory{}
	show := func(id string) *commercev1.ShowSeatInventory {
		v, ok := byShow[id]
		if !ok {
			v = &commercev1.ShowSeatInventory{ShowId: id}
			byShow[id] = v
			out.Shows = append(out.Shows, v)
		}
		return v
	}
	rows, err := s.Pool.Query(ctx, `SELECT show_id::text, count(*), count(*) FILTER (WHERE status = 'blocked' AND block_reason = 'UNASSIGNED')
      FROM show_seat WHERE show_id = ANY($1::uuid[]) GROUP BY show_id ORDER BY show_id`, ids)
	if err != nil {
		return nil, err
	}
	var id string
	var seats, unassigned int64
	if _, err := pgx.ForEachRow(rows, []any{&id, &seats, &unassigned}, func() error {
		v := show(id)
		v.Seats, v.Unassigned = seats, unassigned
		return nil
	}); err != nil {
		return nil, err
	}
	srows, err := s.Pool.Query(ctx, `SELECT sc.show_id::text, sc.section_id::text, coalesce(sc.code, ''), sc.name, sc.geometry, sc.color,
       sc.sort_order, sc.is_zone, count(sh.id), count(sh.ticket_type_id),
       coalesce(array_agg(DISTINCT sh.ticket_type_id::text) FILTER (WHERE sh.ticket_type_id IS NOT NULL), '{}')
     FROM show_section sc
     LEFT JOIN show_seat sh ON sh.show_id = sc.show_id AND sh.section_id = sc.section_id
     WHERE sc.show_id = ANY($1::uuid[])
     GROUP BY sc.show_id, sc.section_id, sc.code, sc.name, sc.geometry, sc.color, sc.sort_order, sc.is_zone
     ORDER BY sc.show_id, sc.sort_order, sc.code`, ids)
	if err != nil {
		return nil, err
	}
	defer srows.Close()
	for srows.Next() {
		var showID string
		sec := &commercev1.SectionInventory{Section: &commercev1.ShowSection{}}
		var sort int32
		if err := srows.Scan(&showID, &sec.Section.SectionId, &sec.Section.Code, &sec.Section.Name, &sec.Section.Geometry,
			&sec.Section.Color, &sort, &sec.Section.Zone, &sec.Seats, &sec.Assigned, &sec.TicketTypeIds); err != nil {
			return nil, err
		}
		sec.Section.SortOrder = sort
		v := show(showID)
		v.Sections = append(v.Sections, sec)
	}
	return out, srows.Err()
}

// GetEventSales sums each event's ticket types (via commerce's sale_show rows): capacity of the GA types,
// held and sold over all of them. Every requested event is answered (zeros when commerce has none).
func (s *Service) GetEventSales(ctx context.Context, eventIDs []string) ([]*commercev1.EventSales, error) {
	if len(eventIDs) > MaxBatch {
		return nil, invalid("event_ids: at most 200")
	}
	ids := make([]string, 0, len(eventIDs))
	for _, id := range eventIDs {
		if !validID(id) {
			return nil, fail(http.StatusBadRequest, "VALIDATION_FAILED", "Invalid request.", map[string]any{"issues": []string{"event_ids: invalid item"}})
		}
		ids = append(ids, strings.ToLower(id))
	}
	out := make([]*commercev1.EventSales, 0, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT e.id::text, coalesce(sum(tt.capacity), 0)::bigint, coalesce(sum(`+ttHeld+`), 0)::bigint,
       coalesce(sum(`+ttSold+`), 0)::bigint
     FROM unnest($1::uuid[]) AS e(id)
     LEFT JOIN commerce.sale_show ss ON ss.event_id = e.id
     LEFT JOIN ticket_type tt ON tt.show_id = ss.id
     GROUP BY e.id ORDER BY e.id`, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*commercev1.EventSales, error) {
		v := &commercev1.EventSales{}
		return v, r.Scan(&v.EventId, &v.Capacity, &v.Held, &v.Sold)
	})
}
