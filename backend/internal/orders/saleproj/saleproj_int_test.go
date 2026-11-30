//go:build int

package saleproj

import (
	"context"
	"log/slog"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/testkit"
)

var bg = context.Background()

type env struct {
	pool    *pgxpool.Pool // commerce's search_path (StartPG)
	catalog *pgxpool.Pool // catalog's (its code: the backfill)
	cmd     *Commands
	t       *testing.T
}

func startEnv(t *testing.T) *env {
	base := testkit.StartPG(t)
	pool, err := platform.NewPGPool(bg, base, 8, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	cpool, err := platform.NewPGPool(bg, testkit.CatalogURL(t, base), 4, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(cpool.Close)
	return &env{pool: pool, catalog: cpool, cmd: &Commands{Pool: pool, Log: slog.New(slog.DiscardHandler)}, t: t}
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	_, err := e.pool.Exec(bg, sql, args...)
	require.NoError(e.t, err)
}

func (e *env) scalar(sql string, args ...any) any {
	e.t.Helper()
	var v any
	require.NoError(e.t, e.pool.QueryRow(bg, sql, args...).Scan(&v))
	return v
}

// state is a snapshot of event ev at version v with the given shows (all SCHEDULED).
func state(ev string, v int64, status string, shows ...string) *eventsv1.EventState {
	st := &eventsv1.EventState{EventId: ev, Version: v, Status: status, Slug: "dem-nhac", Title: "Đêm nhạc",
		HoldTtlSeconds: 600, MaxPerCustomerPerShow: 10}
	for i, s := range shows {
		st.Shows = append(st.Shows, &eventsv1.ShowState{ShowId: s, Status: "SCHEDULED", VenueId: uuid.NewString(),
			StartsAt: timestamppb.New(time.Date(2027, 1, 1+i, 19, 0, 0, 0, time.UTC)), EndsAt: timestamppb.New(time.Date(2027, 1, 1+i, 22, 0, 0, 0, time.UTC)),
			VenueName: "Nhà hát", SeatmapViewBox: []int32{0, 0, 100, 50}})
	}
	return st
}

func TestApplyIdempotentAndVersionGuarded(t *testing.T) {
	e := startEnv(t)
	ev, sh := uuid.NewString(), uuid.NewString()

	v5 := state(ev, 5, "ON_SALE", sh)
	v5.Title = "Phiên bản 5"
	r, err := ApplyEventState(bg, e.pool, v5)
	require.NoError(t, err)
	require.Equal(t, ApplyResult{Version: 5}, r)
	require.EqualValues(t, "Phiên bản 5", e.scalar(`SELECT title FROM commerce.sale_event WHERE id = $1`, ev))
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM commerce.sale_show WHERE event_id = $1`, ev))
	require.EqualValues(t, "Nhà hát", e.scalar(`SELECT venue_name FROM commerce.sale_show WHERE id = $1`, sh))

	// v5 again: already applied
	r, err = ApplyEventState(bg, e.pool, v5)
	require.NoError(t, err)
	require.Equal(t, ApplyResult{Version: 5, AlreadyApplied: true}, r)

	// v4 after v5: older, ignored (the row stays v5, shows untouched)
	v4 := state(ev, 4, "PUBLISHED", sh)
	v4.Title = "Phiên bản 4"
	v4.Shows[0].VenueName = "Cũ"
	r, err = ApplyEventState(bg, e.pool, v4)
	require.NoError(t, err)
	require.Equal(t, ApplyResult{Version: 5, AlreadyApplied: true}, r)
	require.EqualValues(t, 5, e.scalar(`SELECT version FROM commerce.sale_event WHERE id = $1`, ev))
	require.EqualValues(t, "Phiên bản 5", e.scalar(`SELECT title FROM commerce.sale_event WHERE id = $1`, ev))
	require.EqualValues(t, "Nhà hát", e.scalar(`SELECT venue_name FROM commerce.sale_show WHERE id = $1`, sh))

	// v6: applied, a new show appears
	sh2 := uuid.NewString()
	r, err = ApplyEventState(bg, e.pool, state(ev, 6, "ON_SALE", sh, sh2))
	require.NoError(t, err)
	require.Equal(t, ApplyResult{Version: 6}, r)
	require.EqualValues(t, 2, e.scalar(`SELECT count(*) FROM commerce.sale_show WHERE event_id = $1`, ev))
	require.EqualValues(t, "[0, 0, 100, 50]", e.scalar(`SELECT seatmap_view_box::text FROM commerce.sale_show WHERE id = $1`, sh2))
}

// The sale state is commerce's: a snapshot never un-cancels or un-stops a row a command set, and never sets it.
func TestSnapshotNeverUncancelsOrUnstops(t *testing.T) {
	e := startEnv(t)
	ev, sh, sh2 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, err := ApplyEventState(bg, e.pool, state(ev, 1, "ON_SALE", sh, sh2))
	require.NoError(t, err)

	changed, err := e.cmd.StopSale(bg, ev)
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = e.cmd.CancelShow(bg, ev, sh, false)
	require.NoError(t, err)
	require.True(t, changed)

	// a later snapshot that still says "not stopped, show scheduled" (catalog lagging or replayed)
	_, err = ApplyEventState(bg, e.pool, state(ev, 2, "ON_SALE", sh, sh2))
	require.NoError(t, err)
	require.Equal(t, true, e.scalar(`SELECT sale_stopped FROM commerce.sale_event WHERE id = $1`, ev))
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status FROM commerce.sale_show WHERE id = $1`, sh))

	// a snapshot never cancels on its own either (an existing row)
	v3 := state(ev, 3, "CANCELLED", sh, sh2)
	v3.Shows[1].Status = "CANCELLED"
	v3.SaleStoppedAt = nil
	_, err = ApplyEventState(bg, e.pool, v3)
	require.NoError(t, err)
	require.Equal(t, false, e.scalar(`SELECT cancelled FROM commerce.sale_event WHERE id = $1`, ev))
	require.Equal(t, true, e.scalar(`SELECT sale_stopped FROM commerce.sale_event WHERE id = $1`, ev))
	require.EqualValues(t, "ON_SALE", e.scalar(`SELECT status FROM commerce.sale_event WHERE id = $1`, ev))
	require.EqualValues(t, "SCHEDULED", e.scalar(`SELECT status FROM commerce.sale_show WHERE id = $1`, sh2))

	// after the command, the event stays CANCELLED whatever the snapshots say
	changed, err = e.cmd.CancelEvent(bg, ev, nil)
	require.NoError(t, err)
	require.True(t, changed)
	_, err = ApplyEventState(bg, e.pool, state(ev, 4, "ON_SALE", sh, sh2))
	require.NoError(t, err)
	require.Equal(t, true, e.scalar(`SELECT cancelled FROM commerce.sale_event WHERE id = $1`, ev))
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status FROM commerce.sale_event WHERE id = $1`, ev))
	require.EqualValues(t, 4, e.scalar(`SELECT version FROM commerce.sale_event WHERE id = $1`, ev))

	// stop / resume of a cancelled event: refused (final)
	_, err = e.cmd.ResumeSale(bg, ev)
	require.ErrorIs(t, err, ErrEventCancelled)
}

// A command for an event the projection has not seen yet (the consumer lags) inserts the row with the sale
// state and version 0; the next snapshot fills the descriptive columns and keeps the sale state.
func TestCommandBeforeFirstSnapshot(t *testing.T) {
	e := startEnv(t)
	ev, sh := uuid.NewString(), uuid.NewString()
	changed, err := e.cmd.CancelShow(bg, ev, sh, true)
	require.NoError(t, err)
	require.True(t, changed)
	require.EqualValues(t, 0, e.scalar(`SELECT version FROM commerce.sale_event WHERE id = $1`, ev))
	require.Equal(t, true, e.scalar(`SELECT cancelled FROM commerce.sale_event WHERE id = $1`, ev))
	require.Nil(t, e.scalar(`SELECT title FROM commerce.sale_event WHERE id = $1`, ev))

	_, err = ApplyEventState(bg, e.pool, state(ev, 1, "ON_SALE", sh))
	require.NoError(t, err)
	require.EqualValues(t, "Đêm nhạc", e.scalar(`SELECT title FROM commerce.sale_event WHERE id = $1`, ev))
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status FROM commerce.sale_event WHERE id = $1`, ev))
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status FROM commerce.sale_show WHERE id = $1`, sh))
	require.EqualValues(t, "Nhà hát", e.scalar(`SELECT venue_name FROM commerce.sale_show WHERE id = $1`, sh))

	// a first snapshot of a never-commanded event takes its sale state (events stopped before this task)
	ev2 := uuid.NewString()
	st := state(ev2, 1, "SOLD_OUT", uuid.NewString())
	st.SaleStoppedAt = timestamppb.Now()
	_, err = ApplyEventState(bg, e.pool, st)
	require.NoError(t, err)
	require.Equal(t, true, e.scalar(`SELECT sale_stopped FROM commerce.sale_event WHERE id = $1`, ev2))
}

// sorted orders a snapshot's shows by id, as catalog.BuildEventState sends them.
func sorted(st *eventsv1.EventState) *eventsv1.EventState {
	sort.Slice(st.Shows, func(i, j int) bool { return st.Shows[i].GetShowId() < st.Shows[j].GetShowId() })
	return st
}

// A placeholder (a row a command inserted at version 0, status NULL) takes the snapshot's CANCELLED: the
// snapshot fills a NULL placeholder, never a value a command wrote (fix round 1 ruling). Without it a show
// cancelled before commerce saw it would stay NULL, and drift would report sale_state forever.
func TestSnapshotFillsPlaceholderSaleState(t *testing.T) {
	e := startEnv(t)
	// an event cancel names a show commerce has not seen (catalog cancelled it before this task): placeholder
	ev, sh, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, err := ApplyEventState(bg, e.pool, state(ev, 1, "ON_SALE", other))
	require.NoError(t, err)
	_, err = e.cmd.CancelEvent(bg, ev, []string{sh, other})
	require.NoError(t, err)
	require.Nil(t, e.scalar(`SELECT status FROM commerce.sale_show WHERE id = $1`, sh))
	st := sorted(state(ev, 2, "ON_SALE", sh, other))
	for _, x := range st.Shows {
		if x.GetShowId() == sh {
			x.Status = "CANCELLED"
		}
	}
	_, err = ApplyEventState(bg, e.pool, st)
	require.NoError(t, err)
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status FROM commerce.sale_show WHERE id = $1`, sh), "placeholder filled")
	require.EqualValues(t, "SCHEDULED", e.scalar(`SELECT status FROM commerce.sale_show WHERE id = $1`, other), "a real status is kept")

	// an event placeholder (CancelShow of one show of an event commerce has not seen) takes the event's CANCELLED
	ev2, a, b := uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, err = e.cmd.CancelShow(bg, ev2, a, false)
	require.NoError(t, err)
	require.Nil(t, e.scalar(`SELECT status FROM commerce.sale_event WHERE id = $1`, ev2))
	st2 := sorted(state(ev2, 1, "CANCELLED", a, b))
	_, err = ApplyEventState(bg, e.pool, st2)
	require.NoError(t, err)
	require.Equal(t, true, e.scalar(`SELECT cancelled FROM commerce.sale_event WHERE id = $1`, ev2))
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status FROM commerce.sale_event WHERE id = $1`, ev2))
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status FROM commerce.sale_show WHERE id = $1`, a), "the command's CANCELLED stays")
	// sticky: a later snapshot never un-cancels the filled row
	_, err = ApplyEventState(bg, e.pool, state(ev2, 2, "ON_SALE", a, b))
	require.NoError(t, err)
	require.Equal(t, true, e.scalar(`SELECT cancelled FROM commerce.sale_event WHERE id = $1`, ev2))

	// sale_stopped of a placeholder is a value a command wrote (StopSale / ResumeSale created the row): kept
	ev3, ev4 := uuid.NewString(), uuid.NewString()
	_, err = e.cmd.StopSale(bg, ev3)
	require.NoError(t, err)
	_, err = ApplyEventState(bg, e.pool, state(ev3, 1, "ON_SALE", uuid.NewString()))
	require.NoError(t, err)
	require.Equal(t, true, e.scalar(`SELECT sale_stopped FROM commerce.sale_event WHERE id = $1`, ev3))
	_, err = e.cmd.ResumeSale(bg, ev4)
	require.NoError(t, err)
	stopped := state(ev4, 1, "SOLD_OUT", uuid.NewString())
	stopped.SaleStoppedAt = timestamppb.Now()
	_, err = ApplyEventState(bg, e.pool, stopped)
	require.NoError(t, err)
	require.Equal(t, false, e.scalar(`SELECT sale_stopped FROM commerce.sale_event WHERE id = $1`, ev4))
}

// A repeat of a command is a no-op success, and the cancel job of a show is queued once.
func TestCancelEnqueuesJobOnce(t *testing.T) {
	e := startEnv(t)
	ev, a, b := uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, err := ApplyEventState(bg, e.pool, state(ev, 1, "ON_SALE", a, b))
	require.NoError(t, err)

	changed, err := e.cmd.CancelShow(bg, ev, a, false)
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = e.cmd.CancelShow(bg, ev, a, false)
	require.NoError(t, err)
	require.False(t, changed, "repeat: no-op")
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM commerce.job WHERE queue = $1 AND dedupe_key = 'cancel:'||$2::text`, QueueCancelShow, a))

	// the event's cancel queues every show once (the cancelled one is not queued again); a show catalog knows
	// that commerce has not seen yet is included
	c := uuid.NewString()
	changed, err = e.cmd.CancelEvent(bg, ev, []string{a, c})
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = e.cmd.CancelEvent(bg, ev, []string{a, c})
	require.NoError(t, err)
	require.False(t, changed)
	for _, s := range []string{a, b, c} {
		require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM commerce.job WHERE queue = $1 AND dedupe_key = 'cancel:'||$2::text`, QueueCancelShow, s), s)
	}
	require.EqualValues(t, 3, e.scalar(`SELECT count(*) FROM commerce.job WHERE queue = $1`, QueueCancelShow))
	require.EqualValues(t, ev, e.scalar(`SELECT event_id::text FROM commerce.sale_show WHERE id = $1`, c))

	// the stop / resume repeats are no-ops too
	ev2 := uuid.NewString()
	for _, want := range []bool{true, false} {
		changed, err = e.cmd.StopSale(bg, ev2)
		require.NoError(t, err)
		require.Equal(t, want, changed)
	}
	for _, want := range []bool{true, false} {
		changed, err = e.cmd.ResumeSale(bg, ev2)
		require.NoError(t, err)
		require.Equal(t, want, changed)
	}
}

// A hold transaction holds sale_event FOR SHARE: a cancel waits for it, and commits after it.
func TestApplyWaitsForHoldsInFlight(t *testing.T) {
	e := startEnv(t)
	ev, sh := uuid.NewString(), uuid.NewString()
	_, err := ApplyEventState(bg, e.pool, state(ev, 1, "ON_SALE", sh))
	require.NoError(t, err)

	hold, err := e.pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = hold.Rollback(bg) }()
	_, err = hold.Exec(bg, `SELECT 1 FROM commerce.sale_event WHERE id = $1 FOR SHARE`, ev)
	require.NoError(t, err)

	done := make(chan error, 1)
	go func() {
		_, err := e.cmd.CancelEvent(bg, ev, []string{sh})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("cancel did not wait for the hold: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	require.Equal(t, false, e.scalar(`SELECT cancelled FROM commerce.sale_event WHERE id = $1`, ev))
	// the snapshot apply waits the same way
	applied := make(chan error, 1)
	go func() {
		_, err := ApplyEventState(bg, e.pool, state(ev, 2, "ON_SALE", sh))
		applied <- err
	}()
	require.NoError(t, hold.Commit(bg))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("cancel still blocked after the hold committed")
	}
	select {
	case err := <-applied:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("apply still blocked after the hold committed")
	}
	require.Equal(t, true, e.scalar(`SELECT cancelled FROM commerce.sale_event WHERE id = $1`, ev))

	// a hold that outlasts lock_timeout: the command fails with the busy error (catalog answers 503)
	hold2, err := e.pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = hold2.Rollback(bg) }()
	_, err = hold2.Exec(bg, `SELECT 1 FROM commerce.sale_event WHERE id = $1 FOR SHARE`, ev)
	require.NoError(t, err)
	start := time.Now()
	_, err = e.cmd.StopSale(bg, ev)
	var pe *pgconn.PgError
	require.ErrorAs(t, err, &pe)
	require.Contains(t, []string{"55P03", "57014"}, pe.Code, "lock_timeout or statement_timeout (both 5 s): ADMIN_BUSY_RETRY")
	require.Less(t, time.Since(start), 7*time.Second)
}

// catalog rows for the drift test
func (e *env) catalogEvent(t *testing.T) (string, []string) {
	t.Helper()
	cat, venue, ev := uuid.NewString(), uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO category (id, name) VALUES ($1, 'Nhạc')`, cat)
	e.exec(`INSERT INTO venue (id, name, province_code) VALUES ($1, 'Nhà hát lớn', '01')`, venue)
	e.exec(`INSERT INTO event (id, slug, title, category_id, organizer_name, status, updated_at)
	  VALUES ($1, $3, 'Đêm nhạc', $2, 'dticket', 'ON_SALE', now() - interval '1 hour')`, ev, cat, "ev-"+ev[:8])
	var shows []string
	for i := 0; i < 2; i++ {
		sh := uuid.NewString()
		e.exec(`INSERT INTO show (id, event_id, venue_id, starts_at, ends_at, max_tickets_per_customer)
		  VALUES ($1, $2, $3, now() + interval '10 days', now() + interval '10 days 3 hours', $4)`, sh, ev, venue, []any{nil, 4}[i])
		shows = append(shows, sh)
	}
	return ev, shows
}

func TestDriftZeroAfterBackfill(t *testing.T) {
	e := startEnv(t)
	ev, shows := e.catalogEvent(t)
	ev2, _ := e.catalogEvent(t)
	e.exec(`UPDATE event SET status = 'SOLD_OUT', sale_stopped_at = now() WHERE id = $1`, ev2)

	d, err := Drift(bg, e.pool)
	require.NoError(t, err)
	require.Equal(t, 2, d[DriftMissing], "nothing projected yet")

	n, err := catalog.BackfillEventState(bg, e.catalog, 1, func(ctx context.Context, st *eventsv1.EventState) error {
		_, err := ApplyEventState(ctx, e.pool, st)
		return err
	}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.EqualValues(t, 2, e.scalar(`SELECT count(*) FROM catalog.outbox WHERE type = 'catalog.event.state'`))
	d, err = Drift(bg, e.pool)
	require.NoError(t, err)
	require.Equal(t, map[string]int{DriftMissing: 0, DriftVersion: 0, DriftDescriptive: 0, DriftSaleState: 0}, d)
	require.Equal(t, true, e.scalar(`SELECT sale_stopped FROM commerce.sale_event WHERE id = $1`, ev2))

	// a catalog change not applied (an old enough version gap) is version drift
	e.exec(`UPDATE event SET state_version = state_version + 1, title = 'Đổi tên', updated_at = now() - interval '1 minute' WHERE id = $1`, ev)
	d, err = Drift(bg, e.pool)
	require.NoError(t, err)
	require.Equal(t, 1, d[DriftVersion])
	// a sale state that disagrees (catalog stopped without the command)
	e.exec(`UPDATE event SET sale_stopped_at = now(), updated_at = now() - interval '1 minute' WHERE id = $1`, ev)
	e.exec(`UPDATE commerce.sale_show SET venue_name = 'khác' WHERE id = $1`, shows[1])
	e.exec(`UPDATE commerce.sale_event SET version = (SELECT state_version FROM event WHERE id = $1) WHERE id = $1`, ev)
	d, err = Drift(bg, e.pool)
	require.NoError(t, err)
	require.Equal(t, 0, d[DriftVersion])
	require.Equal(t, 1, d[DriftSaleState])
	require.Equal(t, 2, d[DriftDescriptive], "the event's title and a show's venue")
	// a change younger than the settle window is not drift yet
	e.exec(`UPDATE event SET updated_at = now() WHERE id = $1`, ev)
	d, err = Drift(bg, e.pool)
	require.NoError(t, err)
	require.Equal(t, map[string]int{DriftMissing: 0, DriftVersion: 0, DriftDescriptive: 0, DriftSaleState: 0}, d)
}

// The consumer: a record applies; a malformed one is permanent (the blocking group stops on it).
func TestProjectionHandle(t *testing.T) {
	e := startEnv(t)
	p := &Projection{Pool: e.pool, Log: slog.New(slog.DiscardHandler)}
	ev := uuid.NewString()
	b, err := protojson.Marshal(state(ev, 3, "ON_SALE", uuid.NewString()))
	require.NoError(t, err)
	rec := kafkax.Record{Key: ev, Value: b, Headers: map[string]string{kafkax.HeaderEventType: catalog.StateEventType}}
	require.NoError(t, p.Handle(bg, rec))
	require.NoError(t, p.Handle(bg, rec), "redelivery")
	require.EqualValues(t, 3, e.scalar(`SELECT version FROM commerce.sale_event WHERE id = $1`, ev))

	bad := rec
	bad.Key = uuid.NewString()
	require.ErrorIs(t, p.Handle(bg, bad), kafkax.ErrPermanent, "state of another key")
	bad = rec
	bad.Value = []byte(`{"eventId":`)
	require.ErrorIs(t, p.Handle(bg, bad), kafkax.ErrPermanent)
	other := rec
	other.Headers = map[string]string{kafkax.HeaderEventType: "something.else"}
	other.Value = []byte(`x`)
	require.NoError(t, p.Handle(bg, other), "other types are skipped")
}

// lockForSale runs catalog.SaleFromProjection.LockForSale in its own transaction (rolled back).
func (e *env) lockForSale(show string) (catalog.SaleState, error) {
	e.t.Helper()
	tx, err := e.pool.Begin(bg)
	require.NoError(e.t, err)
	defer func() { _ = tx.Rollback(bg) }()
	return catalog.SaleFromProjection.LockForSale(bg, tx, show)
}

// The hold path's lock on the projection (SALE_STATE_SOURCE=projection, Task 10): sale_event, then sale_show
// FOR SHARE; on sale only with the event ON_SALE / SOLD_OUT, the show SCHEDULED and the sale not stopped. A
// placeholder (a command's row before its first snapshot), a missing show and a cancel are not on sale; a
// stop is not Closed (holds made before still pay), a cancel is. A command waits for a hold in flight and
// every hold after it sees the change.
func TestProjectionLockForSale(t *testing.T) {
	e := startEnv(t)
	ev, sh, later := uuid.NewString(), uuid.NewString(), uuid.NewString()
	st := state(ev, 1, "ON_SALE", sh, later)
	st.Shows[1].StartsAt = timestamppb.New(time.Now().Add(-time.Minute))
	_, err := ApplyEventState(bg, e.pool, st)
	require.NoError(t, err)

	s, err := e.lockForSale(sh)
	require.NoError(t, err)
	require.Equal(t, catalog.SaleState{EventID: ev, EventStatus: "ON_SALE", ShowStatus: "SCHEDULED"}, s)
	s, err = e.lockForSale(later)
	require.NoError(t, err)
	require.True(t, s.Started, "starts_at has passed")

	_, err = e.lockForSale(uuid.NewString())
	require.ErrorIs(t, err, catalog.ErrSalesClosed, "unknown show")

	// placeholders: an event StopSale saw first, a show CancelEvent named first
	phEv, phShow := uuid.NewString(), uuid.NewString()
	e.exec(`INSERT INTO commerce.sale_event (id, version) VALUES ($1, 0)`, phEv)
	e.exec(`INSERT INTO commerce.sale_show (id, event_id) VALUES ($1, $2)`, phShow, phEv)
	s, err = e.lockForSale(phShow)
	require.ErrorIs(t, err, catalog.ErrSalesClosed, "a placeholder is not on sale")
	require.False(t, s.Closed())

	// a hold in flight holds sale_event FOR SHARE: StopSale waits for it; after it, holds are refused (STOPPED)
	hold, err := e.pool.Begin(bg)
	require.NoError(t, err)
	_, err = catalog.SaleFromProjection.LockForSale(bg, hold, sh)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { _, err := e.cmd.StopSale(bg, ev); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("StopSale did not wait for the hold in flight (err=%v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, hold.Commit(bg))
	require.NoError(t, <-done)
	s, err = e.lockForSale(sh)
	require.ErrorIs(t, err, catalog.ErrSalesClosed)
	require.True(t, s.Stopped)
	require.False(t, s.Closed(), "a stop is not a cancel: holds made before still pay")
	_, err = e.cmd.ResumeSale(bg, ev)
	require.NoError(t, err)
	_, err = e.lockForSale(sh)
	require.NoError(t, err)

	// a hold in flight holds sale_show FOR SHARE too: CancelShow waits for it; then Closed
	hold, err = e.pool.Begin(bg)
	require.NoError(t, err)
	_, err = catalog.SaleFromProjection.LockForSale(bg, hold, sh)
	require.NoError(t, err)
	go func() { _, err := e.cmd.CancelShow(bg, ev, sh, false); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("CancelShow did not wait for the hold in flight (err=%v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	require.NoError(t, hold.Commit(bg))
	require.NoError(t, <-done)
	s, err = e.lockForSale(sh)
	require.ErrorIs(t, err, catalog.ErrSalesClosed)
	require.True(t, s.Closed())
	s, err = e.lockForSale(later)
	require.NoError(t, err, "the other show is still on sale")

	// an event cancel closes every show, also one whose row still says SCHEDULED
	_, err = e.cmd.CancelEvent(bg, ev, nil)
	require.NoError(t, err)
	s, err = e.lockForSale(later)
	require.ErrorIs(t, err, catalog.ErrSalesClosed)
	require.True(t, s.Closed())
	require.Equal(t, "CANCELLED", s.EventStatus)
}

// Task 11: the snapshot carries the ticket type definitions (catalog.ticket_type). Commerce creates its
// inventory row of a ticket type on first sight (initial capacity, inventory buckets and their bucket rows)
// and afterwards copies only the definition columns: the capacity, the buckets and the counters are its own
// (InventoryAdminService). A zone moving between two ticket types in one snapshot is applied, and an older
// snapshot changes nothing.
func TestApplyTicketTypeDefinitions(t *testing.T) {
	e := startEnv(t)
	ev, shows := e.catalogEvent(t)
	def := func(id, show, code, name string, price int64, zone *string, capacity int64, buckets int32) {
		e.exec(`INSERT INTO catalog.ticket_type (id, show_id, seq_no, code, name, price, mode, zone_code, initial_capacity,
            inventory_buckets, sale_starts_at, sale_ends_at)
          VALUES ($1, $2, (SELECT coalesce(max(seq_no), 0) + 1 FROM catalog.ticket_type WHERE show_id = $2), $3, $4, $5, 'GA', $6, $7, $8,
                  now() - interval '1 hour', now() + interval '1 day')`, id, show, code, name, price, zone, capacity, buckets)
	}
	snapshot := func() *eventsv1.EventState {
		e.exec(`UPDATE event SET state_version = state_version + 1 WHERE id = $1`, ev)
		tx, err := e.pool.Begin(bg)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(bg) }()
		testkit.OnCatalogPath(t, tx)
		st, err := catalog.BuildEventState(bg, tx, ev)
		require.NoError(t, err)
		return st
	}
	zone := func(s string) *string { return &s }
	a, b := "01900000-0000-7000-8000-00000000aaa1", "01900000-0000-7000-8000-00000000aaa2" // a < b
	def(a, shows[0], "A", "Khu A", 100_000, nil, 40, 1)
	def(b, shows[0], "B", "Khu B", 200_000, zone("Z"), 100, 4)
	ttsOf := func(st *eventsv1.EventState) []*eventsv1.TicketTypeState {
		for _, sh := range st.GetShows() {
			if sh.GetShowId() == shows[0] {
				return sh.GetTicketTypes()
			}
		}
		return nil
	}
	v1 := snapshot()
	require.Len(t, ttsOf(v1), 2)
	_, err := ApplyEventState(bg, e.pool, v1)
	require.NoError(t, err)
	require.EqualValues(t, 40, e.scalar(`SELECT capacity FROM ticket_type WHERE id = $1`, a))
	require.EqualValues(t, 4, e.scalar(`SELECT inventory_buckets FROM ticket_type WHERE id = $1`, b))
	require.EqualValues(t, "25,25,25,25", e.scalar(`SELECT string_agg(capacity::text, ',' ORDER BY bucket_no) FROM ticket_type_bucket WHERE ticket_type_id = $1`, b))
	require.Equal(t, "Z", e.scalar(`SELECT zone_code FROM ticket_type WHERE id = $1`, b))

	// commerce's own columns move (capacity, a hold); catalog edits the definition and moves the zone to A
	e.exec(`UPDATE ticket_type SET capacity = 55, held_count = 3 WHERE id = $1`, a)
	e.exec(`UPDATE catalog.ticket_type SET zone_code = NULL WHERE id = $1`, b)
	e.exec(`UPDATE catalog.ticket_type SET name = 'Khu A mới', price = 120000, status = 'PAUSED', zone_code = 'Z',
        initial_capacity = 999 WHERE id = $1`, a)
	v2 := snapshot()
	_, err = ApplyEventState(bg, e.pool, v2)
	require.NoError(t, err, "the zone moves from b to a in one snapshot")
	require.Equal(t, "Khu A mới", e.scalar(`SELECT name FROM ticket_type WHERE id = $1`, a))
	require.EqualValues(t, 120000, e.scalar(`SELECT price FROM ticket_type WHERE id = $1`, a))
	require.Equal(t, "PAUSED", e.scalar(`SELECT status FROM ticket_type WHERE id = $1`, a))
	require.Equal(t, "Z", e.scalar(`SELECT zone_code FROM ticket_type WHERE id = $1`, a))
	require.Nil(t, e.scalar(`SELECT zone_code FROM ticket_type WHERE id = $1`, b))
	require.EqualValues(t, 55, e.scalar(`SELECT capacity FROM ticket_type WHERE id = $1`, a), "capacity is commerce's")
	require.EqualValues(t, 3, e.scalar(`SELECT held_count FROM ticket_type WHERE id = $1`, a))

	// an older snapshot (Kafka redelivery) changes nothing
	r, err := ApplyEventState(bg, e.pool, v1)
	require.NoError(t, err)
	require.True(t, r.AlreadyApplied)
	require.Equal(t, "PAUSED", e.scalar(`SELECT status FROM ticket_type WHERE id = $1`, a))

	// fix round 1: a row the snapshot no longer carries (the definition is gone, e.g. a row recreated between
	// commerce's delete and catalog's) is HIDDEN when nothing was held or sold from it, so it cannot be held
	// by its id; one with tickets is left as it is
	e.exec(`UPDATE ticket_type SET held_count = 0 WHERE id = $1`, a)
	e.exec(`UPDATE ticket_type_bucket SET held_count = 1 WHERE ticket_type_id = $1 AND bucket_no = 0`, b)
	e.exec(`DELETE FROM catalog.ticket_type WHERE id IN ($1, $2)`, a, b)
	_, err = ApplyEventState(bg, e.pool, snapshot())
	require.NoError(t, err)
	require.Equal(t, "HIDDEN", e.scalar(`SELECT status FROM ticket_type WHERE id = $1`, a), "orphan, never sold: hidden")
	require.Equal(t, "ACTIVE", e.scalar(`SELECT status FROM ticket_type WHERE id = $1`, b), "tickets held from it: untouched")

	// a malformed ticket type is refused before anything is written (the consumer blocks on it)
	def(uuid.NewString(), shows[0], "C", "Khu C", 1, nil, 1, 1)
	bad := snapshot()
	ttsOf(bad)[0].InitialCapacity = nil
	require.True(t, badTicketTypes(bad))
}
