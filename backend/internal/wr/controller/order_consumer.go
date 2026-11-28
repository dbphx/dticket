package controller

// Spec 06 §7.6: `order.paid` frees the buyer's checkout slot, so `active` keeps matching the number of
// people who may still create orders. Runs once per process, inside the `main` controller role and only
// while that role leads; one cursor serves every queue (each admission is released in its session's queue).

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// OrderConsumerName is ORDER_CONSUMER (waiting_room_outbox_cursor.consumer).
const OrderConsumerName = "waiting-room"

const (
	orderPollInterval = 500 * time.Millisecond
	orderBatch        = 500
)

type orderRepo interface {
	OutboxCursor(ctx context.Context, consumer string) (*pg.OutboxCursor, error)
	MarkReleasedAndAdvance(ctx context.Context, jtis []string, consumer string, cursor *pg.OutboxCursor) error
}

type OrderConsumerDeps struct {
	// Stores: the Store of each queue; a release goes to the queue of the admission's session.
	Stores *store.Registry
	Repo   orderRepo
	Source adapters.OrderEventSource
	// IsLeader: polls only while this says true (the main role's Controller.IsLeader).
	IsLeader func() bool
	Logger   *slog.Logger
	// PollInterval 0 = 500 ms.
	PollInterval time.Duration
}

// OrderConsumer: each batch is the live admissions that `order.paid` rows paid for (PgOutboxSource: new
// rows + a 30 s overlap re-read for late commits) → ZREM their jti from `active` (non-leader Lua, only
// while e:{cid}.jti is that jti); then ONE PG transaction marks them released and advances the cursor.
// A failure before the commit replays the batch; both halves are idempotent, so each event takes effect once.
type OrderConsumer struct {
	d   OrderConsumerDeps
	log *slog.Logger

	mu       sync.Mutex
	stopLoop context.CancelFunc
	hardStop context.CancelFunc
	done     chan struct{}
}

func NewOrderConsumer(d OrderConsumerDeps) *OrderConsumer {
	o := &OrderConsumer{d: d, log: d.Logger}
	if o.log == nil {
		o.log = slog.New(slog.DiscardHandler)
	}
	if o.d.PollInterval <= 0 {
		o.d.PollInterval = orderPollInterval
	}
	return o
}

// Start polls in a background goroutine; a second Start while running is a no-op.
func (o *OrderConsumer) Start(ctx context.Context) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stopLoop != nil {
		return
	}
	sched, stopLoop := context.WithCancel(ctx)
	io, hardStop := context.WithCancel(context.WithoutCancel(ctx))
	o.stopLoop, o.hardStop, o.done = stopLoop, hardStop, make(chan struct{})
	go o.loop(sched, io, o.done)
}

// Stop waits for the in-flight poll; when ctx is done first, the poll's I/O is cancelled.
func (o *OrderConsumer) Stop(ctx context.Context) error {
	o.mu.Lock()
	stopLoop, hardStop, done := o.stopLoop, o.hardStop, o.done
	o.stopLoop, o.hardStop, o.done = nil, nil, nil
	o.mu.Unlock()
	if stopLoop == nil {
		return nil
	}
	stopLoop()
	defer hardStop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("order consumer stop: %w", ctx.Err())
	}
}

func (o *OrderConsumer) loop(sched, io context.Context, done chan struct{}) {
	defer close(done)
	for sched.Err() == nil {
		full := false
		if o.d.IsLeader() {
			n, err := o.PollOnce(io)
			if err != nil {
				o.log.Warn("order consumer: poll failed; retrying", "err", err)
			}
			full = n >= orderBatch
		}
		if full {
			continue
		}
		t := time.NewTimer(o.d.PollInterval)
		select {
		case <-sched.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// PollOnce is one batch: a set-based query (new events after the cursor + the overlap re-read, joined with
// the unreleased admissions of every non-ENDED session), a pipelined ZREM per queue, then one PG
// transaction for released_at + cursor. Returns the number of new events consumed (the cursor moved past them).
func (o *OrderConsumer) PollOnce(ctx context.Context) (int, error) {
	cur, err := o.d.Repo.OutboxCursor(ctx, OrderConsumerName)
	if err != nil {
		return 0, err
	}
	var ec *adapters.OrderEventCursor
	if cur != nil {
		ec = &adapters.OrderEventCursor{ID: cur.ID, CreatedAt: cur.CreatedAt}
	}
	b, err := o.d.Source.PollPaid(ctx, ec, orderBatch)
	if err != nil {
		return 0, err
	}
	if len(b.Releases) == 0 && b.Last == nil {
		return 0, nil
	}
	byQueue := map[string][]store.CustomerJti{}
	var order []string
	jtis := make([]string, len(b.Releases))
	for i, r := range b.Releases {
		if _, seen := byQueue[r.QueueID]; !seen {
			order = append(order, r.QueueID)
		}
		byQueue[r.QueueID] = append(byQueue[r.QueueID], store.CustomerJti{CustomerID: r.CustomerID, Jti: r.Jti})
		jtis[i] = r.Jti
	}
	for _, qid := range order {
		if !core.ValidQid(qid) { // PG checks queue_id; never stall the cursor on a bad row
			o.log.Error("order consumer: admission in an invalid queue; not released in Redis", "qid", qid, "n", len(byQueue[qid]))
			continue
		}
		if _, err := o.d.Stores.For(qid).ReleaseActiveMany(ctx, byQueue[qid]); err != nil {
			return 0, err
		}
	}
	var last *pg.OutboxCursor
	if b.Last != nil {
		last = &pg.OutboxCursor{ID: b.Last.ID, CreatedAt: b.Last.CreatedAt}
	}
	if err := o.d.Repo.MarkReleasedAndAdvance(ctx, jtis, OrderConsumerName, last); err != nil {
		return 0, err
	}
	if len(b.Releases) > 0 {
		o.log.Info("order.paid: checkout slots released", "n", len(b.Releases))
	}
	return b.Count, nil
}
