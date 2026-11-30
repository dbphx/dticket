//go:build int

package inventory

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/pgerr"
)

// seatGrid maps "section/row-number" (e.g. "A/A-3") to the show_seat id.
type seatGrid map[string]string

// seedSeats materialises, for s.ShowID, sections (code, priority) of rows × perRow seats, every seat
// available and of type s.SeatedID (rank as in 01 §2.3). Rows are labelled A, B, …; numbers start at 1.
func seedSeats(t *testing.T, pool *pgxpool.Pool, s seeded, rows, perRow int, sections ...string) seatGrid {
	t.Helper()
	ctx := context.Background()
	require.NotEmpty(t, s.SeatedID, "seedShow with Seated: true")
	grid := seatGrid{}
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	var venue string
	require.NoError(t, tx.QueryRow(ctx, `SELECT venue_id::text FROM show WHERE id = $1`, s.ShowID).Scan(&venue))
	var base int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM show_seat WHERE show_id = $1`, s.ShowID).Scan(&base))
	for pi, code := range sections {
		var sec string
		require.NoError(t, tx.QueryRow(ctx, `INSERT INTO venue_section (venue_id, code, name, priority, sort_order)
          VALUES ($1, $2, $2, $3, $3) RETURNING id::text`, venue, code, pi).Scan(&sec))
		center := float64(perRow-1) / 2
		for r := 0; r < rows; r++ {
			label := string(rune('A' + r))
			for p := 0; p < perRow; p++ {
				var seat, ss string
				require.NoError(t, tx.QueryRow(ctx, `INSERT INTO seat (venue_id, section_id, row_label, seat_number, row_order, pos_in_row)
                  VALUES ($1, $2, $3, $4, $5, $6) RETURNING id::text`, venue, sec, label, fmt.Sprint(p+1), r, p).Scan(&seat))
				d := float64(p) - center
				if d < 0 {
					d = -d
				}
				rank := pi*1_000_000 + r*1000 + int(d+0.5)*2
				require.NoError(t, tx.QueryRow(ctx, `INSERT INTO show_seat (show_id, seat_id, idx, section_id, row_label, seat_number,
                    row_order, pos_in_row, rank, ticket_type_id, status)
                  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'available') RETURNING id::text`,
					s.ShowID, seat, base, sec, label, fmt.Sprint(p+1), r, p, rank, s.SeatedID).Scan(&ss))
				base++
				grid[fmt.Sprintf("%s/%s-%d", code, label, p+1)] = ss
			}
		}
	}
	_, err = tx.Exec(ctx, `UPDATE show SET has_seating = true, seats_materialized_at = now() WHERE id = $1`, s.ShowID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(ctx))
	return grid
}

func (g seatGrid) ids(keys ...string) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		id, ok := g[k]
		if !ok {
			panic("no seat " + k)
		}
		out[i] = id
	}
	return out
}

func seatReq(s seeded, customer string, seatIDs ...string) HoldRequest {
	return HoldRequest{OrderID: newID(), ShowID: s.ShowID, CustomerID: customer, SeatIDs: seatIDs, TTL: 10 * time.Minute, Limit: 10}
}

type seatRow struct {
	Status      string
	HoldID      *string
	OrderID     *string
	BlockReason *string
	Version     int
}

func seatState(t *testing.T, pool *pgxpool.Pool, id string) seatRow {
	t.Helper()
	var r seatRow
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT status::text, hold_id::text, order_id::text, block_reason, version
      FROM show_seat WHERE id = $1`, id).Scan(&r.Status, &r.HoldID, &r.OrderID, &r.BlockReason, &r.Version))
	return r
}

func labels(h Hold) []string {
	out := []string{}
	for _, it := range h.Items {
		if it.SeatLabel != nil {
			out = append(out, *it.SeatLabel)
		}
	}
	return out
}

func TestCreateHoldSeats(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10, Seated: true})
	g := seedSeats(t, pool, s, 2, 10, "A")
	cust := newID()
	r := seatReq(s, cust, g.ids("A/A-4", "A/A-3")...)
	r.Items = []Item{{TicketTypeID: s.TTID, Qty: 1}}
	h, err := hold(ctx, pool, r)
	require.NoError(t, err)

	require.Len(t, h.Items, 3)
	require.Equal(t, []string{"A-3", "A-4"}, labels(h), "label format row-number, seats in row order")
	for _, it := range h.Items {
		if it.TicketTypeID == s.TTID {
			require.Nil(t, it.ShowSeatID)
			continue
		}
		require.Equal(t, s.SeatedID, it.TicketTypeID)
		require.NotNil(t, it.ShowSeatID)
		require.Equal(t, int64(900_000), it.UnitPrice)
	}
	for _, id := range g.ids("A/A-3", "A/A-4") {
		st := seatState(t, pool, id)
		require.Equal(t, "held", st.Status)
		require.Equal(t, h.ID, *st.HoldID)
		require.Equal(t, 1, st.Version)
	}
	require.Equal(t, "available", seatState(t, pool, g["A/A-5"]).Status)
	var lineQty int
	require.NoError(t, pool.QueryRow(ctx, `SELECT qty FROM hold_line WHERE hold_id = $1 AND ticket_type_id = $2`, h.ID, s.SeatedID).Scan(&lineQty))
	require.Equal(t, 2, lineQty)
	held, _ := quota(t, pool, s.ShowID, cust)
	require.Equal(t, 3, held)
	require.Equal(t, 1, ttCounters(t, pool, s.TTID).Held, "GA counted, SEATED not")
	var seatsInEvent int
	require.NoError(t, pool.QueryRow(ctx, `SELECT jsonb_array_length(payload->'seatIds') FROM outbox
      WHERE type = 'inventory.hold.created' AND payload->>'holdId' = $1`, h.ID).Scan(&seatsInEvent))
	require.Equal(t, 2, seatsInEvent)
	requireNoViolations(t, pool)
}

// Review focus 3: seats of another show, unknown or malformed ids → 422, nothing held.
func TestCreateHoldSeatsWrongShow(t *testing.T) {
	ctx, pool := setup(t)
	a := seedShow(t, pool, showOpts{Seated: true})
	ga := seedSeats(t, pool, a, 1, 5, "A")
	b := seedShow(t, pool, showOpts{Seated: true})
	gb := seedSeats(t, pool, b, 1, 5, "A")
	cust := newID()
	for name, ids := range map[string][]string{
		"other show": {ga["A/A-1"], gb["A/A-2"]},
		"unknown id": {ga["A/A-1"], newID()},
		"not a uuid": {"A-1"},
	} {
		t.Run(name, func(t *testing.T) {
			r := seatReq(a, cust, ids...)
			r.Items = []Item{{TicketTypeID: a.TTID, Qty: 1}}
			_, err := hold(ctx, pool, r)
			ie := requireCode(t, err, "INVALID_SEAT_SELECTION")
			require.Equal(t, 422, ie.Status)
		})
	}
	require.Equal(t, "available", seatState(t, pool, ga["A/A-1"]).Status)
	require.Equal(t, "available", seatState(t, pool, gb["A/A-2"]).Status)
	require.Zero(t, ttCounters(t, pool, a.TTID).Held)
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM hold WHERE customer_id = $1`, cust).Scan(&n))
	require.Zero(t, n)
	requireNoViolations(t, pool)
}

func TestCreateHoldSeatsDedupe(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Seated: true})
	g := seedSeats(t, pool, s, 1, 5, "A")
	cust := newID()
	h, err := hold(ctx, pool, seatReq(s, cust, g["A/A-2"], g["A/A-1"], g["A/A-2"]))
	require.NoError(t, err)
	require.Equal(t, []string{"A-1", "A-2"}, labels(h), "the same seat twice counts once")
	held, _ := quota(t, pool, s.ShowID, cust)
	require.Equal(t, 2, held)
	var total int
	require.NoError(t, pool.QueryRow(ctx, `SELECT total_qty FROM hold WHERE id = $1`, h.ID).Scan(&total))
	require.Equal(t, 2, total)
	requireNoViolations(t, pool)
}

// 01 §3.4 step 4a: a seat already held, blocked, or locked by a transaction in flight → 409 SEAT_UNAVAILABLE
// with details.unavailableSeatIds; every change of CreateHold (GA counter, quota, hold, other seats) is undone.
func TestCreateHoldSeatTaken(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10, Seated: true})
	g := seedSeats(t, pool, s, 1, 10, "A")
	_, err := hold(ctx, pool, seatReq(s, newID(), g["A/A-3"]))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE show_seat SET status = 'blocked', block_reason = 'ADMIN' WHERE id = $1`, g["A/A-9"])
	require.NoError(t, err)

	cust := newID()
	r := seatReq(s, cust, g.ids("A/A-2", "A/A-3", "A/A-4")...)
	r.Items = []Item{{TicketTypeID: s.TTID, Qty: 2}}
	_, err = hold(ctx, pool, r)
	ie := requireCode(t, err, "SEAT_UNAVAILABLE")
	require.Equal(t, 409, ie.Status)
	require.Equal(t, []string{g["A/A-3"]}, ie.Details["unavailableSeatIds"])

	r = seatReq(s, cust, g.ids("A/A-8", "A/A-9")...)
	_, err = hold(ctx, pool, r)
	ie = requireCode(t, err, "SEAT_UNAVAILABLE")
	require.Equal(t, []string{g["A/A-9"]}, ie.Details["unavailableSeatIds"], "blocked")

	// A seat locked by another transaction: SKIP LOCKED fails fast (no wait), the free seats taken by the
	// same statement are given back and the GA counter is restored, inside the caller's tx (savepoint).
	locker, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = locker.Rollback(ctx) }()
	_, err = locker.Exec(ctx, `SELECT 1 FROM show_seat WHERE id = $1 FOR UPDATE`, g["A/A-6"])
	require.NoError(t, err)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`)
	require.NoError(t, err)
	_, err = catalog.SaleFromCatalog.LockForSale(ctx, tx, s.ShowID)
	require.NoError(t, err)
	r = seatReq(s, cust, g.ids("A/A-7", "A/A-6", "A/A-5")...)
	r.Items = []Item{{TicketTypeID: s.TTID, Qty: 2}}
	start := time.Now()
	_, err = CreateHold(ctx, tx, r)
	require.Less(t, time.Since(start), time.Second, "no lock wait")
	ie = requireCode(t, err, "SEAT_UNAVAILABLE")
	require.Equal(t, []string{g["A/A-6"]}, ie.Details["unavailableSeatIds"])
	var held, seatsHeld, holds int
	require.NoError(t, tx.QueryRow(ctx, `SELECT held_count FROM ticket_type WHERE id = $1`, s.TTID).Scan(&held))
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM show_seat WHERE show_id = $1 AND status = 'held'`, s.ShowID).Scan(&seatsHeld))
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM hold WHERE customer_id = $1`, cust).Scan(&holds))
	require.Zero(t, held, "GA lines rolled back in the same tx")
	require.Equal(t, 1, seatsHeld, "only the first customer's seat")
	require.Zero(t, holds)
	require.NoError(t, tx.Rollback(ctx))
	require.NoError(t, locker.Rollback(ctx))

	require.Zero(t, ttCounters(t, pool, s.TTID).Held)
	for _, k := range []string{"A/A-2", "A/A-4", "A/A-5", "A/A-7"} {
		require.Equal(t, "available", seatState(t, pool, g[k]).Status, k)
	}
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM customer_show_quota WHERE customer_id = $1`, cust).Scan(&n))
	require.Zero(t, n)
	requireNoViolations(t, pool)
}

// heldKeys returns the seat keys a hold got, sorted.
func heldKeys(g seatGrid, h Hold) []string {
	rev := map[string]string{}
	for k, id := range g {
		rev[id] = k
	}
	out := []string{}
	for _, it := range h.Items {
		if it.ShowSeatID != nil {
			out = append(out, rev[*it.ShowSeatID])
		}
	}
	sort.Strings(out)
	return out
}

// 01 §3.7: best available = the lowest-rank contiguous run in one row; SEATS_NOT_AVAILABLE_TOGETHER when no
// run is long enough, SOLD_OUT when nothing is left.
func TestBestAvailableContiguous(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Seated: true})
	g := seedSeats(t, pool, s, 2, 10, "A", "B")
	ba := func(qty int) (Hold, error) {
		return hold(ctx, pool, HoldRequest{OrderID: newID(), ShowID: s.ShowID, CustomerID: newID(),
			Items: []Item{{TicketTypeID: s.SeatedID, Qty: qty}}, TTL: 10 * time.Minute, Limit: 10})
	}

	h, err := ba(3)
	require.NoError(t, err)
	got := heldKeys(g, h)
	require.Contains(t, [][]string{{"A/A-4", "A/A-5", "A/A-6"}, {"A/A-5", "A/A-6", "A/A-7"}}, got, "middle of the best row")
	require.Equal(t, 3, len(labels(h)))
	requireNoViolations(t, pool)

	// Row A keeps only seats 8-10 free (the best run left). Seat 9 is locked by a tx in flight: that attempt
	// fails in its savepoint and the next candidate that avoids seat 9 wins (row B of the better section).
	sectionA := g["A/A-1"]
	_, err = pool.Exec(ctx, `UPDATE show_seat SET status = 'blocked', block_reason = 'KILL'
      WHERE section_id = (SELECT section_id FROM show_seat WHERE id = $1) AND row_label = 'A' AND status = 'available'
        AND pos_in_row < 7`, sectionA)
	require.NoError(t, err)
	locker, err := pool.Begin(ctx)
	require.NoError(t, err)
	_, err = locker.Exec(ctx, `SELECT 1 FROM show_seat WHERE id = $1 FOR UPDATE`, g["A/A-9"])
	require.NoError(t, err)
	h, err = ba(3)
	require.NoError(t, err)
	require.NoError(t, locker.Rollback(ctx))
	got = heldKeys(g, h)
	require.Contains(t, [][]string{{"A/B-4", "A/B-5", "A/B-6"}, {"A/B-5", "A/B-6", "A/B-7"}}, got, "row B of the better section")
	requireNoViolations(t, pool)
	h, err = ba(3)
	require.NoError(t, err)
	require.Equal(t, []string{"A/A-10", "A/A-8", "A/A-9"}, heldKeys(g, h), "once unlocked, row A's last run is the best")

	// Only runs of 2 left in both sections → SEATS_NOT_AVAILABLE_TOGETHER {maxTogether: 2}.
	_, err = pool.Exec(ctx, `UPDATE show_seat SET status = 'blocked', block_reason = 'KILL'
      WHERE show_id = $1 AND status = 'available' AND pos_in_row % 3 = 2`, s.ShowID)
	require.NoError(t, err)
	_, err = ba(3)
	ie := requireCode(t, err, "SEATS_NOT_AVAILABLE_TOGETHER")
	require.Equal(t, 409, ie.Status)
	require.Equal(t, 2, ie.Details["maxTogether"])
	h, err = ba(2)
	require.NoError(t, err, "a pair still fits")
	require.Len(t, h.Items, 2)

	_, err = pool.Exec(ctx, `UPDATE show_seat SET status = 'blocked', block_reason = 'KILL' WHERE show_id = $1 AND status = 'available'`, s.ShowID)
	require.NoError(t, err)
	_, err = ba(1)
	requireCode(t, err, "SOLD_OUT")
	requireNoViolations(t, pool)
}

// seedSeatOrder inserts a PAID order with one order_item per held seat of h (the rows releaseSold reads).
func seedSeatOrder(t *testing.T, ctx context.Context, tx pgx.Tx, s seeded, orderID, customerID string, h Hold) {
	t.Helper()
	_, err := tx.Exec(ctx, `INSERT INTO identity.customer (id, email) VALUES ($1, $2) ON CONFLICT DO NOTHING`, customerID, customerID+"@x.vn")
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO orders (id, code, customer_id, event_id, show_id, status, subtotal_amount,
        total_amount, pricing_snapshot, paid_at) VALUES ($1::uuid, $1::text, $2, $3, $4, 'PAID', 0, 0, '{}', now())`,
		orderID, customerID, s.EventID, s.ShowID)
	require.NoError(t, err)
	for _, it := range h.Items {
		_, err = tx.Exec(ctx, `INSERT INTO order_item (order_id, ticket_type_id, show_seat_id, seat_label, unit_price)
          VALUES ($1, $2, $3, $4, $5)`, orderID, it.TicketTypeID, it.ShowSeatID, it.SeatLabel, it.UnitPrice)
		require.NoError(t, err)
	}
}

func TestSeatConvertRelease(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Seated: true})
	g := seedSeats(t, pool, s, 1, 10, "A")

	// hold → release: seats available again, version + 1 per change
	cust := newID()
	h, err := hold(ctx, pool, seatReq(s, cust, g.ids("A/A-1", "A/A-2")...))
	require.NoError(t, err)
	ok, err := inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ReleaseHold(ctx, tx, h.ID, "CUSTOMER_CANCEL") })
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, seatRow{Status: "available", Version: 2}, seatState(t, pool, g["A/A-1"]))
	held, _ := quota(t, pool, s.ShowID, cust)
	require.Zero(t, held)
	requireNoViolations(t, pool)

	// hold → convert: sold with order_id, hold_id cleared
	for _, restock := range []bool{true, false} {
		cust := newID()
		keys := []string{"A/A-3", "A/A-4"}
		if !restock {
			keys = []string{"A/A-5", "A/A-6"}
		}
		r := seatReq(s, cust, g.ids(keys...)...)
		h, err := hold(ctx, pool, r)
		require.NoError(t, err)
		ok, err := inTx(ctx, pool, func(tx pgx.Tx) (bool, error) {
			seedSeatOrder(t, ctx, tx, s, r.OrderID, cust, h)
			return ConvertHoldToSold(ctx, tx, h.ID, r.OrderID)
		})
		require.NoError(t, err)
		require.True(t, ok)
		st := seatState(t, pool, g[keys[0]])
		require.Equal(t, "sold", st.Status)
		require.Equal(t, r.OrderID, *st.OrderID)
		require.Nil(t, st.HoldID)
		require.Equal(t, 2, st.Version)
		_, sold := quota(t, pool, s.ShowID, cust)
		require.Equal(t, 2, sold)
		requireNoViolations(t, pool)

		// refund: restock → available; no restock → blocked/ADMIN; quota sold back to 0
		_, err = inTx(ctx, pool, func(tx pgx.Tx) (struct{}, error) {
			if err := ReleaseSold(ctx, tx, r.OrderID, restock); err != nil {
				return struct{}{}, err
			}
			_, err := tx.Exec(ctx, `UPDATE order_item SET status = 'REFUNDED' WHERE order_id = $1`, r.OrderID)
			return struct{}{}, err
		})
		require.NoError(t, err)
		st = seatState(t, pool, g[keys[0]])
		if restock {
			require.Equal(t, seatRow{Status: "available", Version: 3}, st)
		} else {
			admin := "ADMIN"
			require.Equal(t, seatRow{Status: "blocked", BlockReason: &admin, Version: 3}, st)
		}
		_, sold = quota(t, pool, s.ShowID, cust)
		require.Zero(t, sold)
		// a second call finds no live item: nothing changes, no error
		_, err = inTx(ctx, pool, func(tx pgx.Tx) (struct{}, error) { return struct{}{}, ReleaseSold(ctx, tx, r.OrderID, restock) })
		require.NoError(t, err)
		_, sold = quota(t, pool, s.ShowID, cust)
		require.Zero(t, sold)
		requireNoViolations(t, pool)
	}

	// late payment: hold expired and released, seats still free → Reacquire sells them
	cust = newID()
	r := seatReq(s, cust, g.ids("A/A-7", "A/A-8")...)
	h, err = hold(ctx, pool, r)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE hold SET expires_at = now() - interval '1 second' WHERE id = $1`, h.ID)
	require.NoError(t, err)
	ok, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ReleaseHold(ctx, tx, h.ID, "") })
	require.NoError(t, err)
	require.True(t, ok)
	items := []ReacquireItem{}
	for _, it := range h.Items {
		items = append(items, ReacquireItem{TicketTypeID: it.TicketTypeID, ShowSeatID: it.ShowSeatID})
	}
	ok, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) {
		seedSeatOrder(t, ctx, tx, s, r.OrderID, cust, h)
		return Reacquire(ctx, tx, s.ShowID, r.OrderID, cust, items)
	})
	require.NoError(t, err)
	require.True(t, ok)
	st := seatState(t, pool, g["A/A-7"])
	require.Equal(t, "sold", st.Status)
	require.Equal(t, r.OrderID, *st.OrderID)
	requireNoViolations(t, pool)

	// a late payment whose seat was taken meanwhile: false, nothing changed
	cust2 := newID()
	r2 := seatReq(s, cust2, g["A/A-9"])
	h2, err := hold(ctx, pool, r2)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE hold SET expires_at = now() - interval '1 second' WHERE id = $1`, h2.ID)
	require.NoError(t, err)
	_, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) { return ReleaseHold(ctx, tx, h2.ID, "") })
	require.NoError(t, err)
	_, err = hold(ctx, pool, seatReq(s, newID(), g["A/A-9"]))
	require.NoError(t, err)
	ok, err = inTx(ctx, pool, func(tx pgx.Tx) (bool, error) {
		return Reacquire(ctx, tx, s.ShowID, r2.OrderID, cust2, []ReacquireItem{{TicketTypeID: s.SeatedID, ShowSeatID: h2.Items[0].ShowSeatID}})
	})
	require.NoError(t, err)
	require.False(t, ok)
	requireNoViolations(t, pool)
}

// 01 §8.2 C2 in Go: 50 customers each ask for 4 random seats (unsorted) out of the same 20, at once, 20 rounds.
// Each seat ends in ≤ 1 hold, winners hold exactly their 4 seats, losers get SEAT_UNAVAILABLE, and no
// transaction ever sees a deadlock (40P01) — the calls run in plain transactions, without TxRetry, so a
// deadlock would surface.
func TestConcurrentOverlappingSeats(t *testing.T) {
	ctx, pool := setup(t)
	const rounds, buyers, seats, pick = 20, 50, 20, 4
	totalOK := 0
	for round := 0; round < rounds; round++ {
		s := seedShow(t, pool, showOpts{Seated: true})
		g := seedSeats(t, pool, s, 2, seats/2, "A")
		all := make([]string, 0, seats)
		for _, id := range g {
			all = append(all, id)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var mu sync.Mutex
		ok, lost, busy := 0, 0, 0
		var unexpected []error
		for i := 0; i < buyers; i++ {
			perm := rand.Perm(seats)[:pick]
			want := make([]string, pick)
			for j, p := range perm {
				want[j] = all[p]
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, err := plainHold(ctx, pool, seatReq(s, newID(), want...))
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					ok++
					return
				}
				if ie, isInv := AsError(err); isInv && ie.Code == "SEAT_UNAVAILABLE" && len(ie.Details["unavailableSeatIds"].([]string)) > 0 {
					lost++
					return
				}
				// lock contention (SKIP LOCKED found the seat locked, or lock / statement timeout): a legal
				// answer under this load (INVENTORY_BUSY), counted and logged, not a failure
				if errors.Is(err, ErrBusy) || pgerr.Code(err) == "55P03" || pgerr.Code(err) == "57014" {
					busy++
					return
				}
				unexpected = append(unexpected, err)
			}()
		}
		close(start)
		wg.Wait()
		for _, err := range unexpected {
			t.Logf("round %d: unexpected error (code %q): %v", round, pgerr.Code(err), err)
			require.NotEqual(t, "40P01", pgerr.Code(err), "deadlock")
		}
		require.Empty(t, unexpected)
		require.Equal(t, buyers, ok+lost+busy)
		if ok == 0 || busy > 0 {
			// a round may end with no winner: every overlapping buyer can lose to another's in-flight lock
			t.Logf("round %d: %d won, %d SEAT_UNAVAILABLE, %d busy", round, ok, lost, busy)
		}
		var heldSeats, holds, badHolds int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM show_seat WHERE show_id = $1 AND status = 'held'`, s.ShowID).Scan(&heldSeats))
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM hold WHERE show_id = $1 AND status = 'ACTIVE'`, s.ShowID).Scan(&holds))
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM hold h WHERE h.show_id = $1
          AND (SELECT count(*) FROM show_seat WHERE hold_id = h.id) <> 4`, s.ShowID).Scan(&badHolds))
		require.Equal(t, ok, holds)
		require.Equal(t, pick*ok, heldSeats, "each seat in at most one hold")
		require.Zero(t, badHolds)
		totalOK += ok
	}
	require.GreaterOrEqual(t, totalOK, 1, "no hold won in %d rounds", rounds)
	requireNoViolations(t, pool)
	t.Logf("%d rounds: %d holds won", rounds, totalOK)
}

// plainHold is hold() without TxRetry: one hot transaction, errors returned as they are.
func plainHold(ctx context.Context, pool *pgxpool.Pool, r HoldRequest) (Hold, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return Hold{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{`SET LOCAL lock_timeout = '2s'`, `SET LOCAL statement_timeout = '5s'`} {
		if _, err := tx.Exec(ctx, q); err != nil {
			return Hold{}, err
		}
	}
	if _, err := catalog.SaleFromCatalog.LockForSale(ctx, tx, r.ShowID); err != nil {
		return Hold{}, err
	}
	h, err := CreateHold(ctx, tx, r)
	if err != nil {
		return Hold{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		if errors.Is(err, context.Canceled) {
			return Hold{}, err
		}
		return Hold{}, err
	}
	return h, nil
}

// Best available under contention: 60 buyers ask for 2 seats each out of 20 at once. No error other than the
// two "no room" answers, no deadlock, every seat in at most one hold, every winner got a contiguous pair.
func TestConcurrentBestAvailable(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Seated: true})
	seedSeats(t, pool, s, 2, 10, "A")
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var won []Hold
	var unexpected []error
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			h, err := plainHold(ctx, pool, HoldRequest{OrderID: newID(), ShowID: s.ShowID, CustomerID: newID(),
				Items: []Item{{TicketTypeID: s.SeatedID, Qty: 2}}, TTL: 10 * time.Minute, Limit: 10})
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				won = append(won, h)
				return
			}
			if ie, ok := AsError(err); ok && (ie.Code == "SEATS_NOT_AVAILABLE_TOGETHER" || ie.Code == "SOLD_OUT") {
				return
			}
			unexpected = append(unexpected, err)
		}()
	}
	close(start)
	wg.Wait()
	require.Empty(t, unexpected)
	require.NotEmpty(t, won)
	require.LessOrEqual(t, len(won), 10)
	for _, h := range won {
		var rows, span int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(DISTINCT row_label), max(pos_in_row) - min(pos_in_row)
          FROM show_seat WHERE hold_id = $1`, h.ID).Scan(&rows, &span))
		require.Equal(t, 1, rows)
		require.Equal(t, 1, span, "adjacent")
	}
	var held int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM show_seat WHERE show_id = $1 AND status = 'held'`, s.ShowID).Scan(&held))
	require.Equal(t, 2*len(won), held)
	requireNoViolations(t, pool)
	t.Logf("%d of 60 got a pair", len(won))
}

// seedRow materialises one section "A" with one row "A" whose seats (numbers 1..n) sit at the given
// pos_in_row values: a jump ≥ 2 is an aisle.
func seedRow(t *testing.T, pool *pgxpool.Pool, s seeded, positions ...int) seatGrid {
	t.Helper()
	ctx := context.Background()
	grid := seatGrid{}
	var venue, sec string
	require.NoError(t, pool.QueryRow(ctx, `SELECT venue_id::text FROM show WHERE id = $1`, s.ShowID).Scan(&venue))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO venue_section (venue_id, code, name, priority) VALUES ($1, 'A', 'A', 0)
      RETURNING id::text`, venue).Scan(&sec))
	center := float64(positions[0]+positions[len(positions)-1]) / 2
	for i, p := range positions {
		var seat, ss string
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO seat (venue_id, section_id, row_label, seat_number, row_order, pos_in_row)
          VALUES ($1, $2, 'A', $3, 0, $4) RETURNING id::text`, venue, sec, fmt.Sprint(i+1), p).Scan(&seat))
		d := float64(p) - center
		if d < 0 {
			d = -d
		}
		require.NoError(t, pool.QueryRow(ctx, `INSERT INTO show_seat (show_id, seat_id, idx, section_id, row_label, seat_number,
            row_order, pos_in_row, rank, ticket_type_id, status)
          VALUES ($1, $2, $3, $4, 'A', $5, 0, $6, $7, $8, 'available') RETURNING id::text`,
			s.ShowID, seat, i, sec, fmt.Sprint(i+1), p, int(d+0.5)*2, s.SeatedID).Scan(&ss))
		grid[fmt.Sprintf("A/A-%d", i+1)] = ss
	}
	return grid
}

// T12 (01 §3.7): a run never crosses an aisle. Row A: seats 1-4 at pos 0-3, aisle, seats 5-8 at pos 5-8.
func TestBestAvailableAisle(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Seated: true})
	g := seedRow(t, pool, s, 0, 1, 2, 3, 5, 6, 7, 8)
	ba := func(qty int) (Hold, error) {
		return hold(ctx, pool, HoldRequest{OrderID: newID(), ShowID: s.ShowID, CustomerID: newID(),
			Items: []Item{{TicketTypeID: s.SeatedID, Qty: qty}}, TTL: 10 * time.Minute, Limit: 10})
	}
	_, err := pool.Exec(ctx, `UPDATE show_seat SET status = 'blocked', block_reason = 'KILL' WHERE id = ANY($1::uuid[])`, g.ids("A/A-1", "A/A-8"))
	require.NoError(t, err)
	// free: 2,3,4 | aisle | 5,6,7 — six seats in a row, but no four together
	_, err = ba(4)
	ie := requireCode(t, err, "SEATS_NOT_AVAILABLE_TOGETHER")
	require.Equal(t, 3, ie.Details["maxTogether"])

	_, err = pool.Exec(ctx, `UPDATE show_seat SET status = 'available', block_reason = NULL WHERE id = $1`, g["A/A-8"])
	require.NoError(t, err)
	h, err := ba(4)
	require.NoError(t, err)
	require.Equal(t, []string{"A/A-5", "A/A-6", "A/A-7", "A/A-8"}, heldKeys(g, h), "the same-side run")
	requireNoViolations(t, pool)
}

// M8: when the only seats left are locked by another transaction (a buyer mid-hold, who may still roll
// back), best available answers SEATS_NOT_AVAILABLE_TOGETHER, not SOLD_OUT.
func TestBestAvailableLockedIsNotSoldOut(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Seated: true})
	g := seedRow(t, pool, s, 0, 1)
	locker, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = locker.Rollback(ctx) }()
	_, err = locker.Exec(ctx, `SELECT 1 FROM show_seat WHERE id = ANY($1::uuid[]) FOR UPDATE`, g.ids("A/A-1", "A/A-2"))
	require.NoError(t, err)
	_, err = hold(ctx, pool, HoldRequest{OrderID: newID(), ShowID: s.ShowID, CustomerID: newID(),
		Items: []Item{{TicketTypeID: s.SeatedID, Qty: 1}}, TTL: 10 * time.Minute, Limit: 10})
	ie := requireCode(t, err, "SEATS_NOT_AVAILABLE_TOGETHER")
	require.Equal(t, 0, ie.Details["maxTogether"])
	require.NoError(t, locker.Rollback(ctx))
	_, err = hold(ctx, pool, HoldRequest{OrderID: newID(), ShowID: s.ShowID, CustomerID: newID(),
		Items: []Item{{TicketTypeID: s.SeatedID, Qty: 1}}, TTL: 10 * time.Minute, Limit: 10})
	require.NoError(t, err, "unlocked again")
}

// M1: a GA-only hold opens no savepoint (one fewer round trip each way on the hot path); a seat request does.
func TestCreateHoldSavepointOnlyForSeats(t *testing.T) {
	ctx, pool := setup(t)
	s := seedShow(t, pool, showOpts{Capacity: 10, Seated: true})
	g := seedRow(t, pool, s, 0, 1)
	// a failing GA-only hold leaves its quota row in the tx (the caller rolls back): no savepoint undid it
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	cust := newID()
	r := holdReq(s, cust, 10, 20)
	_, err = pool.Exec(ctx, `UPDATE ticket_type SET capacity = 5 WHERE id = $1`, s.TTID)
	require.NoError(t, err)
	_, err = CreateHold(ctx, tx, r)
	requireCode(t, err, "INSUFFICIENT_QUANTITY")
	var held int
	require.NoError(t, tx.QueryRow(ctx, `SELECT held_qty FROM customer_show_quota WHERE customer_id = $1`, cust).Scan(&held))
	require.Equal(t, 10, held, "GA-only: no savepoint, the caller's rollback undoes it")
	require.NoError(t, tx.Rollback(ctx))

	// with a seat, the same failure leaves nothing behind in the tx
	tx, err = pool.Begin(ctx)
	require.NoError(t, err)
	cust = newID()
	r = holdReq(s, cust, 9, 20)
	r.SeatIDs = []string{g["A/A-1"]}
	_, err = CreateHold(ctx, tx, r)
	requireCode(t, err, "INSUFFICIENT_QUANTITY")
	var n int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM customer_show_quota WHERE customer_id = $1`, cust).Scan(&n))
	require.Zero(t, n, "rolled back to the savepoint")
	require.NoError(t, tx.Rollback(ctx))
}
