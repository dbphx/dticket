//go:build int

package catalogadmin

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/platform/grpcx"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/pgerr"
)

// seedGA creates an ON_SALE event, one show and a GA ticket type with the given capacity and bucket count
// (bucket rows split evenly), by SQL: catalog's rows (with the definition) and commerce's (inventory row,
// buckets, the sale projection).
func (e *env) seedGA(t *testing.T, capacity, buckets int) (showID, ttID string) {
	t.Helper()
	evID, showID, ttID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO event (id, slug, title, category_id, organizer_name, status) VALUES ($1,$2,'Sự kiện thử',$3,'BTC','ON_SALE')`,
		evID, "ev-"+evID[:8], e.categoryID)
	e.exec(`INSERT INTO show (id, event_id, venue_id, starts_at, ends_at) VALUES ($1,$2,$3, now() + interval '30 days', now() + interval '30 days 3 hours')`,
		showID, evID, e.venueID)
	e.exec(`INSERT INTO commerce.ticket_type (id, show_id, seq_no, code, name, price, mode, capacity, inventory_buckets, max_per_order, sale_starts_at, sale_ends_at, status)
      VALUES ($1,$2,1,'GA','Vé thường',100000,'GA',$3,$4,10, now() - interval '1 hour', now() + interval '1 day','ACTIVE')`,
		ttID, showID, capacity, buckets)
	e.exec(`INSERT INTO ticket_type (id, show_id, seq_no, code, name, price, mode, initial_capacity, inventory_buckets,
        max_per_order, sale_starts_at, sale_ends_at, status)
      SELECT id, show_id, seq_no, code, name, price, mode::text::catalog.inventory_mode, capacity, inventory_buckets, max_per_order,
        sale_starts_at, sale_ends_at, status FROM commerce.ticket_type WHERE id = $1`, ttID)
	if buckets > 1 {
		e.exec(`INSERT INTO ticket_type_bucket (ticket_type_id, bucket_no, capacity)
          SELECT $1, g, $2::int / $3::int + CASE WHEN g < $2::int % $3::int THEN 1 ELSE 0 END FROM generate_series(0, $3::int - 1) g`,
			ttID, capacity, buckets)
	}
	e.project(t, evID) // commerce's sale rows and inventory row, as the admin routes' push makes them
	return showID, ttID
}

func (e *env) buckets(t *testing.T, tt string) (caps, committed []int) {
	t.Helper()
	rows, err := e.pool.Query(bg, `SELECT capacity, held_count + sold_count FROM ticket_type_bucket WHERE ticket_type_id = $1 ORDER BY bucket_no`, tt)
	require.NoError(t, err)
	defer rows.Close()
	for rows.Next() {
		var c, k int
		require.NoError(t, rows.Scan(&c, &k))
		caps, committed = append(caps, c), append(committed, k)
	}
	return
}

func TestCapacityBucketsRedistribute(t *testing.T) {
	e := startEnv(t)
	_, tt := e.seedGA(t, 40, 4)
	for i, c := range []int{3, 0, 5, 1} { // held / sold spread over the buckets
		e.exec(`UPDATE ticket_type_bucket SET held_count = $3, sold_count = $4 WHERE ticket_type_id = $1 AND bucket_no = $2`, tt, i, c/2, c-c/2)
	}
	r := e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"capacity": 20})
	require.Equal(t, 200, r.code, r.raw)
	caps, committed := e.buckets(t, tt)
	require.Equal(t, []int{3, 0, 5, 1}, committed)
	// free = 20 − 9 = 11 → shares 3,3,3,2 (remainder to the lowest bucket_no)
	require.Equal(t, []int{6, 3, 8, 3}, caps)
	require.EqualValues(t, 20, e.scalar(`SELECT capacity FROM commerce.ticket_type WHERE id = $1`, tt))
	require.EqualValues(t, 20, e.scalar(`SELECT sum(capacity) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))

	// growing, and shrinking exactly to the committed total
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"capacity": 9}).code)
	caps, _ = e.buckets(t, tt)
	require.Equal(t, []int{3, 0, 5, 1}, caps)
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"capacity": 1000}).code)
	caps, _ = e.buckets(t, tt)
	require.Equal(t, []int{3 + 248, 0 + 248, 5 + 248, 1 + 247}, caps)
}

func TestCapacityBelowCommitted(t *testing.T) {
	e := startEnv(t)
	_, tt := e.seedGA(t, 40, 4)
	e.exec(`UPDATE ticket_type_bucket SET held_count = 2, sold_count = 1 WHERE ticket_type_id = $1 AND bucket_no IN (0, 2, 3)`, tt)
	r := e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"capacity": 8})
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "CAPACITY_BELOW_COMMITTED", r.errCode())
	require.EqualValues(t, 9, r.body["error"].(map[string]any)["details"].(map[string]any)["committed"])
	require.EqualValues(t, 40, e.scalar(`SELECT capacity FROM commerce.ticket_type WHERE id = $1`, tt), "nothing changed")
	require.EqualValues(t, 40, e.scalar(`SELECT sum(capacity) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))
}

func TestBucketsCountChangeNeedsEmpty(t *testing.T) {
	e := startEnv(t)
	_, tt := e.seedGA(t, 10, 4)
	e.exec(`UPDATE ticket_type_bucket SET held_count = 1 WHERE ticket_type_id = $1 AND bucket_no = 3`, tt)
	r := e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"inventoryBuckets": 2})
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "BUCKETS_CHANGE_NEEDS_EMPTY", r.errCode())
	require.EqualValues(t, 4, e.scalar(`SELECT count(*) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))

	// empty: buckets are re-created splitting the capacity (remainder to the lowest bucket_no), n = 1 removes them
	e.exec(`UPDATE ticket_type_bucket SET held_count = 0 WHERE ticket_type_id = $1`, tt)
	r = e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"inventoryBuckets": 3})
	require.Equal(t, 200, r.code, r.raw)
	caps, _ := e.buckets(t, tt)
	require.Equal(t, []int{4, 3, 3}, caps)
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"inventoryBuckets": 5, "capacity": 12}).code)
	caps, _ = e.buckets(t, tt)
	require.Equal(t, []int{3, 3, 2, 2, 2}, caps)
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"inventoryBuckets": 1}).code)
	require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))
	require.EqualValues(t, 12, e.scalar(`SELECT capacity FROM commerce.ticket_type WHERE id = $1`, tt))
	// back to one bucket count: capacity then goes through the plain path; below held + sold is refused there too
	e.exec(`UPDATE commerce.ticket_type SET held_count = 5 WHERE id = $1`, tt)
	require.Equal(t, 409, e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"inventoryBuckets": 2}).code)
	require.Equal(t, "CAPACITY_BELOW_COMMITTED", e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"capacity": 4}).errCode())
	require.Equal(t, 400, e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"inventoryBuckets": 0}).code)
}

func TestCapacityWhileHolding(t *testing.T) {
	e := startEnv(t)
	show, tt := e.seedGA(t, 5000, 4)
	ctx, cancel := context.WithTimeout(bg, 2*time.Second)
	defer cancel()

	var holds, soldOut atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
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
				} else {
					var ie *inventory.Error
					if !errors.Is(err, inventory.ErrBusy) && !(errors.As(err, &ie) && (ie.Code == "SOLD_OUT" || ie.Code == "INSUFFICIENT_QUANTITY")) {
						t.Errorf("hold: unexpected error %v", err)
						return
					}
					soldOut.Add(1) // capacity is moving: sold out / busy is fine
				}
			}
		}(w)
	}
	var changes, refused int
	for i := 0; ctx.Err() == nil; i++ {
		r := e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"capacity": 3000 + (i*37)%3000})
		switch r.code {
		case 200:
			changes++
		case 409:
			require.Equal(t, "CAPACITY_BELOW_COMMITTED", r.errCode(), r.raw)
			refused++
		default:
			t.Fatalf("PATCH capacity: %d %s", r.code, r.raw)
		}
	}
	wg.Wait()
	t.Logf("holds %d, rejected %d, capacity changes %d, refused %d", holds.Load(), soldOut.Load(), changes, refused)
	require.Greater(t, holds.Load(), int64(0))
	require.Greater(t, changes, 0)

	v, err := inventory.CheckInvariants(bg, e.commerce)
	require.NoError(t, err)
	require.Empty(t, v, fmt.Sprint(v))
	require.EqualValues(t, e.scalar(`SELECT capacity FROM commerce.ticket_type WHERE id = $1`, tt), e.scalar(`SELECT sum(capacity) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))
	require.EqualValues(t, holds.Load(), e.scalar(`SELECT sum(held_count) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))
}

func TestBucketedCountersInViews(t *testing.T) {
	e := startEnv(t)
	show, tt := e.seedGA(t, 40, 4)
	e.exec(`UPDATE ticket_type_bucket SET held_count = 2, sold_count = 3 WHERE ticket_type_id = $1 AND bucket_no IN (0, 1)`, tt)
	r := e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"price": 120_000})
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 4, r.body["held"])
	require.EqualValues(t, 6, r.body["sold"])
	require.EqualValues(t, 30, r.body["available"])
	evID := e.scalar(`SELECT event_id::text FROM show WHERE id = $1`, show).(string)
	r = e.api("GET", "/v1/admin/events", nil)
	require.Equal(t, 200, r.code, r.raw)
	var sold any
	for _, it := range r.body["items"].([]any) {
		if m := it.(map[string]any); m["id"] == evID {
			sold = m["sold"]
		}
	}
	require.EqualValues(t, 6, sold)
	// delete refused: held / sold live in the buckets; event is ON_SALE so also refused by status, use DRAFT
	// (commerce checks the status itself, under its lock: the change reaches it as a snapshot)
	e.exec(`UPDATE event SET status = 'DRAFT', state_version = state_version + 1 WHERE id = $1`, evID)
	e.project(t, evID)
	r = e.api("DELETE", "/v1/admin/ticket-types/"+tt, nil)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "TICKET_TYPE_IN_USE", r.errCode())
	require.EqualValues(t, 4, e.scalar(`SELECT count(*) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))
	// an unused bucketed type deletes (buckets go with it)
	e.exec(`UPDATE ticket_type_bucket SET held_count = 0, sold_count = 0 WHERE ticket_type_id = $1`, tt)
	require.Equal(t, 204, e.api("DELETE", "/v1/admin/ticket-types/"+tt, nil).code)
}

// M-6: an admin write waiting behind buyers gives up after lock_timeout 5 s → 503 ADMIN_BUSY_RETRY,
// Retry-After: 2; it does not queue (and block new buyers) for ever. Buyers hold commerce's sale rows FOR SHARE
// (SALE_STATE_SOURCE=projection, the default), so the writes that go to commerce first wait there: the cancel
// (SaleStateService) and the capacity (InventoryAdminService.SetCapacity); catalog is left unchanged. A pause
// is a definition change: catalog commits it, and its push to commerce (ApplyEventState, the same lock) times
// out, so it answers 200 with details.propagation "pending" and commerce applies it with the next snapshot.
func TestAdminLockTimeoutBusy(t *testing.T) {
	e := startEnv(t)
	showID, tt := e.seedGA(t, 40, 1)
	share, err := e.pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = share.Rollback(bg) }()
	_, err = catalog.SaleFromProjection.LockForSale(bg, share, showID) // a buyer's hot tx holds sale_event, sale_show FOR SHARE
	require.NoError(t, err)

	calls := []struct {
		method, path string
		body         any
		busy         bool // 503 ADMIN_BUSY_RETRY; else 200 with propagation pending
	}{
		{"POST", "/v1/admin/shows/" + showID + "/cancel", map[string]any{"reason": "mưa bão"}, true},
		{"PATCH", "/v1/admin/ticket-types/" + tt, map[string]any{"status": "PAUSED"}, false},
		{"PATCH", "/v1/admin/ticket-types/" + tt, map[string]any{"capacity": 50}, true},
	}
	out := make([]resp, len(calls))
	took := make([]time.Duration, len(calls))
	var wg sync.WaitGroup
	for i, c := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t0 := time.Now()
			out[i] = e.api(c.method, c.path, c.body)
			took[i] = time.Since(t0)
		}()
	}
	wg.Wait()
	for i, r := range out {
		if calls[i].busy {
			require.Equal(t, 503, r.code, "%s %s: %s", calls[i].method, calls[i].path, r.raw)
			require.Equal(t, "ADMIN_BUSY_RETRY", r.errCode())
			require.Equal(t, "2", r.hdr.Get("Retry-After"))
		} else {
			require.Equal(t, 200, r.code, r.raw)
			require.Equal(t, "pending", r.body["details"].(map[string]any)["propagation"], r.raw)
		}
		require.GreaterOrEqual(t, took[i], 4500*time.Millisecond, "waited for the lock_timeout")
		require.Less(t, took[i], 8*time.Second)
	}
	require.Equal(t, "SCHEDULED", e.scalar(`SELECT status::text FROM show WHERE id = $1`, showID))
	require.Equal(t, "SCHEDULED", e.scalar(`SELECT status FROM commerce.sale_show WHERE id = $1`, showID))
	require.EqualValues(t, 40, e.scalar(`SELECT capacity FROM commerce.ticket_type WHERE id = $1`, tt), "capacity unchanged")
	require.Equal(t, "PAUSED", e.scalar(`SELECT status FROM ticket_type WHERE id = $1`, tt))
	require.Equal(t, "ACTIVE", e.scalar(`SELECT status FROM commerce.ticket_type WHERE id = $1`, tt), "the pause is not applied yet")

	// the buyer's tx ends: the same writes go through, and the next push carries the pause
	require.NoError(t, share.Rollback(bg))
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"capacity": 50}).code)
	require.EqualValues(t, 50, e.scalar(`SELECT capacity FROM commerce.ticket_type WHERE id = $1`, tt))
	require.Equal(t, "PAUSED", e.scalar(`SELECT status FROM commerce.ticket_type WHERE id = $1`, tt))
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+showID+"/cancel", map[string]any{"reason": "mưa bão"}).code)
}

// The 5 s bound holds for an admin write queued behind another admin write, not only behind the buyer.
// Postgres' lock_timeout is per lock wait: B first waits for A's tuple lock, gets it when A times out, then
// waits again for the buyer; with lock_timeout alone B answered after ~9 s (seen in a loaded `make test-int`).
func TestAdminLockWaitBoundedBehindAdmin(t *testing.T) {
	e := startEnv(t)
	showID, tt := e.seedGA(t, 40, 1)
	share, err := e.pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = share.Rollback(bg) }()
	// a transaction holding catalog's event and show rows FOR SHARE (the rows an admin write locks FOR UPDATE)
	_, err = share.Exec(bg, `SELECT 1 FROM event WHERE id = (SELECT event_id FROM show WHERE id = $1) FOR SHARE`, showID)
	require.NoError(t, err)
	_, err = share.Exec(bg, `SELECT 1 FROM show WHERE id = $1 FOR SHARE`, showID)
	require.NoError(t, err)

	var a, b resp
	var tookB time.Duration
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		a = e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"status": "PAUSED"})
	}()
	go func() {
		defer wg.Done()
		time.Sleep(time.Second) // A is the first waiter (it holds the tuple lock)
		t0 := time.Now()
		b = e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"capacity": 50})
		tookB = time.Since(t0)
	}()
	wg.Wait()
	for _, r := range []resp{a, b} {
		require.Equal(t, 503, r.code, r.raw)
		require.Equal(t, "ADMIN_BUSY_RETRY", r.errCode())
	}
	require.Less(t, tookB, 6500*time.Millisecond, "B waited %s", tookB)
	require.NoError(t, share.Rollback(bg))
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"capacity": 50}).code, "the event lock is free again")
}

// A pause that has answered is seen by every later hold, also of a bucketed type (whose bucket SQL does not
// re-check the status: the pause reaches commerce's ticket_type through the push, under sale_event FOR
// UPDATE, after the holds in flight; Task 10 review). SALE_STATE_SOURCE=projection, the default.
func TestPauseAnsweredRefusesBucketedHold(t *testing.T) {
	e := startEnv(t)
	show, tt := e.seedGA(t, 40, 4)
	hold := func() error {
		_, err := pgerr.TxRetry(bg, e.pool, true, func(tx pgx.Tx) (inventory.Hold, error) {
			if _, err := catalog.SaleFromProjection.LockForSale(bg, tx, show); err != nil {
				return inventory.Hold{}, err
			}
			return inventory.CreateHold(bg, tx, inventory.HoldRequest{OrderID: uuid.NewString(), ShowID: show,
				CustomerID: uuid.NewString(), Items: []inventory.Item{{TicketTypeID: tt, Qty: 1}}, TTL: 10 * time.Minute, Limit: 10})
		})
		return err
	}
	require.NoError(t, hold(), "on sale")
	r := e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"status": "PAUSED"})
	require.Equal(t, 200, r.code, r.raw)
	require.NotContains(t, r.raw, "propagation", "the pause reached commerce before the answer")
	var ie *inventory.Error
	err := hold()
	require.True(t, errors.As(err, &ie), "%v", err)
	require.Equal(t, "SALES_CLOSED", ie.Code)
	require.EqualValues(t, 1, e.scalar(`SELECT sum(held_count) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))

	require.Equal(t, 200, e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"status": "ACTIVE"}).code)
	require.NoError(t, hold(), "resumed")
}

// flakyControl is SaleControlService that fails while down (the push answers "pending").
type flakyControl struct {
	next commercev1.SaleControlServiceClient
	down atomic.Bool
	// readDown: GetAppliedVersions fails (commerce cannot be read)
	readDown atomic.Bool
}

func (f *flakyControl) ApplyEventState(ctx context.Context, in *commercev1.ApplyEventStateRequest, o ...grpc.CallOption) (*commercev1.ApplyEventStateResponse, error) {
	if f.down.Load() {
		return nil, grpcx.Error("SERVICE_UNAVAILABLE", nil, 0)
	}
	return f.next.ApplyEventState(ctx, in, o...)
}

func (f *flakyControl) GetAppliedVersions(ctx context.Context, in *commercev1.GetAppliedVersionsRequest, o ...grpc.CallOption) (*commercev1.GetAppliedVersionsResponse, error) {
	if f.readDown.Load() {
		return nil, grpcx.Error("SERVICE_UNAVAILABLE", nil, 0)
	}
	return f.next.GetAppliedVersions(ctx, in, o...)
}

// draftGA creates a draft event, a show and a GA ticket type (capacity) through the admin API.
func (e *env) draftGA(t *testing.T, slug string, capacity int) (eventID, ttID string, created resp) {
	t.Helper()
	now := time.Now()
	r := e.api("POST", "/v1/admin/events", map[string]any{"slug": slug, "title": "Sự kiện " + slug, "categoryId": e.categoryID,
		"organizerName": "BTC", "saleOpensAt": iso(now.Add(time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	eventID = r.body["id"].(string)
	r = e.api("POST", "/v1/admin/events/"+eventID+"/shows", map[string]any{"venueId": e.venueID,
		"startsAt": iso(now.Add(72 * time.Hour)), "endsAt": iso(now.Add(75 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	created = e.api("POST", "/v1/admin/shows/"+r.body["id"].(string)+"/ticket-types", map[string]any{"code": "GA", "name": "Vé thường",
		"price": 100_000, "capacity": capacity, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(70 * time.Hour))})
	require.Equal(t, 201, created.code, created.raw)
	return eventID, created.body["id"].(string), created
}

// Task 11 fix round 1: the definition tracks the capacity and buckets commerce applied, so an inventory row
// commerce recreates from a later snapshot (it lost the row: a delete whose catalog side then failed) starts
// with them, not with the creation values.
func TestCapacitySurvivesRecreate(t *testing.T) {
	e := startEnv(t)
	_, tt, _ := e.draftGA(t, "tao-lai", 100)
	r := e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"capacity": 500, "inventoryBuckets": 2})
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 500, e.scalar(`SELECT initial_capacity FROM ticket_type WHERE id = $1`, tt))
	require.EqualValues(t, 2, e.scalar(`SELECT inventory_buckets FROM ticket_type WHERE id = $1`, tt))
	// commerce loses the row (as DeleteTicketType does), catalog keeps the definition
	e.exec(`DELETE FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt)
	e.exec(`DELETE FROM commerce.ticket_type WHERE id = $1`, tt)
	r = e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"name": "Vé thường mới"}) // any write: the push
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 500, e.scalar(`SELECT capacity FROM commerce.ticket_type WHERE id = $1`, tt), "recreated with the applied capacity")
	require.EqualValues(t, 2, e.scalar(`SELECT inventory_buckets FROM commerce.ticket_type WHERE id = $1`, tt))
	require.EqualValues(t, 500, e.scalar(`SELECT sum(capacity) FROM ticket_type_bucket WHERE ticket_type_id = $1`, tt))
	require.EqualValues(t, 500, r.body["capacity"])
}

// A capacity PATCH of a type whose create's push answered "pending" (commerce has no inventory row yet) pushes
// the snapshot itself and then applies the capacity, instead of 404 TICKET_TYPE_NOT_FOUND.
func TestCapacityAfterPendingCreate(t *testing.T) {
	e := startEnv(t)
	ctl := &flakyControl{next: saleproj.LocalSaleControl(e.commerce)}
	r := chi.NewRouter()
	newAdmin(t, e.commerce, NewRepo(e.pool)).WithSaleControl(ctl).Mount(r)
	e.h = r
	now := time.Now()
	ev := e.api("POST", "/v1/admin/events", map[string]any{"slug": "cho-day", "title": "Sự kiện chờ", "categoryId": e.categoryID,
		"organizerName": "BTC", "saleOpensAt": iso(now.Add(time.Hour))})
	require.Equal(t, 201, ev.code, ev.raw)
	sh := e.api("POST", "/v1/admin/events/"+ev.body["id"].(string)+"/shows", map[string]any{"venueId": e.venueID,
		"startsAt": iso(now.Add(72 * time.Hour)), "endsAt": iso(now.Add(75 * time.Hour))})
	require.Equal(t, 201, sh.code, sh.raw)
	ctl.down.Store(true)
	c := e.api("POST", "/v1/admin/shows/"+sh.body["id"].(string)+"/ticket-types", map[string]any{"code": "GA", "name": "Vé thường",
		"price": 100_000, "capacity": 100, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(70 * time.Hour))})
	require.Equal(t, 201, c.code, c.raw)
	require.Equal(t, "pending", c.body["details"].(map[string]any)["propagation"])
	tt := c.body["id"].(string)
	require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM commerce.ticket_type WHERE id = $1`, tt), "commerce has no row yet")
	ctl.down.Store(false)
	p := e.api("PATCH", "/v1/admin/ticket-types/"+tt, map[string]any{"capacity": 250})
	require.Equal(t, 200, p.code, p.raw)
	require.EqualValues(t, 250, e.scalar(`SELECT capacity FROM commerce.ticket_type WHERE id = $1`, tt))
	require.EqualValues(t, 250, p.body["capacity"])
}
