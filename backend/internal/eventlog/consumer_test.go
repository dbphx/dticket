package eventlog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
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
	// blockFrom: calls from this number on wait for their ctx (0: none); ignoreCtx: a blocked call waits for
	// block only, as an insert that cannot be cut
	blockFrom int
	ignoreCtx bool
	asRow     map[string]int // "p/offset" → times stored as a row of events
	lastRej   []Rejected     // the rejected records of the last acknowledged insert that had some
}

func newFakeStore(t *testing.T) *fakeStore {
	return &fakeStore{t: t, stored: map[string]int{}, nothing: map[string]bool{}, asRow: map[string]int{}}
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
	fail, block, call := f.fail, f.block, f.calls
	f.mu.Unlock()
	if f.blockFrom > 0 && call >= f.blockFrom {
		<-ctx.Done()
		f.log("insert-cut")
		return ctx.Err()
	}
	if block != nil && f.ignoreCtx {
		<-block
	} else if block != nil {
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
		f.asRow[fmt.Sprintf("%d/%d", r.Partition, r.Offset)]++
		ro[r.Partition] = append(ro[r.Partition], r.Offset)
	}
	if len(rejected) > 0 {
		f.lastRej = append([]Rejected(nil), rejected...)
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

// A lost partition (the session expired, another member owns it): what is held is dropped and an insert in
// flight is cut; its offset is never committed (an insert that cannot be cut:
// TestMemberLostAndReassignedDuringAnInsertIsNotCommitted).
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
	// the insert in flight carried the lost partition: it is cut and tried again without it
	require.Equal(t, []string{"insert-cut", "insert p0@0-2", "commit p0@3"}, f2.journal())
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

func (f *fakeStore) count(prefix string) (n int) {
	for _, e := range f.journal() {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

// refuse is a sink failure that refuses the rows for which bad is true with a row-level error, as ClickHouse
// does (TYPE_MISMATCH).
func refuse(bad func(r Row) bool) func([]Row, []Rejected) error {
	return func(rows []Row, _ []Rejected) error {
		for _, r := range rows {
			if bad(r) {
				return &InsertError{Table: "events", Err: &clickhouse.Exception{Code: 53, Name: "TYPE_MISMATCH", Message: "Type mismatch for an@example.com"}}
			}
		}
		return nil
	}
}

// Every error that is not about a row is an outage, however long ClickHouse keeps answering with it: nothing
// is rejected, nothing is committed, and when it ends everything is stored once and committed once.
func TestMemberOutageErrorsNeverRejectOrCommit(t *testing.T) {
	outages := map[string]error{
		"TOO_MANY_PARTS":                &clickhouse.Exception{Code: 252, Message: "Too many parts (300)"},
		"MEMORY_LIMIT_EXCEEDED":         &clickhouse.Exception{Code: 241, Message: "Memory limit exceeded"},
		"TOO_MANY_SIMULTANEOUS_QUERIES": &clickhouse.Exception{Code: 202},
		"TIMEOUT_EXCEEDED":              &clickhouse.Exception{Code: 159},
		"TOO_SLOW":                      &clickhouse.Exception{Code: 160},
		"SOCKET_TIMEOUT":                &clickhouse.Exception{Code: 209},
		"NETWORK_ERROR":                 &clickhouse.Exception{Code: 210},
		"NOT_ENOUGH_SPACE":              &clickhouse.Exception{Code: 243},
		"UNKNOWN_TABLE":                 &clickhouse.Exception{Code: 60},
		"UNKNOWN_DATABASE":              &clickhouse.Exception{Code: 81},
		"READONLY":                      &clickhouse.Exception{Code: 164},
		"an unknown code":               &clickhouse.Exception{Code: 99999},
		"wrapped by the store":          &InsertError{Table: "events", Err: &clickhouse.Exception{Code: 252}},
		"insert timeout":                fmt.Errorf("insert events: %w", context.DeadlineExceeded),
		"connection refused":            &net.OpError{Op: "dial", Err: errors.New("connection refused")},
		"eof":                           errors.New("read: EOF"),
		"acquire conn timeout":          clickhouse.ErrAcquireConnTimeout,
	}
	for name, outage := range outages {
		t.Run(name, func(t *testing.T) {
			_, _, row := rowLevel(outage)
			require.False(t, row)
			f := newFakeStore(t)
			left := 12
			f.fail = func([]Row, []Rejected) error {
				if left > 0 {
					left--
					return outage
				}
				return nil
			}
			m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 2}, 3)
			m.add(tp(0), kRecs(0, 0, 40), 40)
			m.add(tp(1), kRecs(1, 0, 40), 40)
			m.add(tp(2), kRecs(2, 0, 40), 40)
			require.True(t, m.flush(context.Background()))
			j := f.journal()
			require.Len(t, j, 14, "12 failed inserts of the whole batch, no probe, then one insert and one commit: %v", j)
			for _, e := range j[:12] {
				require.Equal(t, "insert-failed", e)
			}
			require.Equal(t, []string{"insert p0@0-39 p1@0-39 p2@0-39", "commit p0@40 p1@40 p2@40"}, j[12:])
			require.Empty(t, f.lastRej)
			require.Equal(t, 1, f.times(1, 7))
		})
	}
	// and the allow-list is what rowerr.go says
	for _, code := range []int32{6, 26, 27, 38, 41, 53, 69, 70, 72, 117, 131, 321, 349, 407, 469} {
		tb, c, row := rowLevel(&InsertError{Table: "events", Err: &clickhouse.Exception{Code: code}})
		require.True(t, row, code)
		require.Equal(t, "events", tb)
		require.Equal(t, fmt.Sprintf("ch-%d", code), c)
	}
	_, c, row := rowLevel(&InsertError{Table: "rejected", Err: &AppendError{Err: errors.New("converting string to DateTime64")}})
	require.True(t, row)
	require.Equal(t, "append", c)
	require.Len(t, rowCodes, 15)
}

// One row ClickHouse refuses among 20 000 records of four partitions: exactly that row goes to rejected,
// with its key, its whole payload and the store's error; every other row is in events; each partition is
// committed once; the search costs a few dozen inserts.
func TestMemberIsolatesExactlyTheRefusedRowAmong20000(t *testing.T) {
	f := newFakeStore(t)
	f.fail = refuse(func(r Row) bool { return r.Partition == 2 && r.Offset == 1234 })
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 3}, 4)
	for p := int32(0); p < 4; p++ {
		recs := kRecs(p, 0, 5000)
		if p == 2 {
			recs[1234].Key = []byte("order-key-1234")
			recs[1234].Value = []byte(`{"orderId":"o","buyerEmail":"an@example.com","note":"` + strings.Repeat("x", 10_000) + `"}`)
		}
		m.add(tp(p), recs, 5000)
	}
	require.True(t, m.flush(context.Background()))
	j := f.journal()
	require.Equal(t, []string{"insert p0@0-4999 p1@0-4999 p2@0-4999 p3@0-4999 | rej p2@1234", "commit p0@5000 p1@5000 p2@5000 p3@5000"}, j[len(j)-2:])
	require.Equal(t, 1, f.count("commit"), "offsets are committed once, after everything is stored")
	require.Equal(t, 0, f.asRow["2/1234"], "the refused row is never in events")
	for _, k := range []string{"0/0", "1/4999", "2/1233", "2/1235", "3/2500"} {
		require.GreaterOrEqual(t, f.asRow[k], 1, k)
	}
	require.LessOrEqual(t, f.calls, 3+2*15+16+1, "the tries, the bounded search, the final insert")
	require.Len(t, f.lastRej, 1)
	rej := f.lastRej[0]
	require.Equal(t, "order-key-1234", rej.Key)
	require.EqualValues(t, 1234, rej.Offset)
	require.Greater(t, len(rej.Payload), 10_000, "the whole masked payload, not the 4 KiB cut")
	require.Contains(t, rej.Payload, `"buyerEmail":"a***@example.com"`)
	require.Contains(t, rej.Reason, "store refused the row (ch-53)")
	require.Contains(t, rej.Reason, "Type mismatch")
	require.NotContains(t, rej.Reason, "an@example.com")
	require.Equal(t, "store_refused", rej.Class)
	require.False(t, f.broken)
}

// A refused row that is the whole batch: the proof is the last row an earlier insert of this member stored
// in events, stored again.
func TestMemberIsolatesASoleRefusedRowWithARowStoredBefore(t *testing.T) {
	f := newFakeStore(t)
	f.fail = refuse(func(r Row) bool { return r.Offset == 5 })
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 2}, 1)
	m.add(tp(0), kRecs(0, 0, 5), 5)
	require.True(t, m.flush(context.Background()))
	m.add(tp(0), kRecs(0, 5, 1), 6)
	require.True(t, m.flush(context.Background()))
	j := f.journal()
	// two failed tries, the row alone (inferred, so probed), the proof (offset 4 again), the row alone again
	require.Equal(t, []string{"insert p0@0-4", "commit p0@5", "insert-failed", "insert-failed", "insert-failed", "insert p0@4", "insert-failed",
		"insert  | rej p0@5", "commit p0@6"}, j)
	require.Equal(t, 0, f.asRow["0/5"])
	require.Equal(t, 2, f.asRow["0/4"], "the proof is a copy of a stored row")
	require.Len(t, f.lastRej, 1)
}

// A member that never stored a row in events has no proof: a batch the store refuses whole is an outage,
// whatever the rejected table takes. (An insert into rejected proves nothing about events.)
func TestMemberWithoutAStoredRowNeverRejects(t *testing.T) {
	for _, n := range []int{1, 6} {
		f := newFakeStore(t)
		f.fail = refuse(func(Row) bool { return true }) // rejected inserts would pass
		m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 2}, 1)
		m.add(tp(0), kRecs(0, 0, n), int64(n))
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		require.False(t, m.flush(ctx))
		cancel()
		require.Zero(t, f.count("commit"))
		require.Zero(t, f.count("insert "), "nothing was stored, in events or in rejected: %v", f.journal()[:min(8, len(f.journal()))])
		require.Empty(t, f.lastRej)
		m.mu.Lock()
		require.Len(t, m.rows, n)
		require.Empty(t, m.rejected)
		m.mu.Unlock()
	}
}

// The schema of events changes under the member (a rolling deploy alters a column type, a CONSTRAINT is
// added): every row is refused with a row-level code, also the row that was stored before. The proof fails,
// so no row of a small batch is "proven" bad; when the schema is right again everything is stored.
func TestMemberSchemaMismatchRejectsNothing(t *testing.T) {
	f := newFakeStore(t)
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 2}, 1)
	m.add(tp(0), kRecs(0, 0, 3), 3)
	require.True(t, m.flush(context.Background()))
	mismatch := true
	f.fail = func(rows []Row, _ []Rejected) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if mismatch && len(rows) > 0 {
			return &InsertError{Table: "events", Err: &clickhouse.Exception{Code: 469, Name: "VIOLATED_CONSTRAINT"}}
		}
		return nil
	}
	m.add(tp(0), kRecs(0, 3, 6), 9)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	require.False(t, m.flush(ctx))
	cancel()
	require.Equal(t, 1, f.count("commit"))
	require.Empty(t, f.lastRej)
	m.mu.Lock()
	require.Len(t, m.rows, 6)
	require.Empty(t, m.rejected)
	m.mu.Unlock()
	f.mu.Lock()
	mismatch = false
	f.mu.Unlock()
	require.True(t, m.flush(context.Background()))
	j := f.journal()
	require.Equal(t, []string{"insert p0@3-8", "commit p0@9"}, j[len(j)-2:])
	require.Empty(t, f.lastRej)
}

// Three refused rows far apart among 20 000: one search does not have the probes for all of them at its
// first budget, but every row it proves buys the probes to find the next, and what is proven is kept: the
// batch is settled, not searched for ever.
func TestMemberIsolatesRefusedRowsFarApartAmong20000(t *testing.T) {
	f := newFakeStore(t)
	badAt := map[string]bool{"0/17": true, "1/4021": true, "3/4990": true}
	f.fail = refuse(func(r Row) bool { return badAt[fmt.Sprintf("%d/%d", r.Partition, r.Offset)] })
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 3}, 4)
	m.add(tp(0), kRecs(0, 0, 1), 1)
	require.True(t, m.flush(context.Background())) // a row of this member is in events
	for p := int32(0); p < 4; p++ {
		from := 0
		if p == 0 {
			from = 1
		}
		m.add(tp(p), kRecs(p, from, 5000-from), 5000)
	}
	require.True(t, m.flush(context.Background()))
	j := f.journal()
	require.Equal(t, []string{"insert p0@1-4999 p1@0-4999 p2@0-4999 p3@0-4999 | rej p0@17 p1@4021 p3@4990", "commit p0@5000 p1@5000 p2@5000 p3@5000"}, j[len(j)-2:])
	require.Equal(t, 2, f.count("commit"))
	for k := range badAt {
		require.Equal(t, 0, f.asRow[k], k)
	}
	require.Len(t, f.lastRej, 3)
	require.LessOrEqual(t, f.calls, 2+3+3*(2*15+4)+16+1+3)
	require.False(t, f.broken)
}

// A search that runs out of probes keeps the rows it has proven refused (they go to rejected with the next
// acknowledged insert) and the next search goes on from there: a batch with many refused rows is settled in
// several searches, each of at most maxProbes inserts.
func TestMemberKeepsProvenRowsWhenASearchRunsOutOfProbes(t *testing.T) {
	f := newFakeStore(t)
	f.fail = refuse(func(r Row) bool { return r.Offset%2 == 0 })
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 2}, 1)
	m.add(tp(0), kRecs(0, 0, 4000), 4000)
	// one search: it ends at the cap, with some rows proven and moved, none stored or committed
	m.flushMu.Lock()
	require.Error(t, m.attempt(context.Background(), nil, time.Second))
	m.flushMu.Unlock()
	before := f.calls
	require.True(t, m.isolate(context.Background()))
	require.LessOrEqual(t, f.calls-before, maxProbes)
	m.mu.Lock()
	moved := len(m.rejected)
	require.Greater(t, moved, 100)
	require.Less(t, moved, 2000, "one search does not settle 2 000 refused rows")
	require.Len(t, m.rows, 4000-moved)
	for _, r := range m.rejected {
		require.Zero(t, r.Offset%2, "only refused rows are moved")
	}
	m.mu.Unlock()
	require.Zero(t, f.count("commit"))
	// the following searches finish the batch
	require.True(t, m.flush(context.Background()))
	require.Equal(t, 1, f.count("commit"))
	require.Len(t, f.lastRej, 2000)
	for off := int64(0); off < 4000; off++ {
		k := fmt.Sprintf("0/%d", off)
		if off%2 == 0 {
			require.Zero(t, f.asRow[k], k)
		} else {
			require.GreaterOrEqual(t, f.asRow[k], 1, k)
		}
	}
	require.False(t, f.broken)
}

// The time budget of a search stays: a store that answers slowly ends the search, and nothing is rejected
// without proof.
func TestMemberSearchTimeBudget(t *testing.T) {
	f := newFakeStore(t)
	inner := refuse(func(r Row) bool { return r.Offset == 900 })
	f.fail = func(rows []Row, rej []Rejected) error {
		time.Sleep(5 * time.Millisecond)
		return inner(rows, rej)
	}
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 2, IsolateBudget: 12 * time.Millisecond}, 1)
	m.add(tp(0), kRecs(0, 0, 1000), 1000)
	before := f.calls
	require.False(t, m.isolate(context.Background()))
	require.LessOrEqual(t, f.calls-before, 4)
	m.mu.Lock()
	require.Empty(t, m.rejected)
	m.mu.Unlock()
}

// A row-level error that is not tied to a row (it stops on its own), and an outage that begins in the
// middle of a search: no row is rejected on one failure.
func TestMemberDoesNotRejectOnATransientRowError(t *testing.T) {
	f := newFakeStore(t)
	left := 4
	f.fail = func([]Row, []Rejected) error {
		if left > 0 {
			left--
			return &clickhouse.Exception{Code: 53}
		}
		return nil
	}
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 2}, 2)
	m.add(tp(0), kRecs(0, 0, 100), 100)
	m.add(tp(1), kRecs(1, 0, 100), 100)
	require.True(t, m.flush(context.Background()))
	require.Empty(t, f.lastRej)
	require.Equal(t, 1, f.count("commit"))
	j := f.journal()
	require.Equal(t, "commit p0@100 p1@100", j[len(j)-1])

	// the store starts refusing everything with TOO_MANY_PARTS while the search is on
	g := newFakeStore(t)
	parts := false
	calls := 0
	bad := refuse(func(r Row) bool { return r.Offset == 77 })
	g.fail = func(rows []Row, rej []Rejected) error {
		calls++
		if calls >= 5 && calls < 40 {
			parts = true
			return &clickhouse.Exception{Code: 252}
		}
		return bad(rows, rej)
	}
	m2 := newTestMember(t, g, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 2}, 1)
	m2.add(tp(0), kRecs(0, 0, 1000), 1000)
	require.True(t, m2.flush(context.Background()))
	require.True(t, parts)
	// in the end exactly the refused row was rejected, once the store took inserts again
	require.Len(t, g.lastRej, 1)
	require.EqualValues(t, 77, g.lastRej[0].Offset)
	require.Equal(t, 0, g.asRow["0/77"])
	require.Equal(t, 1, g.count("commit"))
	require.Equal(t, 1, g.count("insert p0@0-999 | rej p0@77"))
}

// A revoke and a SIGTERM during a search return promptly: a probe is cut like any insert and the search
// holds no lock between probes.
func TestMemberRevokeAndShutdownDuringASearch(t *testing.T) {
	f := newFakeStore(t)
	f.fail = refuse(func(r Row) bool { return r.Partition == 0 && r.Offset == 3 })
	f.blockFrom = 4 // the search's probes hang
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Millisecond}, IsolateAfter: 2, InsertTimeout: time.Hour,
		IsolateBudget: time.Hour, FinalTimeout: 30 * time.Millisecond}, 2)
	m.add(tp(0), kRecs(0, 0, 50), 50)
	m.add(tp(1), kRecs(1, 0, 50), 50)
	ctx, sigterm := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() { done <- m.flush(ctx) }()
	require.Eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.calls >= 4 }, 2*time.Second, time.Millisecond)
	start := time.Now()
	m.revoke([]topicPartition{tp(1)})
	require.Less(t, time.Since(start), time.Second, "the revoke cut the probe and had its own bounded try")
	n, _ := m.held()
	require.Equal(t, 50, n)
	start = time.Now()
	sigterm()
	select {
	case ok := <-done:
		require.False(t, ok)
	case <-time.After(2 * time.Second):
		t.Fatal("flush did not return after ctx ended")
	}
	require.Less(t, time.Since(start), time.Second)
	require.Zero(t, f.count("commit"))
	require.Empty(t, f.lastRej)
}

// A rejected record ClickHouse refuses must not hold the member either: the batch's rejected records are
// stored without key, type and payload, and the member goes on.
func TestMemberStoresAMinimalRejectedRowWhenTheStoreRefusesIt(t *testing.T) {
	f := newFakeStore(t)
	f.fail = func(_ []Row, rej []Rejected) error {
		for _, r := range rej {
			if r.Payload != "" {
				return &InsertError{Table: "rejected", Err: &clickhouse.Exception{Code: 131, Message: "Too large string size"}}
			}
		}
		return nil
	}
	m := newTestMember(t, f, ConsumerConfig{Backoff: []time.Duration{time.Hour}}, 1)
	recs := kRecs(0, 0, 3)
	recs[1].Value = []byte("not json é")
	recs[1].Key = []byte("k1")
	m.add(tp(0), recs, 3)
	require.True(t, m.flush(context.Background()))
	require.Equal(t, []string{"insert-failed", "insert p0@0-2 | rej p0@1", "commit p0@3"}, f.journal())
	require.Len(t, f.lastRej, 1)
	rej := f.lastRej[0]
	require.Equal(t, "", rej.Payload)
	require.Equal(t, "", rej.Key)
	require.EqualValues(t, 1, rej.Offset)
	require.Contains(t, rej.Reason, "payload is not JSON")
	require.Contains(t, rej.Reason, "omitted")
	require.Equal(t, "payload_omitted", rej.Class)
}

// A partition is lost and comes back under a new assignment while an insert that cannot be cut is still in
// flight: when it ends, the offsets it read under the old assignment are not committed.
func TestMemberLostAndReassignedDuringAnInsertIsNotCommitted(t *testing.T) {
	f := newFakeStore(t)
	f.block = make(chan struct{})
	f.ignoreCtx = true
	m := newTestMember(t, f, ConsumerConfig{}, 2)
	m.add(tp(0), kRecs(0, 0, 3), 3)
	m.add(tp(1), kRecs(1, 0, 2), 2)
	done := make(chan bool, 1)
	go func() { done <- m.flush(context.Background()) }()
	require.Eventually(t, func() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.calls == 1 }, time.Second, time.Millisecond)
	m.lose([]topicPartition{tp(1)})
	m.assign([]topicPartition{tp(1)}) // back, under a new assignment; it will be read from the committed offset
	close(f.block)
	require.True(t, <-done)
	require.Equal(t, []string{"insert p0@0-2 p1@0-1", "commit p0@3"}, f.journal())

	// an insert that can be cut is cut by the loss, and tried again without the lost partition
	g := newFakeStore(t)
	g.block = make(chan struct{})
	m2 := newTestMember(t, g, ConsumerConfig{InsertTimeout: time.Hour}, 2)
	m2.add(tp(0), kRecs(0, 0, 3), 3)
	m2.add(tp(1), kRecs(1, 0, 2), 2)
	go func() { done <- m2.flush(context.Background()) }()
	require.Eventually(t, func() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.calls == 1 }, time.Second, time.Millisecond)
	m2.lose([]topicPartition{tp(1)})
	require.Eventually(t, func() bool { return g.count("insert-cut") == 1 }, time.Second, time.Millisecond)
	g.mu.Lock()
	close(g.block)
	g.block = nil
	g.mu.Unlock()
	require.True(t, <-done)
	j := g.journal()
	require.Equal(t, []string{"insert p0@0-2", "commit p0@3"}, j[len(j)-2:])
}

// A member that cannot store for StuckAfter says so at ERROR, and the stuck gauge follows the oldest record
// held.
func TestMemberReportsBeingStuck(t *testing.T) {
	var buf bytes.Buffer
	var bufMu sync.Mutex
	f := newFakeStore(t)
	down := true
	f.fail = func([]Row, []Rejected) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if down {
			return &clickhouse.Exception{Code: 252, Message: "Too many parts"}
		}
		return nil
	}
	registerMetrics()
	cfg := ConsumerConfig{Sink: f, Backoff: []time.Duration{2 * time.Millisecond}, StuckAfter: 20 * time.Millisecond,
		Log: slog.New(slog.NewJSONHandler(lockedWriter{&buf, &bufMu}, nil))}
	cfg.defaults()
	m := newMember(&cfg, cfg.Log, f.commit)
	m.assign([]topicPartition{tp(0)})
	require.Zero(t, oldestHeld.Load())
	m.add(tp(0), kRecs(0, 0, 5), 5)
	require.NotZero(t, oldestHeld.Load())
	done := make(chan bool, 1)
	go func() { done <- m.flush(context.Background()) }()
	require.Eventually(t, func() bool {
		bufMu.Lock()
		defer bufMu.Unlock()
		return strings.Contains(buf.String(), `"msg":"eventlog cannot store its batch"`)
	}, 2*time.Second, 5*time.Millisecond)
	bufMu.Lock()
	require.Contains(t, buf.String(), `"level":"ERROR"`)
	require.Contains(t, buf.String(), `"alert":"P2"`)
	require.Equal(t, 1, strings.Count(buf.String(), "eventlog cannot store its batch"), "once a minute, not once a try")
	bufMu.Unlock()
	f.mu.Lock()
	down = false
	f.mu.Unlock()
	require.True(t, <-done)
	require.Zero(t, oldestHeld.Load(), "nothing held: not stuck")
}

type lockedWriter struct {
	b  *bytes.Buffer
	mu *sync.Mutex
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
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
