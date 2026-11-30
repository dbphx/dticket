//go:build int

package guard

// The guard's int tests run against the default GUARD_QUEUE_SOURCE (projection) unless GUARD_TEST_QUEUE_SOURCE=
// wrpg (the rollback: the waiting room's tables). In projection mode the fixtures still write the waiting room's
// tables (seedLive, admit, UPDATE waiting_room_session …); their triggers put the events in waitingroom.outbox,
// and instantProjection applies the pending ones before every read, with the consumer's own decode and apply
// (WRProjection.Handle): the relay and commerce.wr-projection with zero lag. So every scenario exercises the
// real payloads, the version guard and the projection's SQL; the lag itself is TestProjectionLagBound's.

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/platform/kafkax"
)

func testQueueSource() string {
	if s := os.Getenv("GUARD_TEST_QUEUE_SOURCE"); s != "" {
		return s
	}
	return QueueSourceProjection
}

// dirOf is the env's QueueDirectory on pool (pool may be a dead one: its reads fail as PG down).
func (e *env) dirOf(pool *pgxpool.Pool) QueueDirectory { return e.dirWith(pool, e.rdb) }

// dirWith is dirOf whose projection reads the event queues' cfg through rdb (the guard's own client).
func (e *env) dirWith(pool *pgxpool.Pool, rdb redis.UniversalClient) QueueDirectory {
	d, err := NewQueueDirectory(pool, e.source, WithGateCfg(rdb, 300*time.Millisecond, nil))
	if err != nil {
		panic(err) // GUARD_TEST_QUEUE_SOURCE is neither projection nor wrpg
	}
	if e.source == QueueSourceWRPG {
		return d
	}
	return &instantProjection{QueueDirectory: d, owner: e.pool, mu: &e.projMu}
}

type instantProjection struct {
	QueueDirectory
	owner *pgxpool.Pool
	mu    *sync.Mutex
}

// projectPending applies waitingroom.outbox's unpublished rows in seq order through WRProjection.Handle and marks
// them published.
func projectPending(ctx context.Context, owner *pgxpool.Pool) error {
	h := &WRProjection{Pool: owner}
	rows, err := owner.Query(ctx, `SELECT id::text, key, type, payload::text FROM waitingroom.outbox
		WHERE published_at IS NULL ORDER BY seq`)
	if err != nil {
		return err
	}
	type rec struct{ id, key, typ, payload string }
	recs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (rec, error) {
		var x rec
		return x, r.Scan(&x.id, &x.key, &x.typ, &x.payload)
	})
	if err != nil {
		return err
	}
	for _, x := range recs {
		r := kafkax.Record{Key: x.key, Value: []byte(x.payload),
			Headers: map[string]string{kafkax.HeaderEventID: x.id, kafkax.HeaderEventType: x.typ}}
		if err := h.Handle(ctx, r); err != nil {
			return err
		}
		if _, err := owner.Exec(ctx, `UPDATE waitingroom.outbox SET published_at = now() WHERE id = $1`, x.id); err != nil {
			return err
		}
	}
	return nil
}

func (d *instantProjection) sync(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return projectPending(ctx, d.owner)
}

func (d *instantProjection) EventQueueSession(ctx context.Context, eventID string) (*EventQueueSession, error) {
	if err := d.sync(ctx); err != nil {
		return nil, err
	}
	return d.QueueDirectory.EventQueueSession(ctx, eventID)
}

func (d *instantProjection) LiveSession(ctx context.Context, qid string) (*LiveSession, error) {
	if err := d.sync(ctx); err != nil {
		return nil, err
	}
	return d.QueueDirectory.LiveSession(ctx, qid)
}

func (d *instantProjection) Revoked(ctx context.Context, sessionID string) (map[string]bool, map[string]bool, error) {
	if err := d.sync(ctx); err != nil {
		return nil, nil, err
	}
	return d.QueueDirectory.Revoked(ctx, sessionID)
}
