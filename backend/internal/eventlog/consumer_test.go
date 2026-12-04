package eventlog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
)

// journal is the ordered record of what a batcher did to its sink and to Kafka.
type journal struct {
	mu     sync.Mutex
	events []string
	stored map[int64]int // offset → times stored
	fail   func(call int) error
	calls  int
	block  chan struct{} // when set, Insert waits for it (or its ctx)
	resume int
	skip   map[int64]bool // offsets with nothing to store (tombstones)
}

func newJournal() *journal { return &journal{stored: map[int64]int{}} }

func (j *journal) Insert(ctx context.Context, rows []Row, rejected []Rejected) error {
	j.mu.Lock()
	j.calls++
	call, fail, block := j.calls, j.fail, j.block
	j.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if fail != nil {
		if err := fail(call); err != nil {
			j.log("insert-failed")
			return err
		}
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, r := range rows {
		j.stored[r.Offset]++
	}
	for _, r := range rejected {
		j.stored[r.Offset]++
	}
	j.events = append(j.events, fmt.Sprintf("insert %d+%d", len(rows), len(rejected)))
	return nil
}

func (j *journal) commit(_ context.Context, last *kgo.Record) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	// the invariant of the service: an offset is committed only when every record up to it is stored
	for off := int64(0); off <= last.Offset; off++ {
		if j.stored[off] == 0 && !j.skippable(off) {
			j.events = append(j.events, fmt.Sprintf("COMMIT-BEFORE-INSERT %d", last.Offset))
			return nil
		}
	}
	j.events = append(j.events, fmt.Sprintf("commit %d", last.Offset+1))
	return nil
}

func (j *journal) skippable(off int64) bool { return j.skip[off] }

func (j *journal) log(s string) {
	j.mu.Lock()
	j.events = append(j.events, s)
	j.mu.Unlock()
}

func (j *journal) snapshot() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.events...)
}

func (j *journal) times(off int64) int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.stored[off]
}

func kRecs(from, n int) []*kgo.Record {
	out := make([]*kgo.Record, n)
	for i := range out {
		out[i] = &kgo.Record{Topic: "dticket.commerce.order.v1", Partition: 0, Offset: int64(from + i), Value: []byte(`{"orderId":"o"}`),
			Timestamp: time.UnixMilli(1_800_000_000_000)}
	}
	return out
}

func startBatcher(t *testing.T, j *journal, cfg ConsumerConfig) (b *batcher, cancel context.CancelFunc) {
	t.Helper()
	registerMetrics()
	cfg.Sink = j
	cfg.Log = slog.New(slog.DiscardHandler)
	cfg.defaults()
	b = newBatcher(topicPartition{"dticket.commerce.order.v1", 0}, &cfg, cfg.Log, j.commit, func() { j.mu.Lock(); j.resume++; j.mu.Unlock() })
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	go b.run(ctx)
	t.Cleanup(func() { cancel(); <-b.done })
	return b, cancel
}

func waitFor(t *testing.T, j *journal, want ...string) {
	t.Helper()
	require.Eventually(t, func() bool { return fmt.Sprint(j.snapshot()) == fmt.Sprint(want) }, 5*time.Second, 5*time.Millisecond,
		"journal: %v, want %v", j.snapshot(), want)
}

func TestBatcherFlushesAtMaxRowsAndCommitsAfterTheInsert(t *testing.T) {
	j := newJournal()
	b, _ := startBatcher(t, j, ConsumerConfig{MaxRows: 3, FlushInterval: time.Hour})
	b.recs <- kRecs(0, 7) // 3 + 3 stored, 1 held
	waitFor(t, j, "insert 3+0", "commit 3", "insert 3+0", "commit 6")
	time.Sleep(30 * time.Millisecond)
	require.Equal(t, 0, j.times(6), "the 7th record waits for the batch to fill or the interval")
}

func TestBatcherFlushesAfterTheInterval(t *testing.T) {
	j := newJournal()
	b, _ := startBatcher(t, j, ConsumerConfig{MaxRows: 5000, FlushInterval: 40 * time.Millisecond})
	start := time.Now()
	b.recs <- kRecs(0, 2)
	waitFor(t, j, "insert 2+0", "commit 2")
	require.GreaterOrEqual(t, time.Since(start), 40*time.Millisecond)
	b.recs <- kRecs(2, 1) // the timer is armed again for the next batch
	waitFor(t, j, "insert 2+0", "commit 2", "insert 1+0", "commit 3")
}

func TestBatcherRetriesAFailedInsertWithoutCommitting(t *testing.T) {
	j := newJournal()
	j.fail = func(call int) error {
		if call <= 3 {
			return errors.New("clickhouse: connection refused")
		}
		return nil
	}
	b, _ := startBatcher(t, j, ConsumerConfig{MaxRows: 2, FlushInterval: time.Hour, Backoff: []time.Duration{time.Millisecond, 2 * time.Millisecond}})
	b.recs <- kRecs(0, 2)
	// three failures, then one acknowledged insert and one commit: nothing committed in between, nothing stored twice
	waitFor(t, j, "insert-failed", "insert-failed", "insert-failed", "insert 2+0", "commit 2")
	require.Equal(t, 1, j.times(0))
	require.Equal(t, 1, j.times(1))
	// the partition goes on in order after the outage
	b.recs <- kRecs(2, 2)
	waitFor(t, j, "insert-failed", "insert-failed", "insert-failed", "insert 2+0", "commit 2", "insert 2+0", "commit 4")
}

func TestBatcherHoldsTheBatchWhileTheSinkIsDown(t *testing.T) {
	j := newJournal()
	down := true
	var mu sync.Mutex
	j.fail = func(int) error {
		mu.Lock()
		defer mu.Unlock()
		if down {
			return errors.New("down")
		}
		return nil
	}
	b, _ := startBatcher(t, j, ConsumerConfig{MaxRows: 2, FlushInterval: time.Hour, Backoff: []time.Duration{2 * time.Millisecond}})
	b.recs <- kRecs(0, 2)
	require.Eventually(t, func() bool { return len(j.snapshot()) >= 10 }, 5*time.Second, time.Millisecond) // many tries, the last wait repeats
	for _, e := range j.snapshot() {
		require.Equal(t, "insert-failed", e)
	}
	mu.Lock()
	down = false
	mu.Unlock()
	require.Eventually(t, func() bool {
		s := j.snapshot()
		return len(s) > 2 && s[len(s)-1] == "commit 2" && s[len(s)-2] == "insert 2+0"
	}, 5*time.Second, time.Millisecond)
}

// A rebalance while the insert is failing: the partition is revoked, the final try fails too, and nothing is
// committed: the next owner reads the batch again.
func TestBatcherRevokedWhileTheSinkIsDownCommitsNothing(t *testing.T) {
	j := newJournal()
	j.fail = func(int) error { return errors.New("down") }
	b, cancel := startBatcher(t, j, ConsumerConfig{MaxRows: 2, FlushInterval: time.Hour, Backoff: []time.Duration{time.Hour}, FinalTimeout: 50 * time.Millisecond})
	b.recs <- kRecs(0, 2)
	waitFor(t, j, "insert-failed")
	cancel() // OnPartitionsRevoked → stop
	<-b.done
	require.Equal(t, []string{"insert-failed", "insert-failed"}, j.snapshot())
}

// A rebalance with a batch in memory and the sink up: the batch is stored, then committed, before the
// partition is given up (stop waits for done inside the revoke callback).
func TestBatcherRevokedStoresThenCommitsWhatItHolds(t *testing.T) {
	j := newJournal()
	b, cancel := startBatcher(t, j, ConsumerConfig{MaxRows: 100, FlushInterval: time.Hour})
	b.recs <- kRecs(0, 5)
	require.Eventually(t, func() bool { j.mu.Lock(); defer j.mu.Unlock(); return j.resume == 1 }, time.Second, time.Millisecond)
	cancel()
	<-b.done
	require.Equal(t, []string{"insert 5+0", "commit 5"}, j.snapshot())
}

// A rebalance in the middle of an insert that hangs: the insert is cut, the final try is bounded, no commit.
func TestBatcherRevokedMidInsertNeverCommitsBeforeTheRowsAreStored(t *testing.T) {
	j := newJournal()
	j.block = make(chan struct{})
	b, cancel := startBatcher(t, j, ConsumerConfig{MaxRows: 2, FlushInterval: time.Hour, FinalTimeout: 30 * time.Millisecond})
	b.recs <- kRecs(0, 2)
	require.Eventually(t, func() bool { j.mu.Lock(); defer j.mu.Unlock(); return j.calls == 1 }, time.Second, time.Millisecond)
	cancel()
	<-b.done
	require.Empty(t, j.snapshot())
	require.Equal(t, 0, j.times(0))
}

// A lost partition (the session expired, another member owns it): neither stored nor committed by final.
func TestBatcherLostPartitionCommitsNothing(t *testing.T) {
	j := newJournal()
	b, cancel := startBatcher(t, j, ConsumerConfig{MaxRows: 100, FlushInterval: time.Hour})
	b.recs <- kRecs(0, 3)
	require.Eventually(t, func() bool { j.mu.Lock(); defer j.mu.Unlock(); return j.resume == 1 }, time.Second, time.Millisecond)
	b.lost.Store(true)
	cancel()
	<-b.done
	require.Empty(t, j.snapshot())
}

func TestBatcherRejectedAndTombstonesAdvanceTheOffset(t *testing.T) {
	j := newJournal()
	j.skip = map[int64]bool{3: true}
	b, _ := startBatcher(t, j, ConsumerConfig{MaxRows: 4, FlushInterval: time.Hour})
	recs := kRecs(0, 4)
	recs[1].Value = []byte("not json")
	recs[3].Value = nil // tombstone: the last record of the batch
	b.recs <- recs
	// offsets 0 and 2 are rows, 1 is rejected, 3 is skipped: one insert, then the commit past the tombstone
	waitFor(t, j, "insert 2+1", "commit 4")
	require.Equal(t, 1, j.times(1))

	// a batch of tombstones only: nothing to insert, the offset still moves
	j2 := newJournal()
	j2.skip = map[int64]bool{0: true}
	b2, _ := startBatcher(t, j2, ConsumerConfig{MaxRows: 1, FlushInterval: time.Hour})
	tomb := kRecs(0, 1)
	tomb[0].Value = nil
	b2.recs <- tomb
	waitFor(t, j2, "commit 1")
	require.Equal(t, 0, j2.calls)
}

func TestNewConsumerValidates(t *testing.T) {
	_, err := NewConsumer(ConsumerConfig{Sink: newJournal()})
	require.ErrorContains(t, err, "brokers")
	_, err = NewConsumer(ConsumerConfig{Brokers: []string{"127.0.0.1:1"}})
	require.ErrorContains(t, err, "sink")
	c, err := NewConsumer(ConsumerConfig{Brokers: []string{"127.0.0.1:1"}, Sink: newJournal()})
	require.NoError(t, err)
	require.Equal(t, "eventlog", c.cfg.Group)
	require.Equal(t, 5000, c.cfg.MaxRows)
	require.Equal(t, time.Second, c.cfg.FlushInterval)
	require.Len(t, c.cfg.Topics, 10)
	require.ErrorContains(t, c.Ping(context.Background()), "not started")
}
