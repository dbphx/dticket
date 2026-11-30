//go:build int

package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/testkit"
)

var bg = context.Background()

type env struct {
	pool *pgxpool.Pool
	svc  *Service
	inv  commercev1.InventoryAdminServiceClient
	rep  commercev1.ReportServiceClient
}

// start serves the inventory admin over a real commerce gRPC server (grpcx chain, allowlist; the client is
// catalog), as the backoffice reaches it with INVENTORY_ADMIN=grpc.
func start(t *testing.T) *env {
	pool, err := platform.NewPGPool(bg, testkit.StartPG(t), 16, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	svc := &Service{Pool: pool, Log: slog.New(slog.DiscardHandler)}
	cc := testkit.StartCommerceGRPC(t, func(s grpc.ServiceRegistrar) { Register(s, svc) },
		grpcx.ReadMethods(commercev1.InventoryAdminService_ServiceDesc, commercev1.ReportService_ServiceDesc)...)
	return &env{pool: pool, svc: svc, inv: commercev1.NewInventoryAdminServiceClient(cc), rep: commercev1.NewReportServiceClient(cc)}
}

func (e *env) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.pool.Exec(bg, sql, args...)
	require.NoError(t, err)
}

func (e *env) scalar(t *testing.T, sql string, args ...any) any {
	t.Helper()
	var v any
	require.NoError(t, e.pool.QueryRow(bg, sql, args...).Scan(&v))
	return v
}

// seed creates, by SQL, an event (status), one show and a GA ticket type (capacity, buckets) on catalog's side
// and projects it as catalog's push does: commerce's sale rows, its inventory row and buckets.
func (e *env) seed(t *testing.T, eventStatus string, capacity, buckets int) (eventID, showID, ttID string) {
	t.Helper()
	eventID, showID, ttID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	cat, venue := uuid.NewString(), uuid.NewString()
	e.exec(t, `INSERT INTO category (id, name) VALUES ($1, 'Âm nhạc')`, cat)
	e.exec(t, `INSERT INTO venue (id, name, province_code) VALUES ($1, 'Nhà thi đấu', '79')`, venue)
	e.exec(t, `INSERT INTO event (id, slug, title, category_id, organizer_name, status) VALUES ($1, $2, 'Sự kiện', $3, 'BTC', $4)`,
		eventID, "ev-"+eventID[:8], cat, eventStatus)
	e.exec(t, `INSERT INTO show (id, event_id, venue_id, starts_at, ends_at) VALUES ($1, $2, $3, now() + interval '30 days', now() + interval '30 days 3 hours')`,
		showID, eventID, venue)
	e.exec(t, `INSERT INTO catalog.ticket_type (id, show_id, seq_no, code, name, price, mode, initial_capacity, inventory_buckets,
        max_per_order, sale_starts_at, sale_ends_at)
      VALUES ($1, $2, 1, 'GA', 'Vé thường', 100000, 'GA', $3, $4, 10, now() - interval '1 hour', now() + interval '1 day')`,
		ttID, showID, capacity, buckets)
	tx, err := e.pool.Begin(bg)
	require.NoError(t, err)
	testkit.OnCatalogPath(t, tx)
	st, err := catalog.BuildEventState(bg, tx, eventID)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback(bg))
	_, err = saleproj.ApplyEventState(bg, e.pool, st)
	require.NoError(t, err)
	require.EqualValues(t, capacity, e.scalar(t, `SELECT capacity FROM ticket_type WHERE id = $1`, ttID), "inventory row on first sight")
	require.EqualValues(t, buckets, e.scalar(t, `SELECT inventory_buckets FROM ticket_type WHERE id = $1`, ttID))
	if buckets > 1 {
		require.EqualValues(t, capacity, e.scalar(t, `SELECT sum(capacity) FROM ticket_type_bucket WHERE ticket_type_id = $1`, ttID))
	}
	return eventID, showID, ttID
}

func ctx6() (context.Context, context.CancelFunc) {
	return context.WithTimeout(grpcx.WithActor(bg, "00000000-0000-4000-8000-0000000000a1"), 6*time.Second)
}

func (e *env) setCapacity(capacity *int64, buckets *int32, tt string) error {
	ctx, cancel := ctx6()
	defer cancel()
	_, err := e.inv.SetCapacity(ctx, &commercev1.SetCapacityRequest{TicketTypeId: tt, Capacity: capacity, InventoryBuckets: buckets})
	return err
}

func i64(v int64) *int64 { return &v }
func i32(v int32) *int32 { return &v }

// render is the backoffice's answer to a gRPC error (api.RenderGRPCError, as catalogadmin maps commerce's 4xx).
func render(err error) (int, string, map[string]any, string) {
	rec := httptest.NewRecorder()
	api.RenderGRPCError(rec, err)
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body.Error.Code, body.Error.Details, rec.Header().Get("Retry-After")
}

// Ported from catalogadmin (the capacity PATCH under buyers), now through commerce's gRPC: holds and capacity
// changes run concurrently; no oversell, the buckets always sum to the capacity, every hold is counted.
func TestCapacityWhileHolding(t *testing.T) {
	e := start(t)
	_, show, tt := e.seed(t, "ON_SALE", 5000, 4)
	ctx, cancel := context.WithTimeout(bg, 2*time.Second)
	defer cancel()

	var holds, soldOut atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				_, err := pgerr.TxRetry(bg, e.pool, true, func(tx pgx.Tx) (inventory.Hold, error) {
					if _, err := catalog.SaleFromProjection.LockForSale(bg, tx, show); err != nil {
						return inventory.Hold{}, err
					}
					return inventory.CreateHold(bg, tx, inventory.HoldRequest{OrderID: uuid.NewString(), ShowID: show,
						CustomerID: uuid.NewString(), Items: []inventory.Item{{TicketTypeID: tt, Qty: 1}},
						TTL: 10 * time.Minute, Limit: 10})
				})
				if err == nil {
					holds.Add(1)
					continue
				}
				var ie *inventory.Error
				if !errors.Is(err, inventory.ErrBusy) && !(errors.As(err, &ie) && (ie.Code == "SOLD_OUT" || ie.Code == "INSUFFICIENT_QUANTITY")) {
					t.Errorf("hold: unexpected error %v", err)
					return
				}
				soldOut.Add(1) // capacity is moving: sold out / busy is fine
			}
		}()
	}
	var changes, refused int
	for i := 0; ctx.Err() == nil; i++ {
		err := e.setCapacity(i64(int64(3000+(i*37)%3000)), nil, tt)
		switch code, reason, _, _ := render(err); {
		case err == nil:
			changes++
		case code == 409 && reason == "CAPACITY_BELOW_COMMITTED":
			refused++
		default:
			t.Fatalf("SetCapacity: %d %s %v", code, reason, err)
		}
	}
	wg.Wait()
	t.Logf("holds %d, rejected %d, capacity changes %d, refused %d", holds.Load(), soldOut.Load(), changes, refused)
	require.Greater(t, holds.Load(), int64(0))
	require.Greater(t, changes, 0)
	v, err := inventory.CheckInvariants(bg, e.pool)
	require.NoError(t, err)
	require.Empty(t, v, fmt.Sprint(v))
	require.EqualValues(t, e.scalar(t, `SELECT capacity FROM ticket_type WHERE id = $1`, tt),
		e.scalar(t, `SELECT sum(capacity) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))
	require.EqualValues(t, holds.Load(), e.scalar(t, `SELECT sum(held_count) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))
}

// Below held + sold: FAILED_PRECONDITION with reason CAPACITY_BELOW_COMMITTED, which the backoffice renders as
// the HTTP 409 it answered before the split, with the same details; nothing changes. The other refusals keep
// their HTTP status too (400 VALIDATION_FAILED for a SEATED type's capacity, 404 for an unknown type, 409
// BUCKETS_CHANGE_NEEDS_EMPTY), and a repeat of an applied change succeeds.
func TestSetCapacityBelowCommitted(t *testing.T) {
	e := start(t)
	_, _, tt := e.seed(t, "ON_SALE", 40, 4)
	e.exec(t, `UPDATE ticket_type_bucket SET held_count = 2, sold_count = 1 WHERE ticket_type_id = $1 AND bucket_no IN (0, 2, 3)`, tt)
	err := e.setCapacity(i64(8), nil, tt)
	require.Equal(t, codes.FailedPrecondition, status.Code(err), err)
	code, reason, details, _ := render(err)
	require.Equal(t, 409, code)
	require.Equal(t, "CAPACITY_BELOW_COMMITTED", reason)
	require.EqualValues(t, 9, details["committed"])
	require.EqualValues(t, 40, e.scalar(t, `SELECT capacity FROM ticket_type WHERE id = $1`, tt), "nothing changed")
	require.EqualValues(t, 40, e.scalar(t, `SELECT sum(capacity) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))

	err = e.setCapacity(nil, i32(2), tt)
	code, reason, details, _ = render(err)
	require.Equal(t, 409, code)
	require.Equal(t, "BUCKETS_CHANGE_NEEDS_EMPTY", reason)
	require.EqualValues(t, 9, details["committed"])

	// applied, then repeated: the same result, no error
	require.NoError(t, e.setCapacity(i64(20), nil, tt))
	require.NoError(t, e.setCapacity(i64(20), nil, tt))
	require.EqualValues(t, 20, e.scalar(t, `SELECT sum(capacity) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))
	ctx, cancel := context.WithTimeout(bg, 2*time.Second)
	defer cancel()
	inv, err := e.inv.GetInventory(ctx, &commercev1.GetInventoryRequest{ShowIds: []string{
		e.scalar(t, `SELECT show_id::text FROM ticket_type WHERE id = $1`, tt).(string)}})
	require.NoError(t, err)
	require.Len(t, inv.GetTicketTypes(), 1)
	got := inv.GetTicketTypes()[0]
	require.EqualValues(t, 20, got.GetCapacity())
	require.EqualValues(t, 6, got.GetHeld())
	require.EqualValues(t, 3, got.GetSold())
	require.EqualValues(t, 11, got.GetAvailable())

	code, reason, _, _ = render(e.setCapacity(i64(5), nil, uuid.NewString()))
	require.Equal(t, 404, code)
	require.Equal(t, "TICKET_TYPE_NOT_FOUND", reason)
	e.exec(t, `INSERT INTO ticket_type (id, show_id, seq_no, code, name, price, mode, sale_starts_at, sale_ends_at)
      SELECT $2, show_id, 2, 'SEAT', 'Ghế', 1, 'SEATED', sale_starts_at, sale_ends_at FROM ticket_type WHERE id = $1`, tt, uuid.NewString())
	seated := e.scalar(t, `SELECT id::text FROM ticket_type WHERE code = 'SEAT'`).(string)
	code, reason, details, _ = render(e.setCapacity(i64(5), nil, seated))
	require.Equal(t, 400, code)
	require.Equal(t, "VALIDATION_FAILED", reason)
	require.Contains(t, fmt.Sprint(details["issues"]), "SEATED")

	// event-level sales: the event's totals
	ev := e.scalar(t, `SELECT event_id::text FROM commerce.sale_show ss JOIN ticket_type tt ON tt.show_id = ss.id WHERE tt.id = $1`, tt).(string)
	sales, err := e.rep.GetEventSales(ctx, &commercev1.GetEventSalesRequest{EventIds: []string{ev, uuid.NewString()}})
	require.NoError(t, err)
	require.Len(t, sales.GetEvents(), 2)
	for _, s := range sales.GetEvents() {
		if s.GetEventId() == ev {
			require.EqualValues(t, 20, s.GetCapacity())
			require.EqualValues(t, 3, s.GetSold())
			require.EqualValues(t, 6, s.GetHeld())
		} else {
			require.Zero(t, s.GetCapacity(), "an event commerce does not know: zeros")
		}
	}
}

// Buyers hold the event's sale rows FOR SHARE past lock_timeout: SetCapacity (and the other writes) give up
// after ~5 s with UNAVAILABLE ADMIN_BUSY_RETRY, which the backoffice renders as 503 with Retry-After: 2.
// Nothing changes; once the buyer is done the same call goes through.
func TestAdminBusyRetryMapping(t *testing.T) {
	e := start(t)
	_, show, tt := e.seed(t, "DRAFT", 40, 1)
	share, err := e.pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = share.Rollback(bg) }()
	_, err = catalog.SaleFromProjection.LockForSale(bg, share, show) // DRAFT: closed, but the rows are share-locked
	require.ErrorIs(t, err, catalog.ErrSalesClosed)

	writes := map[string]func() error{
		"SetCapacity": func() error { return e.setCapacity(i64(50), nil, tt) },
		"DeleteTicketType": func() error {
			ctx, cancel := ctx6()
			defer cancel()
			_, err := e.inv.DeleteTicketType(ctx, &commercev1.DeleteTicketTypeRequest{TicketTypeId: tt})
			return err
		},
		"MaterializeSeats": func() error {
			ctx, cancel := ctx6()
			defer cancel()
			_, err := e.inv.MaterializeSeats(ctx, &commercev1.MaterializeSeatsRequest{ShowId: show})
			return err
		},
	}
	for name, w := range writes {
		t0 := time.Now()
		err := w()
		took := time.Since(t0)
		require.Equal(t, codes.Unavailable, status.Code(err), "%s: %v", name, err)
		code, reason, _, retry := render(err)
		require.Equal(t, 503, code, name)
		require.Equal(t, "ADMIN_BUSY_RETRY", reason, name)
		require.Equal(t, "2", retry, name)
		require.GreaterOrEqual(t, took, 4500*time.Millisecond, "%s waited for the lock_timeout", name)
		require.Less(t, took, 6*time.Second, name)
	}
	require.EqualValues(t, 40, e.scalar(t, `SELECT capacity FROM ticket_type WHERE id = $1`, tt))
	require.NoError(t, share.Rollback(bg))
	require.NoError(t, e.setCapacity(i64(50), nil, tt))
	require.EqualValues(t, 50, e.scalar(t, `SELECT capacity FROM ticket_type WHERE id = $1`, tt))
}

// MaterializeSeats replaces a show's seats only while the event is a draft (409 EVENT_NOT_DRAFT, from
// commerce's own sale row) and nothing is held or sold (409 SEATS_IN_USE). The layout catalog sends becomes
// the show's seats (blocked/UNASSIGNED, in idx order), sections and view box; a repeat replaces them; seats
// are then assigned and blocked by AssignSeats, and counted per venue.
func TestMaterializeOnlyDraft(t *testing.T) {
	e := start(t)
	eventID, show, _ := e.seed(t, "DRAFT", 10, 1)
	venue := e.scalar(t, `SELECT venue_id::text FROM show WHERE id = $1`, show).(string)
	secA, zone := uuid.NewString(), uuid.NewString()
	layout := &commercev1.MaterializeSeatsRequest{ShowId: show, ViewBox: []int32{0, 0, 100, 50},
		Sections: []*commercev1.ShowSection{{SectionId: secA, Code: "A", Name: "Khu A", SortOrder: 0},
			{SectionId: zone, Code: "Z", Name: "Đứng", SortOrder: 1, Zone: true}}}
	for i := 0; i < 6; i++ {
		x := float64(i * 10)
		layout.Seats = append(layout.Seats, &commercev1.LayoutSeat{SeatId: uuid.NewString(), SectionId: secA, RowLabel: "A",
			SeatNumber: fmt.Sprint(i + 1), RowOrder: 0, PosInRow: int32(i), Idx: int32(i), Rank: int32(1000 + i), X: &x})
	}
	materialize := func() (int64, error) {
		ctx, cancel := ctx6()
		defer cancel()
		r, err := e.inv.MaterializeSeats(ctx, layout)
		return r.GetCount(), err
	}
	n, err := materialize()
	require.NoError(t, err)
	require.EqualValues(t, 6, n)
	require.EqualValues(t, 6, e.scalar(t, `SELECT count(*) FROM show_seat WHERE show_id = $1 AND status = 'blocked' AND block_reason = 'UNASSIGNED'`, show))
	require.Equal(t, "A/1", e.scalar(t, `SELECT row_label || '/' || seat_number FROM show_seat WHERE show_id = $1 ORDER BY idx LIMIT 1`, show))
	require.EqualValues(t, 2, e.scalar(t, `SELECT count(*) FROM show_section WHERE show_id = $1`, show))
	require.Equal(t, "[0, 0, 100, 50]", e.scalar(t, `SELECT seatmap_view_box::text FROM commerce.sale_show WHERE id = $1`, show))
	n, err = materialize() // a repeat: same seats again
	require.NoError(t, err)
	require.EqualValues(t, 6, n)
	require.EqualValues(t, 6, e.scalar(t, `SELECT count(*) FROM show_seat WHERE show_id = $1`, show))

	// assign: a SEATED ticket type of the show, by section code (of the show's snapshot); block one
	seated := uuid.NewString()
	e.exec(t, `INSERT INTO ticket_type (id, show_id, seq_no, code, name, price, mode, sale_starts_at, sale_ends_at)
      VALUES ($1, $2, 2, 'VIP', 'Ghế VIP', 1, 'SEATED', now(), now() + interval '1 day')`, seated, show)
	ctx, cancel := ctx6()
	defer cancel()
	a, err := e.inv.AssignSeats(ctx, &commercev1.AssignSeatsRequest{ShowId: show, TicketTypeId: &seated, SectionCodes: []string{"A"}})
	require.NoError(t, err)
	require.EqualValues(t, 6, a.GetUpdated())
	require.EqualValues(t, 6, a.GetMatched())
	one := e.scalar(t, `SELECT id::text FROM show_seat WHERE show_id = $1 ORDER BY idx LIMIT 1`, show).(string)
	b, err := e.inv.AssignSeats(ctx, &commercev1.AssignSeatsRequest{ShowId: show, SeatIds: []string{one}, Block: true})
	require.NoError(t, err)
	require.EqualValues(t, 1, b.GetUpdated())
	inv, err := e.inv.GetInventory(ctx, &commercev1.GetInventoryRequest{ShowIds: []string{show}})
	require.NoError(t, err)
	require.Len(t, inv.GetShows(), 1)
	require.EqualValues(t, 6, inv.GetShows()[0].GetSeats())
	require.EqualValues(t, 0, inv.GetShows()[0].GetUnassigned())
	require.Len(t, inv.GetShows()[0].GetSections(), 2)

	// a held seat: refused, the seats stay
	e.exec(t, `INSERT INTO hold (id, order_id, show_id, customer_id, status, expires_at, total_qty)
      VALUES ($1, $2, $3, $4, 'ACTIVE', now() + interval '10 minutes', 1)`, uuid.NewString(), uuid.NewString(), show, uuid.NewString())
	e.exec(t, `UPDATE show_seat SET status = 'held', hold_id = (SELECT id FROM hold WHERE show_id = $1) WHERE id =
      (SELECT id FROM show_seat WHERE show_id = $1 AND status = 'available' ORDER BY idx LIMIT 1)`, show)
	held, err := e.inv.CountCommittedSeatsByVenue(ctx, &commercev1.CountCommittedSeatsByVenueRequest{VenueId: venue})
	require.NoError(t, err)
	require.EqualValues(t, 1, held.GetHeld())
	_, err = materialize()
	code, reason, _, _ := render(err)
	require.Equal(t, 409, code)
	require.Equal(t, "SEATS_IN_USE", reason)

	// the event is no longer a draft in commerce's row: refused before anything else
	e.exec(t, `UPDATE commerce.sale_event SET status = 'PUBLISHED' WHERE id = $1`, eventID)
	_, err = materialize()
	code, reason, details, _ := render(err)
	require.Equal(t, 409, code)
	require.Equal(t, "EVENT_NOT_DRAFT", reason)
	require.Equal(t, "PUBLISHED", details["status"])
	require.EqualValues(t, 6, e.scalar(t, `SELECT count(*) FROM show_seat WHERE show_id = $1`, show), "unchanged")
}

// Commerce's inventory admin under mTLS (prod): only catalog's certificate gets through the allowlist
// (InventoryAdminService ← catalog, ReportService ← catalog); commerce's own certificate (the api presenting
// its server certificate) and every other service are PERMISSION_DENIED, whatever their header claims. The
// handler answers a bad id before any database read, so no database is needed.
func TestInventoryAdminCallerMTLS(t *testing.T) {
	p := testkit.NewPKI(t)
	addr := testkit.StartCommerceGRPCTLS(t, func(s grpc.ServiceRegistrar) { Register(s, &Service{}) }, p.Files(t, "commerce"))
	call := func(cert, header string) (codes.Code, codes.Code) {
		cfg, err := grpcx.ClientTLS(p.Files(t, cert), "commerce")
		require.NoError(t, err)
		cc, err := grpcx.Dial(bg, addr, grpcx.ClientOptions{Caller: header, TLS: cfg})
		require.NoError(t, err)
		t.Cleanup(func() { _ = cc.Close() })
		ctx, cancel := context.WithTimeout(bg, 2*time.Second)
		defer cancel()
		_, err = commercev1.NewInventoryAdminServiceClient(cc).SetCapacity(ctx, &commercev1.SetCapacityRequest{TicketTypeId: "x"})
		_, rerr := commercev1.NewReportServiceClient(cc).GetEventSales(ctx, &commercev1.GetEventSalesRequest{EventIds: []string{"x"}})
		return status.Code(err), status.Code(rerr)
	}
	inv, rep := call("catalog", "catalog")
	require.Equal(t, codes.NotFound, inv, "catalog reaches SetCapacity (TICKET_TYPE_NOT_FOUND)")
	require.Equal(t, codes.InvalidArgument, rep, "catalog reaches GetEventSales (VALIDATION_FAILED)")
	for _, name := range []string{"commerce", "notification", "waiting-room", "identity"} {
		inv, rep := call(name, "catalog")
		require.Equal(t, codes.PermissionDenied, inv, "SetCapacity ← %s", name)
		require.Equal(t, codes.PermissionDenied, rep, "GetEventSales ← %s", name)
	}
}

// Fix round 1: DeleteTicketType checks the sale has not opened under commerce's own lock (command-first:
// catalog's check ran outside a transaction): on an ON_SALE event it is 409 TICKET_TYPE_IN_USE and the
// inventory row stays; on a draft it deletes, and a repeat is a no-op success.
func TestDeleteTicketTypeOnlyBeforeSale(t *testing.T) {
	e := start(t)
	del := func(tt string) (*commercev1.DeleteTicketTypeResponse, error) {
		ctx, cancel := ctx6()
		defer cancel()
		return e.inv.DeleteTicketType(ctx, &commercev1.DeleteTicketTypeRequest{TicketTypeId: tt})
	}
	_, _, onSale := e.seed(t, "ON_SALE", 10, 1)
	_, err := del(onSale)
	code, reason, details, _ := render(err)
	require.Equal(t, 409, code)
	require.Equal(t, "TICKET_TYPE_IN_USE", reason)
	require.Equal(t, "ON_SALE", details["eventStatus"])
	require.EqualValues(t, 1, e.scalar(t, `SELECT count(*) FROM ticket_type WHERE id = $1`, onSale), "the row stays")

	_, _, draft := e.seed(t, "DRAFT", 10, 2)
	r, err := del(draft)
	require.NoError(t, err)
	require.True(t, r.GetDeleted())
	require.EqualValues(t, 0, e.scalar(t, `SELECT count(*) FROM ticket_type_bucket WHERE ticket_type_id = $1`, draft))
	r, err = del(draft)
	require.NoError(t, err)
	require.False(t, r.GetDeleted(), "repeat: nothing to do")
}
