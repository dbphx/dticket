package eventlog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/platform/kafkax"
)

// member is the batch of one group member, across all the partitions it owns, and the rules that keep the log
// without loss:
//
//   - a partition's offset is committed only after the insert that holds its records was acknowledged, and
//     only up to the highest of its offsets that insert covered;
//   - a revoked partition has its buffered records either stored and then committed (one bounded try, inside
//     the revoke callback, while the member still owns it) or dropped and not committed;
//   - a lost partition is dropped and never committed;
//   - a failed insert commits nothing and is tried again, for ever, without polling more;
//   - a shutdown stores and commits what is held, one bounded try.
//
// Kafka is behind two functions (commit; the caller polls), so the rules are tested without a broker.
type member struct {
	cfg    *ConsumerConfig
	log    *slog.Logger
	commit func(ctx context.Context, last []*kgo.Record) error

	// flushMu serialises the inserts (flush, revoke, final): at most one is in flight, with its commit.
	flushMu sync.Mutex

	mu       sync.Mutex
	owned    map[topicPartition]bool
	rows     []Row
	rejected []Rejected
	bytes    int
	last     map[topicPartition]*kgo.Record // per partition, the highest record held; empty = the batch is empty
	skipped  map[topicPartition]int         // tombstones held (nothing to store, the offset still moves)
	nSkipped int
	hw       map[topicPartition]int64
	first    time.Time // when the batch got its first record (zero: empty)
	// the insert in flight, so that a revoke does not wait for it
	cancelAttempt context.CancelFunc
	interrupted   bool
	// revoking counts the revokes in progress: the member's own insert stands back until they are done (it
	// would otherwise hold flushMu, and the revoke callback, for a whole InsertTimeout)
	revoking int
	revoked  *sync.Cond // on mu: revoking went back to 0
}

func newMember(cfg *ConsumerConfig, log *slog.Logger, commit func(context.Context, []*kgo.Record) error) *member {
	m := &member{cfg: cfg, log: log, commit: commit, owned: map[topicPartition]bool{}, last: map[topicPartition]*kgo.Record{},
		skipped: map[topicPartition]int{}, hw: map[topicPartition]int64{}}
	m.revoked = sync.NewCond(&m.mu)
	return m
}

func (m *member) assign(ts []topicPartition) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range ts {
		m.owned[t] = true
	}
}

// add decodes the records of one partition into the batch. Records of a partition the member does not own
// are dropped: the owner reads them from the committed offset.
func (m *member) add(t topicPartition, recs []*kgo.Record, highWatermark int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.owned[t] {
		return
	}
	m.hw[t] = highWatermark
	for _, kr := range recs {
		h := make(map[string]string, len(kr.Headers))
		for _, x := range kr.Headers {
			h[x.Key] = string(x.Value)
		}
		row, rej, _ := Decode(kafkax.Record{Topic: kr.Topic, Partition: kr.Partition, Offset: kr.Offset, Key: string(kr.Key), Value: kr.Value,
			Headers: h, Timestamp: kr.Timestamp})
		switch {
		case row != nil:
			m.rows = append(m.rows, *row)
			m.bytes += rowBytes(row)
		case rej != nil:
			m.rejected = append(m.rejected, *rej)
			m.bytes += len(rej.Payload) + len(rej.Key) + len(rej.Reason) + 96
			m.log.Warn("record rejected", "topic", kr.Topic, "partition", kr.Partition, "offset", kr.Offset, "type", rej.Type, "reason", rej.Reason)
		default:
			m.skipped[t]++
			m.nSkipped++
		}
		m.last[t] = kr
	}
	if m.first.IsZero() && len(m.last) > 0 {
		m.first = time.Now()
	}
}

// rowBytes is about what a row holds in memory.
func rowBytes(r *Row) int {
	return 160 + len(r.Payload) + len(r.Type) + len(r.Topic) + len(r.RequestID) + len(r.OrderID) + len(r.OrderCode) + len(r.CustomerID) +
		len(r.AttemptID) + len(r.ProviderTxnID) + len(r.ProviderRef) + len(r.AdmissionJTI) + len(r.QueueID) + len(r.EventID) + len(r.ShowID) +
		len(r.SeatID) + len(r.TicketID) + len(r.IP) + len(r.DeviceHash)
}

// room is how many records the next poll may bring: what is left of MaxRows, in steps of at most 2 000 so
// that MaxBytes is checked often (a poll cannot be limited by bytes).
func (m *member) room() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return max(1, min(m.cfg.MaxRows-m.count(), 2000))
}

// due is when the batch must be stored at the latest (ok false: it is empty).
func (m *member) due() (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.first.IsZero() {
		return time.Time{}, false
	}
	return m.first.Add(m.cfg.FlushInterval), true
}

// ready reports whether the batch is to be stored now: full by rows or bytes, or old enough.
func (m *member) ready(now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.last) > 0 && (m.count() >= m.cfg.MaxRows || m.bytes >= m.cfg.MaxBytes || !now.Before(m.first.Add(m.cfg.FlushInterval)))
}

// count is the records held: rows, rejected and tombstones (mu held).
func (m *member) count() int { return len(m.rows) + len(m.rejected) + m.nSkipped }

func (m *member) held() (count, bytes int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.count(), m.bytes
}

var errInterrupted = errors.New("eventlog: insert interrupted by a rebalance")

// snapshot is what one insert stores: copies, so the batch may change under it (a revoke drops rows).
type snapshot struct {
	rows     []Row
	rejected []Rejected
	last     map[topicPartition]*kgo.Record
	skipped  map[string]int // topic → tombstones
}

// take copies the batch, or only the partitions of only (nil = all).
func (m *member) take(only map[topicPartition]bool) snapshot {
	s := snapshot{last: map[topicPartition]*kgo.Record{}, skipped: map[string]int{}}
	in := func(t topicPartition) bool { return only == nil || only[t] }
	for i := range m.rows {
		if in(topicPartition{m.rows[i].Topic, m.rows[i].Partition}) {
			s.rows = append(s.rows, m.rows[i])
		}
	}
	for i := range m.rejected {
		if in(topicPartition{m.rejected[i].Topic, m.rejected[i].Partition}) {
			s.rejected = append(s.rejected, m.rejected[i])
		}
	}
	for t, r := range m.last {
		if in(t) {
			s.last[t] = r
		}
	}
	for t, n := range m.skipped {
		if in(t) {
			s.skipped[t.topic] += n
		}
	}
	return s
}

// drop removes from the batch the records of the partitions of upTo with an offset ≤ the one given
// (math.MaxInt64: all of the partition's).
func (m *member) drop(upTo map[topicPartition]int64) {
	rows := m.rows[:0]
	bytes := 0
	for i := range m.rows {
		if o, ok := upTo[topicPartition{m.rows[i].Topic, m.rows[i].Partition}]; ok && m.rows[i].Offset <= o {
			continue
		}
		bytes += rowBytes(&m.rows[i])
		rows = append(rows, m.rows[i])
	}
	clear(m.rows[len(rows):])
	m.rows = rows
	rej := m.rejected[:0]
	for i := range m.rejected {
		if o, ok := upTo[topicPartition{m.rejected[i].Topic, m.rejected[i].Partition}]; ok && m.rejected[i].Offset <= o {
			continue
		}
		bytes += len(m.rejected[i].Payload) + len(m.rejected[i].Key) + len(m.rejected[i].Reason) + 96
		rej = append(rej, m.rejected[i])
	}
	clear(m.rejected[len(rej):])
	m.rejected = rej
	m.bytes = bytes
	for t, o := range upTo {
		if r := m.last[t]; r != nil && r.Offset <= o {
			delete(m.last, t)
			m.nSkipped -= m.skipped[t]
			delete(m.skipped, t)
		}
	}
	if len(m.last) == 0 {
		m.first = time.Time{}
	}
}

// attempt stores the batch (or the partitions of only) with one insert and, when the store acknowledged it,
// commits for every partition still owned the highest offset the insert covered, then removes what it
// stored from the batch. The caller holds flushMu. errInterrupted: a revoke cut it short.
func (m *member) attempt(ctx context.Context, only map[topicPartition]bool, timeout time.Duration) error {
	m.mu.Lock()
	if only == nil && m.revoking > 0 { // a revoke is waiting for flushMu: let it go first
		m.mu.Unlock()
		return errInterrupted
	}
	s := m.take(only)
	if len(s.last) == 0 {
		m.mu.Unlock()
		return nil
	}
	actx, cancel := context.WithTimeout(ctx, timeout)
	m.cancelAttempt, m.interrupted = cancel, false
	m.mu.Unlock()

	start := time.Now()
	var err error
	if len(s.rows) > 0 || len(s.rejected) > 0 {
		err = m.cfg.Sink.Insert(actx, s.rows, s.rejected)
	}
	cancel()

	m.mu.Lock()
	m.cancelAttempt = nil
	if err != nil {
		interrupted := m.interrupted
		m.mu.Unlock()
		if interrupted && ctx.Err() == nil {
			return errInterrupted
		}
		return err
	}
	m.stored(s, time.Since(start)) // unlocks
	return nil
}

// stored runs with mu held after the store acknowledged s: it empties s out of the batch, releases mu and
// commits. A failed commit is not retried: the rows are stored, the next commit covers them, and a restart
// before that only stores them again.
func (m *member) stored(s snapshot, took time.Duration) {
	upTo := make(map[topicPartition]int64, len(s.last))
	var commits []*kgo.Record
	for t, r := range s.last {
		upTo[t] = r.Offset
		if m.owned[t] { // a partition lost meanwhile is stored (harmless) and not committed
			commits = append(commits, r)
		}
	}
	m.drop(upTo)
	hw := make(map[topicPartition]int64, len(commits))
	for _, r := range commits {
		hw[topicPartition{r.Topic, r.Partition}] = m.hw[topicPartition{r.Topic, r.Partition}]
	}
	m.mu.Unlock()

	if len(s.rows) > 0 || len(s.rejected) > 0 {
		batchSeconds.Observe(took.Seconds())
	}
	for i := range s.rows {
		rowsInserted.WithLabelValues(s.rows[i].Topic).Inc()
	}
	for i := range s.rejected {
		rowsRejected.WithLabelValues(s.rejected[i].Topic).Inc()
	}
	for t, n := range s.skipped {
		recordsSkipped.WithLabelValues(t).Add(float64(n))
	}
	if len(commits) == 0 {
		return
	}
	if err := m.commit(context.Background(), commits); err != nil {
		m.log.Warn("kafka commit failed; the batch is stored and may be stored again", "partitions", len(commits), "err", err.Error())
		return
	}
	for _, r := range commits {
		p := partitionLabel(r.Partition)
		committedOffset.WithLabelValues(r.Topic, p).Set(float64(r.Offset + 1))
		if h := hw[topicPartition{r.Topic, r.Partition}]; h > 0 {
			lagRecords.WithLabelValues(r.Topic, p).Set(float64(max(h-(r.Offset+1), 0)))
		}
	}
}

// flush stores the batch, retrying with back-off until the store acknowledges it. false: ctx ended first;
// the batch is kept and nothing was committed. Only the poll goroutine calls it.
func (m *member) flush(ctx context.Context) bool {
	for try := 0; ; {
		m.flushMu.Lock()
		err := m.attempt(ctx, nil, m.cfg.InsertTimeout)
		m.flushMu.Unlock()
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		if errors.Is(err, errInterrupted) {
			m.waitRevokes() // the revoke takes its partitions out; then store the rest
			continue
		}
		insertErrors.Inc()
		try++
		if try >= m.cfg.IsolateAfter && m.isolate(ctx) {
			continue // the refused rows are in rejected now: the next try stores the batch
		}
		wait := m.cfg.Backoff[min(try-1, len(m.cfg.Backoff)-1)]
		if try <= 3 || try%8 == 0 { // the first tries, then one line in eight: an outage of hours must not flood the log
			n, b := m.held()
			m.log.Warn("insert failed, retrying; offsets not committed", "records", n, "bytes", b, "try", try, "retry_in", wait.String(), "err", err.Error())
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
	}
}

// isolate looks for rows the store refuses while it is otherwise healthy (it answers a ping): the batch is
// split in halves until the failing rows stand alone; each becomes a rejected record with the store's error
// as the reason, so its partition is not held for ever by one row. Rows stored on the way are stored again by
// the next insert (harmless). false: the store does not answer, or nothing could be isolated.
func (m *member) isolate(ctx context.Context) bool {
	p, ok := m.cfg.Sink.(pinger)
	if !ok {
		return false
	}
	healthy := func() bool {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return p.Ping(pctx) == nil
	}
	if !healthy() {
		return false
	}
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	m.mu.Lock()
	rows := append([]Row(nil), m.rows...)
	m.mu.Unlock()

	var bad []Row
	var reasons []string
	aborted := false
	var search func(part []Row)
	search = func(part []Row) {
		if aborted || len(part) == 0 {
			return
		}
		ictx, cancel := context.WithTimeout(ctx, m.cfg.InsertTimeout)
		err := m.cfg.Sink.Insert(ictx, part, nil)
		cancel()
		if err == nil {
			return
		}
		if ctx.Err() != nil || !healthy() { // the store went away: this is an outage, not a bad row
			aborted = true
			return
		}
		if len(part) == 1 {
			bad = append(bad, part[0])
			reasons = append(reasons, err.Error())
			return
		}
		search(part[:len(part)/2])
		search(part[len(part)/2:])
	}
	search(rows)
	if aborted || len(bad) == 0 {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	isBad := make(map[[2]string]int, len(bad)) // (topic/partition, offset) → index
	for i, r := range bad {
		isBad[[2]string{fmt.Sprintf("%s/%d", r.Topic, r.Partition), fmt.Sprint(r.Offset)}] = i
	}
	kept := m.rows[:0]
	for i := range m.rows {
		r := m.rows[i]
		j, found := isBad[[2]string{fmt.Sprintf("%s/%d", r.Topic, r.Partition), fmt.Sprint(r.Offset)}]
		if !found {
			kept = append(kept, r)
			continue
		}
		reason := reasons[j]
		if len(reason) > 300 {
			reason = reason[:300]
		}
		m.rejected = append(m.rejected, *NewRejected(r.Topic, r.Partition, r.Offset, "", r.Type, r.TS, "store refused the row: "+reason, []byte(r.Payload)))
		m.log.Error("row refused by the store, moved to rejected", "topic", r.Topic, "partition", r.Partition, "offset", r.Offset, "type", r.Type, "err", reason)
	}
	clear(m.rows[len(kept):])
	m.rows = kept
	return true
}

// revoke runs inside the group's revoke callback, while the member still owns ts: an insert in flight is cut
// (it is tried again without these partitions), then the records held for ts are stored with one bounded try
// and committed; if the try fails they are dropped and nothing is committed: the next owner reads them again.
func (m *member) revoke(ts []topicPartition) {
	only := make(map[topicPartition]bool, len(ts))
	for _, t := range ts {
		only[t] = true
	}
	m.mu.Lock()
	m.revoking++
	m.interrupted = true
	if m.cancelAttempt != nil {
		m.cancelAttempt()
	}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.revoking--
		m.revoked.Broadcast()
		m.mu.Unlock()
	}()

	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	if err := m.attempt(context.Background(), only, m.cfg.FinalTimeout); err != nil {
		insertErrors.Inc()
		m.log.Warn("insert of revoked partitions failed; their offsets are not committed, the next owner reads them again",
			"partitions", len(ts), "err", err.Error())
	}
	m.forget(ts)
}

// lose: the partitions already belong to another member (the session expired): what is held for them is
// dropped, nothing is stored or committed for them from now on.
func (m *member) lose(ts []topicPartition) { m.forget(ts) }

func (m *member) forget(ts []topicPartition) {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := make(map[topicPartition]int64, len(ts))
	for _, t := range ts {
		delete(m.owned, t)
		delete(m.hw, t)
		all[t] = 1<<63 - 1
	}
	m.drop(all)
}

// final runs when the service stops: one bounded try to store what is held, then its commit. If it fails
// nothing is committed: the next start reads the records again.
func (m *member) final() {
	m.waitRevokes()
	m.flushMu.Lock()
	defer m.flushMu.Unlock()
	if err := m.attempt(context.Background(), nil, m.cfg.FinalTimeout); err != nil {
		insertErrors.Inc()
		n, _ := m.held()
		m.log.Warn("final insert failed; offsets not committed, the records will be read again", "records", n, "err", err.Error())
	}
}

// waitRevokes returns when no revoke is in progress (each is bounded by FinalTimeout).
func (m *member) waitRevokes() {
	m.mu.Lock()
	for m.revoking > 0 {
		m.revoked.Wait()
	}
	m.mu.Unlock()
}
