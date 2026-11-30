package catalogadmin

// Commerce's inventory behind the backoffice (plan services-split Task 11; INVENTORY_ADMIN). Catalog keeps the
// definitions (catalog_ticket_type_def: code, name, price, mode, zone, status, sale window, limits) and the
// venue seat maps; the stock is commerce's: capacity and buckets, held / sold, a show's seats and its seat map
// snapshot. The backoffice reaches it through InventoryAdmin:
//
//   - grpc (default): commerce's InventoryAdminService / ReportService on its gRPC port (caller catalog;
//     in-binary while catalog and commerce share the api: loopback to its own :9023).
//   - inprocess (the rollback): the same server called in-process (inventory/admin.NewLocal).
//
// Writes go to commerce first (command-first, as the sale state commands): capacity / buckets
// (SetCapacity), a ticket type's inventory row (DeleteTicketType, before the definition is deleted), a show's
// seats (MaterializeSeats, AssignSeats). Commerce applies them under its own locks (sale_event → sale_show FOR
// UPDATE: they wait for holds in flight), then catalog runs its transaction. A failed call leaves catalog
// unchanged (503, or commerce's own 4xx); a catalog transaction that fails after the call leaves the command
// applied, and the admin's repeat is a no-op success on commerce's side. A new ticket type needs no call: its
// definition is in the event-state snapshot catalog pushes after the commit, and commerce creates the
// inventory row on first sight (initial capacity, inventory buckets).
//
// Reads (the event list's sold / capacity, a show's counters and sections) are called after the transaction
// (fillInventory); on a failure the page still answers, marked degraded.

import (
	"context"
	"net/http"
	"sort"
	"time"

	"google.golang.org/grpc"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	commonv1 "github.com/dticket/backend/gen/dticket/common/v1"
	"github.com/dticket/backend/internal/platform/grpcx"
)

// InventoryAdmin is commerce's inventory as the backoffice uses it (INVENTORY_ADMIN: GRPCInventory, or
// inventory/admin.NewLocal in-process).
type InventoryAdmin interface {
	commercev1.InventoryAdminServiceClient
	commercev1.ReportServiceClient
}

type grpcInventory struct {
	commercev1.InventoryAdminServiceClient
	commercev1.ReportServiceClient
}

// GRPCInventory is the gRPC client of commerce's InventoryAdminService and ReportService on cc.
func GRPCInventory(cc grpc.ClientConnInterface) InventoryAdmin {
	return grpcInventory{commercev1.NewInventoryAdminServiceClient(cc), commercev1.NewReportServiceClient(cc)}
}

// WithInventory sets commerce's inventory. Without it the stock-changing routes answer 503 and the pages are
// degraded.
func (m *Module) WithInventory(inv InventoryAdmin) *Module {
	m.inv = inv
	return m
}

const (
	// invWriteTimeout bounds an inventory write (commerce's lock_timeout 5 s + margin).
	invWriteTimeout = 6 * time.Second
	// invReadTimeout bounds GetInventory / GetEventSales.
	invReadTimeout = 2 * time.Second
)

var errInventoryUnavailable = &apiErr{status: http.StatusServiceUnavailable, code: "SERVICE_UNAVAILABLE",
	msg: "The inventory service is unavailable: nothing was changed, try again shortly.", retry: "2"}

// invWrite runs one inventory write with the actor and maps its error: commerce's own answers (4xx, and
// ADMIN_BUSY_RETRY when buyers hold the event) pass through with their status, details and Retry-After;
// anything else (commerce down, an internal error) is 503 SERVICE_UNAVAILABLE.
func (m *Module) invWrite(ctx context.Context, staff string, call func(ctx context.Context, actor *commonv1.Actor) error) error {
	if m.inv == nil {
		m.log.Error("catalog admin: no inventory service configured")
		return errInventoryUnavailable
	}
	cctx, cancel := context.WithTimeout(grpcx.WithActor(ctx, staff), invWriteTimeout)
	defer cancel()
	return m.invErr(call(cctx, &commonv1.Actor{StaffId: staff}))
}

func (m *Module) invErr(err error) error {
	if err == nil {
		return nil
	}
	status, code, msg, details, retry := grpcx.HTTPError(err)
	if status >= 500 && code != "ADMIN_BUSY_RETRY" {
		m.log.Error("catalog admin: inventory call failed, catalog unchanged", "err", err.Error())
		return errInventoryUnavailable
	}
	ae := fail(status, code, msg, details)
	if retry > 0 {
		ae.retry = grpcx.RetryAfterSeconds(retry)
	}
	return ae
}

// maxBuckets is the most inventory buckets of a GA ticket type (commerce's ticket_type CHECK).
const maxBuckets = 64

// invRead runs one inventory read (2 s) and maps its error as invErr.
func (m *Module) invRead(ctx context.Context, call func(ctx context.Context) error) error {
	if m.inv == nil {
		m.log.Error("catalog admin: no inventory service configured")
		return errInventoryUnavailable
	}
	cctx, cancel := context.WithTimeout(ctx, invReadTimeout)
	defer cancel()
	return m.invErr(call(cctx))
}

// inventory reads the shows' stock (nil, false when commerce cannot be read).
func (m *Module) inventory(ctx context.Context, showIDs []string) (*commercev1.GetInventoryResponse, bool) {
	if len(showIDs) == 0 {
		return &commercev1.GetInventoryResponse{}, true
	}
	if m.inv == nil {
		return nil, false
	}
	cctx, cancel := context.WithTimeout(ctx, invReadTimeout)
	defer cancel()
	out, err := m.inv.GetInventory(cctx, &commercev1.GetInventoryRequest{ShowIds: showIDs})
	if err != nil {
		m.log.Warn("catalog admin: inventory read failed, page degraded", "err", err.Error())
		return nil, false
	}
	return out, true
}

// fillInventory completes a response with commerce's stock (route, after the transaction and the push):
// events, shows and ticket types get their counters and seat map sections, the event list its sold /
// capacity. Anything else is returned as it is.
func (m *Module) fillInventory(ctx context.Context, v any) any {
	switch x := v.(type) {
	case EventView:
		ids := make([]string, 0, len(x.Shows))
		for _, s := range x.Shows {
			ids = append(ids, s.ID)
		}
		inv, ok := m.inventory(ctx, ids)
		x.Degraded = !ok
		for i := range x.Shows {
			fillShow(&x.Shows[i], inv)
		}
		return x
	case ShowView:
		inv, ok := m.inventory(ctx, []string{x.ID})
		x.Degraded = !ok
		fillShow(&x, inv)
		return x
	case TicketTypeView:
		inv, ok := m.inventory(ctx, []string{x.ShowID})
		x.Degraded = !ok
		fillTT(&x, inv)
		return x
	case eventList:
		m.fillSales(ctx, &x)
		return x
	}
	return v
}

func ttInventory(inv *commercev1.GetInventoryResponse, id string) *commercev1.TicketTypeInventory {
	for _, t := range inv.GetTicketTypes() {
		if t.GetTicketTypeId() == id {
			return t
		}
	}
	return nil
}

// fillTT sets the ticket type's counters from inv. A ticket type commerce has no row for yet keeps the
// definition's initial capacity with nothing held or sold; with inv nil (degraded) available is unknown.
func fillTT(t *TicketTypeView, inv *commercev1.GetInventoryResponse) {
	if inv == nil {
		t.Degraded, t.Available = true, nil
		return
	}
	x := ttInventory(inv, t.ID)
	if x == nil {
		return
	}
	t.Held, t.Sold, t.Capacity, t.Available = int(x.GetHeld()), int(x.GetSold()), intPtr(x.Capacity), intPtr(x.Available)
}

func intPtr(v *int64) *int {
	if v == nil {
		return nil
	}
	n := int(*v)
	return &n
}

// fillShow sets the show's ticket type counters and its seat map sections from inv (nil: degraded, no
// sections).
func fillShow(s *ShowView, inv *commercev1.GetInventoryResponse) {
	s.Degraded = inv == nil
	codes := map[string]string{}
	for i := range s.TicketTypes {
		fillTT(&s.TicketTypes[i], inv)
		codes[s.TicketTypes[i].ID] = s.TicketTypes[i].Code
	}
	s.Sections = []ShowSectionView{}
	if inv == nil {
		return
	}
	for _, sh := range inv.GetShows() {
		if sh.GetShowId() != s.ID {
			continue
		}
		for _, sec := range sh.GetSections() {
			v := ShowSectionView{Code: sec.GetSection().GetCode(), Name: sec.GetSection().GetName(), Color: sec.GetSection().Color,
				Geometry: sec.GetSection().Geometry, Zone: sec.GetSection().GetZone(), Seats: int(sec.GetSeats()),
				Assigned: int(sec.GetAssigned()), TicketTypes: []string{}}
			if v.Zone { // the ticket types selling the zone (definitions)
				for _, t := range s.TicketTypes {
					if t.ZoneCode != nil && *t.ZoneCode == v.Code {
						v.TicketTypes = append(v.TicketTypes, t.Code)
					}
				}
			} else {
				for _, id := range sec.GetTicketTypeIds() {
					if c, ok := codes[id]; ok {
						v.TicketTypes = append(v.TicketTypes, c)
					}
				}
			}
			sort.Strings(v.TicketTypes)
			s.Sections = append(s.Sections, v)
		}
	}
}

// eventList is GET /v1/admin/events: the events with commerce's sold / capacity.
type eventList struct {
	Items    []EventListItem `json:"items"`
	Degraded bool            `json:"degraded,omitempty"`
}

// fillSales sets each listed event's capacity and sold (ReportService.GetEventSales, ≤ 200 events a call).
func (m *Module) fillSales(ctx context.Context, l *eventList) {
	if m.inv == nil {
		l.Degraded = len(l.Items) > 0
		return
	}
	byID := map[string]*EventListItem{}
	ids := make([]string, 0, len(l.Items))
	for i := range l.Items {
		byID[l.Items[i].ID] = &l.Items[i]
		ids = append(ids, l.Items[i].ID)
	}
	for start := 0; start < len(ids); start += 200 {
		cctx, cancel := context.WithTimeout(ctx, invReadTimeout)
		out, err := m.inv.GetEventSales(cctx, &commercev1.GetEventSalesRequest{EventIds: ids[start:min(start+200, len(ids))]})
		cancel()
		if err != nil {
			m.log.Warn("catalog admin: sales read failed, list degraded", "err", err.Error())
			l.Degraded = true
			return
		}
		for _, e := range out.GetEvents() {
			if x, ok := byID[e.GetEventId()]; ok {
				x.Capacity, x.Sold = e.GetCapacity(), e.GetSold()
			}
		}
	}
}

// zoneInSnapshot checks that zone is a zone section of the show's seat map snapshot (commerce's
// show_section, made by materialize): 422 ZONE_NOT_FOUND otherwise, 503 when commerce cannot be read.
func (m *Module) zoneInSnapshot(ctx context.Context, showID string, zone *string) error {
	if zone == nil {
		return nil
	}
	inv, ok := m.inventory(ctx, []string{showID})
	if !ok {
		return errInventoryUnavailable
	}
	for _, sh := range inv.GetShows() {
		for _, sec := range sh.GetSections() {
			if sh.GetShowId() == showID && sec.GetSection().GetZone() && sec.GetSection().GetCode() == *zone {
				return nil
			}
		}
	}
	return errZoneNotFound
}
