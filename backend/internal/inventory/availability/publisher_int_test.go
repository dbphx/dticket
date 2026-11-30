//go:build int

package availability

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/testkit"
)

var bg = context.Background()

// recorder is a Producer that keeps what it was given (fail: the next call fails, as Kafka down).
type recorder struct {
	mu   sync.Mutex
	msgs []kafkax.Message
	fail bool
}

func (r *recorder) PublishSync(_ context.Context, msgs []kafkax.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail {
		r.fail = false
		return errors.New("broker down")
	}
	r.msgs = append(r.msgs, msgs...)
	return nil
}

func (r *recorder) of(t *testing.T, show string) []*eventsv1.Availability {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*eventsv1.Availability
	for _, m := range r.msgs {
		if m.Key != show {
			continue
		}
		require.Equal(t, Topic, m.Topic)
		require.Equal(t, EventType, m.Headers[kafkax.HeaderEventType])
		require.Equal(t, "dticket.events.v1.Availability", m.Headers[kafkax.HeaderSchema])
		a := &eventsv1.Availability{}
		require.NoError(t, protojson.Unmarshal(m.Value, a))
		out = append(out, a)
	}
	return out
}

// seed creates, by SQL, an ON_SALE event with one show and a GA ticket type (capacity, buckets), with its
// definition, and projects it to commerce (sale rows, inventory row) as catalog's push does.
func seed(t *testing.T, pool *pgxpool.Pool, slug string, capacity, buckets int) (eventID, showID, ttID string) {
	t.Helper()
	eventID, showID, ttID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	cat, venue := uuid.NewString(), uuid.NewString()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO category (id, name) VALUES ($1, 'Âm nhạc')`, []any{cat}},
		{`INSERT INTO venue (id, name, province_code) VALUES ($1, 'Nhà thi đấu', '79')`, []any{venue}},
		{`INSERT INTO event (id, slug, title, category_id, organizer_name, status, is_listed) VALUES ($1, $2, 'Sự kiện', $3, 'BTC', 'ON_SALE', true)`,
			[]any{eventID, slug, cat}},
		{`INSERT INTO show (id, event_id, venue_id, starts_at, ends_at) VALUES ($1, $2, $3, now() + interval '30 days', now() + interval '30 days 3 hours')`,
			[]any{showID, eventID, venue}},
		{`INSERT INTO catalog.ticket_type (id, show_id, seq_no, code, name, price, mode, initial_capacity, inventory_buckets,
            max_per_order, sale_starts_at, sale_ends_at)
          VALUES ($1, $2, 1, 'GA', 'Vé thường', 100000, 'GA', $3, $4, 10, now() - interval '1 hour', now() + interval '1 day')`,
			[]any{ttID, showID, capacity, buckets}},
	} {
		_, err := pool.Exec(bg, q.sql, q.args...)
		require.NoError(t, err)
	}
	tx, err := pool.Begin(bg)
	require.NoError(t, err)
	testkit.OnCatalogPath(t, tx)
	st, err := catalog.BuildEventState(bg, tx, eventID)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback(bg))
	_, err = saleproj.ApplyEventState(bg, pool, st)
	require.NoError(t, err)
	return eventID, showID, ttID
}

func hold(t *testing.T, pool *pgxpool.Pool, show, tt string, qty int) {
	t.Helper()
	_, err := pgerr.TxRetry(bg, pool, true, func(tx pgx.Tx) (inventory.Hold, error) {
		if _, err := catalog.SaleFromProjection.LockForSale(bg, tx, show); err != nil {
			return inventory.Hold{}, err
		}
		return inventory.CreateHold(bg, tx, inventory.HoldRequest{OrderID: uuid.NewString(), ShowID: show, CustomerID: uuid.NewString(),
			Items: []inventory.Item{{TicketTypeID: tt, Qty: qty}}, TTL: 10 * time.Minute, Limit: 10})
	})
	require.NoError(t, err)
}

func available(a *eventsv1.Availability, tt string) int64 {
	for _, x := range a.GetTicketTypes() {
		if x.GetTicketTypeId() == tt {
			return x.GetAvailable()
		}
	}
	return -1
}

// One run publishes one snapshot per changed show: every change since the last run (several holds, on the
// ticket type and on its buckets) coalesces into it, a show that did not change gets nothing new once the
// look-back window has passed, and as_of grows from run to run for each show. A run whose publish fails
// publishes the same shows again on the next run.
func TestPublisherCoalescesAndOrders(t *testing.T) {
	pool, err := platform.NewPGPool(bg, testkit.StartPG(t), 8, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, plain, plainTT := seed(t, pool, "mot-ve", 100, 1)
	_, bucketed, bucketedTT := seed(t, pool, "nhieu-ngan", 100, 4)
	rec := &recorder{}
	p := &Publisher{Pool: pool, Producer: rec, Log: slog.New(slog.DiscardHandler)}

	require.NoError(t, p.Run(bg)) // the first run of a process: every show
	require.Len(t, rec.of(t, plain), 1)
	require.Len(t, rec.of(t, bucketed), 1)
	require.EqualValues(t, 100, available(rec.of(t, plain)[0], plainTT))
	require.EqualValues(t, 100, available(rec.of(t, bucketed)[0], bucketedTT))

	for i := 0; i < 3; i++ { // three changes before the next run
		hold(t, pool, plain, plainTT, 2)
		hold(t, pool, bucketed, bucketedTT, 1)
	}
	require.NoError(t, p.Run(bg))
	got := rec.of(t, plain)
	require.Len(t, got, 2, "the three holds coalesce into one snapshot")
	require.EqualValues(t, 94, available(got[1], plainTT))
	gotB := rec.of(t, bucketed)
	require.Len(t, gotB, 2, "bucket changes find the show too (ticket_type_bucket.updated_at)")
	require.EqualValues(t, 97, available(gotB[1], bucketedTT))
	require.Equal(t, got[1].GetEventId(), got[0].GetEventId())

	// Kafka down for one run: nothing recorded, the next run publishes the change
	hold(t, pool, plain, plainTT, 1)
	rec.fail = true
	require.NoError(t, p.Run(bg), "a publish failure is logged, not returned")
	require.Len(t, rec.of(t, plain), 2)
	require.NoError(t, p.Run(bg))
	got = rec.of(t, plain)
	require.Len(t, got, 3)
	require.EqualValues(t, 93, available(got[2], plainTT), "the mark did not move past the failed run")

	// past the look-back window an unchanged show gets nothing more; a changed one does (within the window a
	// show is published again every run: harmless, a consumer keeps the newest)
	_, err = pool.Exec(bg, `UPDATE ticket_type SET updated_at = now() - interval '1 hour'`)
	require.NoError(t, err)
	_, err = pool.Exec(bg, `UPDATE ticket_type_bucket SET updated_at = now() - interval '1 hour'`)
	require.NoError(t, err)
	var dbNow time.Time // the database's clock (the container's may differ from the test's)
	require.NoError(t, pool.QueryRow(bg, `SELECT clock_timestamp()`).Scan(&dbNow))
	p.mark = dbNow.Add(Overlap) // the look-back starts now
	nPlain, nBucketed := len(rec.of(t, plain)), len(rec.of(t, bucketed))
	hold(t, pool, bucketed, bucketedTT, 1)
	require.NoError(t, p.Run(bg))
	require.Len(t, rec.of(t, plain), nPlain, "unchanged")
	gotB = rec.of(t, bucketed)
	require.Len(t, gotB, nBucketed+1)
	require.EqualValues(t, 96, available(gotB[nBucketed], bucketedTT))

	for _, s := range [][]*eventsv1.Availability{rec.of(t, plain), rec.of(t, bucketed)} {
		for i := 1; i < len(s); i++ {
			require.Greater(t, s[i].GetAsOf(), s[i-1].GetAsOf(), "as_of grows per show")
		}
	}
}

// End to end on Kafka: a hold shows in the public catalog's "available" (AVAILABILITY_SOURCE=projection)
// within 2 s: the publisher (every Period) → dticket.commerce.availability.v1 → the catalog.availability
// consumer → catalog.availability_proj → the event detail. An older snapshot never replaces a newer one.
func TestCatalogAvailabilityWithin2s(t *testing.T) {
	var url, brokers string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); url = testkit.StartPG(t) }()
	go func() { defer wg.Done(); brokers = testkit.StartKafka(t) }()
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers))
	require.NoError(t, err)
	require.NoError(t, kafkax.EnsureTopics(bg, kadm.NewClient(cl), "development"))
	cl.Close()
	pool, err := platform.NewPGPool(bg, url, 8, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, show, tt := seed(t, pool, "dem-nhac", 50, 1)
	log := slog.New(slog.DiscardHandler)

	producer, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: []string{brokers}, Log: log})
	require.NoError(t, err)
	t.Cleanup(producer.Close)
	ctx, cancel := context.WithCancel(bg)
	t.Cleanup(cancel)
	p := &Publisher{Pool: pool, Producer: producer, Log: log}
	go func() {
		tk := time.NewTicker(Period)
		defer tk.Stop()
		for ctx.Err() == nil {
			_ = p.Run(ctx)
			select {
			case <-ctx.Done():
			case <-tk.C:
			}
		}
	}()
	c, err := kafkax.NewConsumer((&catalog.AvailabilityProjection{Pool: pool, Log: log}).Config([]string{brokers}))
	require.NoError(t, err)
	done := make(chan struct{})
	go func() { _ = c.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	cpool, err := platform.NewPGPool(bg, testkit.CatalogURL(t, url), 2, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(cpool.Close)
	repo := catalog.NewRepo(cpool) // AVAILABILITY_SOURCE=projection (the zero value), on catalog's search_path
	avail := func() *int {
		d, err := repo.Get(bg, "dem-nhac")
		require.NoError(t, err)
		require.Len(t, d.Shows, 1)
		return d.Shows[0].TicketTypes[0].Available
	}
	require.Eventually(t, func() bool { a := avail(); return a != nil && *a == 50 }, 20*time.Second, 100*time.Millisecond,
		"the first snapshot (consumer group join included)")

	hold(t, pool, show, tt, 3)
	t0 := time.Now()
	require.Eventually(t, func() bool { a := avail(); return a != nil && *a == 47 }, 2*time.Second, 50*time.Millisecond)
	t.Logf("a hold reached the catalog in %s", time.Since(t0))

	// the as_of guard: an older snapshot changes nothing
	var asOf int64
	require.NoError(t, pool.QueryRow(bg, `SELECT as_of FROM catalog.availability_proj WHERE show_id = $1`, show).Scan(&asOf))
	ev := ""
	require.NoError(t, pool.QueryRow(bg, `SELECT event_id::text FROM commerce.sale_show WHERE id = $1`, show).Scan(&ev))
	applied, err := catalog.ApplyAvailability(bg, pool, &eventsv1.Availability{ShowId: show, EventId: ev, AsOf: asOf - 1,
		TicketTypes: []*eventsv1.TicketTypeAvailability{{TicketTypeId: tt, Capacity: 50, Available: 50}}})
	require.NoError(t, err)
	require.False(t, applied)
	require.EqualValues(t, 47, *avail())

	// AVAILABILITY_SOURCE=tables reads commerce's counters directly (the rollback): the same number
	d, err := catalog.NewRepo(cpool).WithAvailability(catalog.AvailabilityFromTables).Get(bg, "dem-nhac")
	require.NoError(t, err)
	require.EqualValues(t, 47, *d.Shows[0].TicketTypes[0].Available)
}
