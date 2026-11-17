package httpapi

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/wr/core"
)

// WriterLagTTL is WRITER_LAG_TTL_S.
const WriterLagTTL = 30 * time.Second

// WriterLifecycle: the http role owns the TicketWriter: started with the server, stopped with a final flush
// on close. Publishes its lag to `wr:{qid}:writerLag` (HASH {instanceId: 'lagMs:publishedAtMs'}, TTL 30 s);
// the controller hard-pauses when the freshest max exceeds 30 s (§9.2).
type WriterLifecycle struct {
	d    Deps
	log  *slog.Logger
	stop chan struct{}
	wg   sync.WaitGroup
	once sync.Once
}

func newWriterLifecycle(d Deps, log *slog.Logger) *WriterLifecycle {
	return &WriterLifecycle{d: d, log: log, stop: make(chan struct{})}
}

func (l *WriterLifecycle) start() {
	l.d.Writer.Start()
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		t := time.NewTicker(l.d.WriterLagInterval)
		defer t.Stop()
		for {
			select {
			case <-l.stop:
				return
			case <-t.C:
				l.PublishLag(context.Background())
			}
		}
	}()
}

// PublishLag writes `lagMs:publishedAtMs`: the controller ignores fields an instance stopped refreshing.
func (l *WriterLifecycle) PublishLag(ctx context.Context) {
	key := core.NewKeys(l.d.Qid).WriterLag
	value := fmt.Sprintf("%d:%d", l.d.Writer.LagMs(), nowMs())
	_, err := l.d.Redis.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.HSet(ctx, key, l.d.InstanceID, value)
		p.Expire(ctx, key, WriterLagTTL)
		return nil
	})
	if err != nil {
		l.log.Warn("writer lag publish failed", "err", err.Error())
	}
}

// stop ends the publisher, then stops the writer (final flush with ctx).
func (l *WriterLifecycle) stopAll(ctx context.Context) error {
	l.once.Do(func() { close(l.stop) })
	l.wg.Wait()
	return l.d.Writer.Stop(ctx)
}
