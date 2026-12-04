package eventlog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
)

const tTopic = "dticket.commerce.order.v1"

// fakeStore is the sink and the Kafka commits of a member under test, with the invariant of the service
// checked at every commit: an offset is committed only when every record up to it was stored (or had nothing
// to store).
type fakeStore struct {
	t  *testing.T
	mu sync.Mutex
	// journal: "insert p0@0-2 p1@0-1 | rej p2@5", "insert-failed", "commit p0@3 p1@2"
	events  []string
	stored  map[string]int  // "p/offset" → times stored
	nothing map[string]bool // "p/offset" with nothing to store (tombstones)
	fail    func(rows []Row, rejected []Rejected) error
	block   chan struct{} // when set, Insert waits for it (or its ctx)
	calls   int
	pingErr error
	broken  bool // set when the invariant was violated
}

func newFakeStore(t *testing.T) *fakeStore {
	return &fakeStore{t: t, stored: map[string]int{}, nothing: map[string]bool{}}
}

func spans(offsets map[int32][]int64) string {
	var parts []int32
	for p := range offsets {
		parts = append(parts, p)
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i] < parts[j] })
	var out []string
	for _, p := range parts {
		o := offsets[p]
		sort.Slice(o, func(i, j int) bool { return o[i] < o[j] })
		if len(o) == 1 {
			out = append(out, fmt.Sprintf("p%d@%d", p, o[0]))
		} else {
			out = append(out, fmt.Sprintf("p%d@%d-%d", p, o[0], o[len(o)-1]))
		}
	}
	return strings.Join(out, " ")
}

func (f *fakeStore) Insert(ctx context.Context, rows []Row, rejected []Rejected) error {
	f.mu.Lock()
	f.calls++
	fail, block := f.fail, f.block
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			f.log("insert-cut")
			return ctx.Err()
		}
	}
	if fail != nil {
		if err := fail(rows, rejected); err != nil {
			f.log("insert-failed")
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ro, re := map[int32][]int64{}, map[int32][]int64{}
	for _, r := range rows {
		f.stored[fmt.Sprintf("%d/%d", r.Partition, r.Offset)]++
		ro[r.Partition] = append(ro[r.Partition], r.Offset)
	}
	for _, r := range rejected {
		f.stored[fmt.Sprintf("%d/%d", r.Partition, r.Offset)]++
		re[r.Partition] = append(re[r.Partition], r.Offset)
	}
	e := "insert " + spans(ro)
	if len(re) > 0 {
		e += " | rej " + spans(re)
	}
	f.events = append(f.events, e)
	return nil
}

func (f *fakeStore) Ping(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pingErr
}

func (f *fakeStore) commit(_ context.Context, last []*kgo.Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	sort.Slice(last, func(i, j int) bool { return last[i].Partition < last[j].Partition })
	var out []string
	for _, r := range last {
		for off := int64(0); off <= r.Offset; off++ {
			k := fmt.Sprintf("%d/%d", r.Partition, off)
			if f.stored[k] == 0 && !f.nothing[k] {
				f.broken = true
				f.t.Errorf("commit p%d@%d before offset %d was stored", r.Partition, r.Offset+1, off)
			}
		}
		out = append(out, fmt.Sprintf("p%d@%d", r.Partition, r.Offset+1))
	}
	f.events = append(f.events, "commit "+strings.Join(out, " "))
	return nil
}

func (f *fakeStore) log(s string) {
	f.mu.Lock()
	f.events = append(f.events, s)
	f.mu.Unlock()
}

func (f *fakeStore) journal() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

func (f *fakeStore) times(p int32, off int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stored[fmt.Sprintf("%d/%d", p, off)]
}

// kRecs are n records of partition p from offset from.
func kRecs(p int32, from, n int) []*kgo.Record {
	out := make([]*kgo.Record, n)
	for i := range out {
		out[i] = &kgo.Record{Topic: tTopic, Partition: p, Offset: int64(from + i), Value: []byte(`{"orderId":"o"}`),
			Timestamp: time.UnixMilli(1_800_000_000_000)}
	}
	return out
}

func tp(p int32) topicPartition { return topicPartition{tTopic, p} }

// newTestMember is a member that owns partitions 0..parts-1.
func newTestMember(t *testing.T, f *fakeStore, cfg ConsumerConfig, parts int32) *member {
	t.Helper()
	registerMetrics()
	cfg.Sink = f
	cfg.Log = slog.New(slog.DiscardHandler)
	cfg.defaults()
	m := newMember(&cfg, cfg.Log, f.commit)
	for p := int32(0); p < parts; p++ {
		m.assign([]topicPartition{tp(p)})
	}
	return m
}

func TestMemberStoresAllPartitionsWithOneInsertAndCommitsWhatItCovered(t *testing.T) {
	f := newFakeStore(t)
	m := newTestMember(t, f, ConsumerConfig{}, 3)
	m.add(tp(0), kRecs(0, 0, 3), 3)
	m.add(tp(1), kRecs(1, 0, 2), 2)
	m.add(tp(2), kRecs(2, 10, 1), 11)
	m.add(tp(0), kRecs(0, 3, 2), 5)
	f.nothing["2/0"], f.nothing["2/1"] = true, true // partition 2 starts at 10 here
	for o := 0; o < 10; o++ {
		f.nothing[fmt.Sprintf("2/%d", o)] = true
	}
	require.True(t, m.flush(context.Background()))
	// one insert for the member, then one commit naming each partition's highest stored offset + 1
	require.Equal(t, []string{"insert p0@0-4 p1@0-1 p2@10", "commit p0@5 p1@2 p2@11"}, f.journal())
	n, b := m.held()
	require.Zero(t, n)
	require.Zero(t, b)
	_, ok := m.due()
	require.False(t, ok, "an empty batch has no deadline")
	// nothing held: a flush does nothing
	require.True(t, m.flush(context.Background()))
	require.Len(t, f.journal(), 2)
}

func TestMemberIsReadyByRowsBytesOrAge(t *testing.T) {
	f := newFakeStore(t)
	m := newTestMember(t, f, ConsumerConfig{MaxRows: 5, MaxBytes: 1 << 20, FlushInterval: time.Hour}, 2)
	require.Equal(t, 5, m.room())
	require.False(t, m.ready(time.Now()), "empty")
	m.add(tp(0), kRecs(0, 0, 2), 2)
	m.add(tp(1), kRecs(1, 0, 2), 2)
	require.False(t, m.ready(time.Now()))
	require.Equal(t, 1, m.room(), "the next poll takes what is left of MaxRows")
	due, ok := m.due()
	require.True(t, ok)
	require.True(t, m.ready(due), "old enough")
	m.add(tp(0), kRecs(0, 2, 1), 3)
	require.True(t, m.ready(time.Now()), "full by rows, across partitions")
	require.Equal(t, 1, m.room(), "never 0: the poll loop stores before it polls again")

	big := newTestMember(t, f, ConsumerConfig{MaxRows: 1000, MaxBytes: 2000, FlushInterval: time.Hour}, 1)
	recs := kRecs(0, 0, 3)
	for _, r := range recs {
		r.Value = []byte(`{"note":"` + strings.Repeat("x", 800) + `"}`)
	}
	big.add(tp(0), recs[:2], 3)
	require.False(t, big.ready(time.Now()))
	big.add(tp(0), recs[2:], 3)
	require.True(t, big.ready(time.Now()), "full by bytes")
	_, held := big.held()
	require.Greater(t, held, 2400)

	// records of a partition the member does not own are not taken
	m2 := newTestMember(t, f, ConsumerConfig{}, 1)
	m2.add(tp(7), kRecs(7, 0, 3), 3)
	n, _ := m2.held()
	require.Zero(t, n)
}

func TestMemberRetriesAFailedInsertOfSeveralPartitionsWithoutCommitting(t *testing.T) {
	f := newFakeStore(t)
	down := 3
	f.fail = func([]Row, []Rejected) error {
		if down > 0 {
			down--
			return errors.New("clickhouse: connection refused")
		}
		return nil
	}
	f.pingErr = errors.New("down") // an outage, not a bad row
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond, 2 * time.Millisecond}}, 3)
	m.add(tp(0), kRecs(0, 0, 2), 2)
	m.add(tp(1), kRecs(1, 0, 2), 2)
	m.add(tp(2), kRecs(2, 0, 1), 1)
	require.True(t, m.flush(context.Background()))
	// three failures, then one acknowledged insert and one commit: nothing committed in between, nothing twice
	require.Equal(t, []string{"insert-failed", "insert-failed", "insert-failed", "insert p0@0-1 p1@0-1 p2@0", "commit p0@2 p1@2 p2@1"}, f.journal())
	for p := int32(0); p < 3; p++ {
		require.Equal(t, 1, f.times(p, 0))
	}
	// the member goes on in order after the outage
	m.add(tp(1), kRecs(1, 2, 2), 4)
	require.True(t, m.flush(context.Background()))
	require.Equal(t, "commit p1@4", f.journal()[6])
}

func TestMemberHoldsTheBatchWhileTheSinkIsDown(t *testing.T) {
	f := newFakeStore(t)
	f.fail = func([]Row, []Rejected) error { return errors.New("down") }
	f.pingErr = errors.New("down")
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}}, 2)
	m.add(tp(0), kRecs(0, 0, 4), 4)
	m.add(tp(1), kRecs(1, 0, 4), 4)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	require.False(t, m.flush(ctx), "ctx ended: not stored")
	j := f.journal()
	require.Greater(t, len(j), 10, "many tries, the last wait repeats")
	for _, e := range j {
		require.Equal(t, "insert-failed", e)
	}
	n, _ := m.held()
	require.Equal(t, 8, n, "the batch is kept whole")
	// the store is back
	f.fail = nil
	require.True(t, m.flush(context.Background()))
	j = f.journal()
	require.Equal(t, []string{"insert p0@0-3 p1@0-3", "commit p0@4 p1@4"}, j[len(j)-2:])
}

// A rebalance takes one partition away in the middle of a batch, the store is up: that partition's records
// are stored, then committed, inside the revoke; the rest stays for the member's next insert.
func TestMemberPartialRevokeStoresThenCommitsOnlyTheRevokedPartition(t *testing.T) {
	f := newFakeStore(t)
	m := newTestMember(t, f, ConsumerConfig{}, 3)
	m.add(tp(0), kRecs(0, 0, 3), 3)
	m.add(tp(1), kRecs(1, 0, 4), 4)
	m.add(tp(2), kRecs(2, 0, 2), 2)
	m.revoke([]topicPartition{tp(1)})
	require.Equal(t, []string{"insert p1@0-3", "commit p1@4"}, f.journal())
	n, _ := m.held()
	require.Equal(t, 5, n)
	// records of the revoked partition that were still in flight to the member are not taken any more
	m.add(tp(1), kRecs(1, 4, 2), 6)
	require.True(t, m.flush(context.Background()))
	require.Equal(t, []string{"insert p1@0-3", "commit p1@4", "insert p0@0-2 p2@0-1", "commit p0@3 p2@2"}, f.journal())
	require.Equal(t, 0, f.times(1, 4))
}

// A rebalance while ClickHouse is down: the revoked partition's records are dropped and nothing is committed
// for it (the next owner reads them); the member keeps the rest and stores it when the store is back.
func TestMemberRevokeWhileTheSinkIsDownDropsAndCommitsNothingForIt(t *testing.T) {
	f := newFakeStore(t)
	f.fail = func([]Row, []Rejected) error { return errors.New("down") }
	f.pingErr = errors.New("down")
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, FinalTimeout: 50 * time.Millisecond}, 3)
	m.add(tp(0), kRecs(0, 0, 3), 3)
	m.add(tp(1), kRecs(1, 0, 4), 4)
	m.add(tp(2), kRecs(2, 0, 2), 2)
	m.revoke([]topicPartition{tp(1), tp(2)})
	require.Equal(t, []string{"insert-failed"}, f.journal(), "one bounded try, no commit")
	n, _ := m.held()
	require.Equal(t, 3, n, "only the partition still owned is held")
	f.fail = nil
	require.True(t, m.flush(context.Background()))
	require.Equal(t, []string{"insert-failed", "insert p0@0-2", "commit p0@3"}, f.journal())
	require.Equal(t, 0, f.times(1, 0))
	require.Equal(t, 0, f.times(2, 0))
}

// A rebalance while an insert of the whole batch hangs: the insert is cut, the revoked partition gets its
// own bounded try, and the member's flush goes on with what it still owns. Nothing is committed for a
// partition before its records are stored.
func TestMemberRevokeCutsTheInsertInFlight(t *testing.T) {
	f := newFakeStore(t)
	f.block = make(chan struct{})
	m := newTestMember(t, f, ConsumerConfig{InsertTimeout: time.Hour, FinalTimeout: 40 * time.Millisecond, Backoff: []time.Duration{time.Millisecond}}, 2)
	m.add(tp(0), kRecs(0, 0, 3), 3)
	m.add(tp(1), kRecs(1, 0, 2), 2)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() { done <- m.flush(ctx) }()
	require.Eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.calls == 1 }, time.Second, time.Millisecond)
	m.revoke([]topicPartition{tp(1)}) // returns after its own try (the store still hangs: cut after FinalTimeout)
	require.NotContains(t, strings.Join(f.journal(), ";"), "commit")
	n, _ := m.held()
	require.Equal(t, 3, n)
	// the store answers again: the flush that was cut stores the partition it still owns
	f.mu.Lock()
	close(f.block)
	f.block = nil
	f.mu.Unlock()
	require.True(t, <-done)
	stop()
	j := f.journal()
	require.Equal(t, []string{"insert p0@0-2", "commit p0@3"}, j[len(j)-2:])
	require.Equal(t, 0, f.times(1, 0))
	for _, e := range j[:len(j)-2] {
		require.Equal(t, "insert-cut", e)
	}
}

// A lost partition (the session expired, another member owns it): what is held is dropped; an insert in flight
// that still carries its records may store them, but its offset is not committed.
func TestMemberLostPartitionIsNeverCommitted(t *testing.T) {
	f := newFakeStore(t)
	m := newTestMember(t, f, ConsumerConfig{}, 2)
	m.add(tp(0), kRecs(0, 0, 3), 3)
	m.add(tp(1), kRecs(1, 0, 2), 2)
	m.lose([]topicPartition{tp(1)})
	require.Empty(t, f.journal(), "no insert, no commit for a lost partition")
	require.True(t, m.flush(context.Background()))
	require.Equal(t, []string{"insert p0@0-2", "commit p0@3"}, f.journal())

	f2 := newFakeStore(t)
	f2.block = make(chan struct{})
	m2 := newTestMember(t, f2, ConsumerConfig{}, 2)
	m2.add(tp(0), kRecs(0, 0, 3), 3)
	m2.add(tp(1), kRecs(1, 0, 2), 2)
	done := make(chan bool, 1)
	go func() { done <- m2.flush(context.Background()) }()
	require.Eventually(t, func() bool { f2.mu.Lock(); defer f2.mu.Unlock(); return f2.calls == 1 }, time.Second, time.Millisecond)
	m2.lose([]topicPartition{tp(1)})
	close(f2.block)
	require.True(t, <-done)
	require.Equal(t, []string{"insert p0@0-2 p1@0-1", "commit p0@3"}, f2.journal())
}

// SIGTERM in the middle of a batch: the flush gives up with ctx, and final stores and commits what is held
// (one bounded try); when the store is down at that moment nothing is committed.
func TestMemberShutdownMidBatch(t *testing.T) {
	f := newFakeStore(t)
	f.block = make(chan struct{})
	m := newTestMember(t, f, ConsumerConfig{InsertTimeout: time.Hour}, 2)
	m.add(tp(0), kRecs(0, 0, 3), 3)
	m.add(tp(1), kRecs(1, 0, 2), 2)
	ctx, sigterm := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() { done <- m.flush(ctx) }()
	require.Eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.calls == 1 }, time.Second, time.Millisecond)
	sigterm()
	require.False(t, <-done)
	require.Equal(t, []string{"insert-cut"}, f.journal())
	f.mu.Lock()
	f.block = nil
	f.mu.Unlock()
	m.final()
	require.Equal(t, []string{"insert-cut", "insert p0@0-2 p1@0-1", "commit p0@3 p1@2"}, f.journal())

	down := newFakeStore(t)
	down.fail = func([]Row, []Rejected) error { return errors.New("down") }
	m2 := newTestMember(t, down, ConsumerConfig{FinalTimeout: 30 * time.Millisecond}, 1)
	m2.add(tp(0), kRecs(0, 0, 3), 3)
	m2.final()
	require.Equal(t, []string{"insert-failed"}, down.journal())
}

func TestMemberRejectedAndTombstonesAdvanceTheOffset(t *testing.T) {
	f := newFakeStore(t)
	f.nothing["0/3"] = true
	m := newTestMember(t, f, ConsumerConfig{}, 2)
	recs := kRecs(0, 0, 4)
	recs[1].Value = []byte("not json")
	recs[3].Value = nil // tombstone: the last record of the partition
	m.add(tp(0), recs, 4)
	require.True(t, m.flush(context.Background()))
	// offsets 0 and 2 are rows, 1 is rejected, 3 has nothing to store: one insert, the commit is past the tombstone
	require.Equal(t, []string{"insert p0@0-2 | rej p0@1", "commit p0@4"}, f.journal())

	// tombstones only: nothing to insert, the offset still moves
	f.nothing["1/0"] = true
	tomb := kRecs(1, 0, 1)
	tomb[0].Value = nil
	m.add(tp(1), tomb, 1)
	n, _ := m.held()
	require.Equal(t, 1, n)
	require.True(t, m.flush(context.Background()))
	require.Equal(t, "commit p1@1", f.journal()[2])
	require.Equal(t, 1, f.calls)
}

// A row the store refuses (while it answers pings) must not hold its partition for ever: after IsolateAfter
// failed tries the batch is split, the row goes to rejected with the store's error, everything else is stored
// and every offset is committed.
func TestMemberIsolatesARowTheStoreRefuses(t *testing.T) {
	f := newFakeStore(t)
	f.fail = func(rows []Row, _ []Rejected) error {
		for _, r := range rows {
			if r.Partition == 1 && r.Offset == 2 {
				return errors.New("code: 53, Type mismatch for an@example.com")
			}
		}
		return nil
	}
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 2}, 2)
	m.add(tp(0), kRecs(0, 0, 5), 5)
	m.add(tp(1), kRecs(1, 0, 5), 5)
	require.True(t, m.flush(context.Background()))
	j := f.journal()
	require.Equal(t, []string{"insert p0@0-4 p1@0-4 | rej p1@2", "commit p0@5 p1@5"}, j[len(j)-2:])
	require.Equal(t, "insert-failed", j[0])
	require.Equal(t, "insert-failed", j[1])
	// the last insert carried offset 2 of partition 1 as a rejected record only
	m.mu.Lock()
	require.Empty(t, m.rows)
	require.Empty(t, m.rejected)
	m.mu.Unlock()
	require.False(t, f.broken)

	// the same failure while the store does not answer a ping is an outage: nothing is rejected
	out := newFakeStore(t)
	out.fail = func([]Row, []Rejected) error { return errors.New("connection refused") }
	out.pingErr = errors.New("connection refused")
	m2 := newTestMember(t, out, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 2}, 1)
	m2.add(tp(0), kRecs(0, 0, 4), 4)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	require.False(t, m2.flush(ctx))
	m2.mu.Lock()
	require.Len(t, m2.rows, 4)
	require.Empty(t, m2.rejected)
	m2.mu.Unlock()
}

func TestNewConsumerValidates(t *testing.T) {
	_, err := NewConsumer(ConsumerConfig{Sink: newFakeStore(t)})
	require.ErrorContains(t, err, "brokers")
	_, err = NewConsumer(ConsumerConfig{Brokers: []string{"127.0.0.1:1"}})
	require.ErrorContains(t, err, "sink")
	c, err := NewConsumer(ConsumerConfig{Brokers: []string{"127.0.0.1:1"}, Sink: newFakeStore(t)})
	require.NoError(t, err)
	require.Equal(t, "eventlog", c.cfg.Group)
	require.Equal(t, 20000, c.cfg.MaxRows)
	require.Equal(t, 32<<20, c.cfg.MaxBytes)
	require.Equal(t, time.Second, c.cfg.FlushInterval)
	require.Len(t, c.cfg.Topics, 10)
	require.ErrorContains(t, c.Ping(context.Background()), "not started")
}
