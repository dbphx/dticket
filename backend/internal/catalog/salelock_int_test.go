//go:build int

package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Round 5 / C1 hook: the hold (and payment) transaction takes the event and show rows FOR SHARE first, the
// rows an admin cancel locks FOR UPDATE, so a cancel waits for holds in flight, and a hold after a cancel
// sees it. orders is still a stub: this is the function the hold path will call (spec 07 §5).
func TestLockForSaleSerialisesWithAdminCancel(t *testing.T) {
	_, pool := setup(t)
	ctx := context.Background()
	var showID, eventID string
	require.NoError(t, pool.QueryRow(ctx, `SELECT s.id::text, e.id::text FROM show s JOIN event e ON e.id = s.event_id
      WHERE e.slug = 'dem-nhac-mua-ha' LIMIT 1`).Scan(&showID, &eventID))

	hold, err := pool.Begin(ctx)
	require.NoError(t, err)
	st, err := SaleFromCatalog.LockForSale(ctx, hold, showID)
	require.NoError(t, err)
	require.Equal(t, "ON_SALE", st.EventStatus)
	require.Equal(t, "SCHEDULED", st.ShowStatus)

	cancelled := make(chan error, 1)
	go func() { // the admin cancel path: event FOR UPDATE, then the change
		tx, err := pool.Begin(ctx)
		if err != nil {
			cancelled <- err
			return
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT 1 FROM event WHERE id = $1 FOR UPDATE`, eventID); err != nil {
			cancelled <- err
			return
		}
		if _, err := tx.Exec(ctx, `UPDATE event SET status = 'CANCELLED' WHERE id = $1`, eventID); err != nil {
			cancelled <- err
			return
		}
		cancelled <- tx.Commit(ctx)
	}()
	select {
	case err := <-cancelled:
		t.Fatalf("the cancel did not wait for the hold in flight (err=%v)", err)
	case <-time.After(400 * time.Millisecond):
	}
	require.NoError(t, hold.Commit(ctx)) // the hold commits first...
	require.NoError(t, <-cancelled)      // ...then the cancel

	late, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = late.Rollback(ctx) }()
	_, err = SaleFromCatalog.LockForSale(ctx, late, showID)
	require.True(t, errors.Is(err, ErrSalesClosed), "a hold after the cancel is refused, got %v", err)
}

// A stopped sale (event.sale_stopped_at, "Hết vé") refuses new holds with Stopped set, and is not Closed():
// payments of holds already made still go through.
func TestLockForSaleStopped(t *testing.T) {
	h, pool := setup(t)
	ctx := context.Background()
	var showID, eventID string
	require.NoError(t, pool.QueryRow(ctx, `SELECT s.id::text, e.id::text FROM show s JOIN event e ON e.id = s.event_id
      WHERE e.slug = 'dem-nhac-mua-ha' LIMIT 1`).Scan(&showID, &eventID))
	_, err := pool.Exec(ctx, `UPDATE event SET status = 'SOLD_OUT', sale_stopped_at = now() WHERE id = $1`, eventID)
	require.NoError(t, err)

	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	st, err := SaleFromCatalog.LockForSale(ctx, tx, showID)
	require.True(t, errors.Is(err, ErrSalesClosed), "got %v", err)
	require.True(t, st.Stopped)
	require.False(t, st.Closed(), "a stop does not cancel: existing holds still pay")

	// the public detail shows the event sold out, nothing on sale
	rec := get(h, "/v1/events/dem-nhac-mua-ha")
	require.Equal(t, 200, rec.Code)
	var d map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &d))
	require.Equal(t, "SOLD_OUT", d["status"])
	for _, s := range d["shows"].([]any) {
		for _, tt := range s.(map[string]any)["ticketTypes"].([]any) {
			require.Equal(t, false, tt.(map[string]any)["onSale"])
		}
	}
	// the on_sale listing leaves it out
	var b listBody
	require.NoError(t, json.Unmarshal(get(h, "/v1/events?status=on_sale").Body.Bytes(), &b))
	for _, it := range b.Items {
		require.NotEqual(t, "dem-nhac-mua-ha", it["slug"])
	}
}
