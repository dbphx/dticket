package eventlog

import (
	"context"
	"errors"
	"log/slog"
	"math/bits"
	"strings"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/pii"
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

	mu sync.Mutex
	// owned: partition → the number of the assignment it is owned under (absent: not owned). A commit names a
	// partition only under the assignment its records were read in.
	owned    map[topicPartition]uint64
	assigns  uint64
	gen      uint64 // grows when partitions are taken out of the batch (revoke, lose)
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
	// proof is the last row an acknowledged insert into events stored (nil: none yet). isolate stores it
	// again to prove that events takes rows before it calls another row refused.
	proof *Row
}

func newMember(cfg *ConsumerConfig, log *slog.Logger, commit func(context.Context, []*kgo.Record) error) *member {
	m := &member{cfg: cfg, log: log, commit: commit, owned: map[topicPartition]uint64{}, last: map[topicPartition]*kgo.Record{},
		skipped: map[topicPartition]int{}, hw: map[topicPartition]int64{}}
	m.revoked = sync.NewCond(&m.mu)
	return m
}

func (m *member) assign(ts []topicPartition) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range ts {
		if m.owned[t] == 0 {
			m.assigns++
			m.owned[t] = m.assigns
		}
	}
}

// add decodes the records of one partition into the batch. Records of a partition the member does not own
// are dropped: the owner reads them from the committed offset.
func (m *member) add(t topicPartition, recs []*kgo.Record, highWatermark int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.owned[t] == 0 {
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
			m.bytes += rejBytes(rej)
			m.log.Warn("record rejected", "topic", kr.Topic, "partition", kr.Partition, "offset", kr.Offset, "type", rej.Type, "reason", rej.Reason)
		default:
			m.skipped[t]++
			m.nSkipped++
		}
		m.last[t] = kr
	}
	if m.first.IsZero() && len(m.last) > 0 {
		m.first = time.Now()
		oldestHeld.Store(m.first.UnixNano())
	}
}

func rejBytes(r *Rejected) int { return len(r.Payload) + len(r.Key) + len(r.Reason) + 96 }

// rowBytes is about what a row holds in memory.
func rowBytes(r *Row) int {
	return 160 + len(r.Payload) + len(r.Key) + len(r.Type) + len(r.Topic) + len(r.RequestID) + len(r.OrderID) + len(r.OrderCode) + len(r.CustomerID) +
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
	owner    map[topicPartition]uint64 // the assignment each partition was owned under when taken
	skipped  map[string]int            // topic → tombstones
}

// take copies the batch, or only the partitions of only (nil = all).
func (m *member) take(only map[topicPartition]bool) snapshot {
	s := snapshot{last: map[topicPartition]*kgo.Record{}, owner: map[topicPartition]uint64{}, skipped: map[string]int{}}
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
			s.owner[t] = m.owned[t]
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
		bytes += rejBytes(&m.rejected[i])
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
		oldestHeld.Store(0)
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
		// a partition lost (or lost and assigned again) meanwhile is stored (harmless) and not committed
		if o := m.owned[t]; o != 0 && o == s.owner[t] {
			commits = append(commits, r)
		}
	}
	m.drop(upTo)
	if n := len(s.rows); n > 0 {
		last := s.rows[n-1] // a copy: a pointer into s.rows would keep the whole batch alive
		m.proof = &last
	}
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
		class := s.rejected[i].Class
		if class == "" {
			class = "other"
		}
		rowsRejected.WithLabelValues(s.rejected[i].Topic, class).Inc()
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
//
// A failed insert is an outage unless its error is about the content of a row (rowLevel): an outage is
// retried for ever and never rejects or commits anything. A row-level error from the events insert starts,
// after IsolateAfter of them in a row, the search for the refused rows (isolate; when a search stopped at its
// budget with rows proven, the next row-level error starts the next search); one from the rejected
// insert makes the rejected rows of the batch minimal, once.
func (m *member) flush(ctx context.Context) bool {
	var failingSince, lastAlert time.Time
	rowTries, minimal := 0, false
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
		if failingSince.IsZero() {
			failingSince = time.Now()
		}
		table, code, row := rowLevel(err)
		switch {
		case row && table == "rejected" && !minimal:
			minimal = true
			m.minimalRejected(code, err)
			continue
		case row && table == "events":
			if rowTries++; rowTries >= m.cfg.IsolateAfter && m.isolate(ctx) {
				// the rows proven refused are in rejected now: the next try stores the batch, or, when it
				// holds more of them than one search may settle, fails again and is searched again at once
				// (every search that comes back true moved at least one row)
				rowTries = m.cfg.IsolateAfter - 1
				continue
			}
		default:
			rowTries = 0
		}
		wait := m.cfg.Backoff[min(try-1, len(m.cfg.Backoff)-1)]
		n, b := m.held()
		if try <= 3 || try%8 == 0 { // the first tries, then one line in eight: an outage of hours must not flood the log
			m.log.Warn("insert failed, retrying; offsets not committed", "records", n, "bytes", b, "try", try, "row_level", row,
				"retry_in", wait.String(), "err", err.Error())
		}
		if since := time.Since(failingSince); since >= m.cfg.StuckAfter && time.Since(lastAlert) >= time.Minute {
			lastAlert = time.Now()
			m.log.Error("eventlog cannot store its batch", "alert", "P2", "for", since.Round(time.Second).String(), "records", n,
				"tries", try, "err", err.Error())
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

// maxRefusedPayload caps the payload kept with a row the store refused: the whole masked payload in practice
// (a Kafka record is at most ~1 MB), so that it can be replayed by hand.
const maxRefusedPayload = 1 << 20

// maxProbes is the hard cap of the inserts of one search.
const maxProbes = 1024

// isolate finds the rows of the batch that the store refuses and moves them to rejected, so that one row
// cannot hold the member for ever. It is called only after row-level errors, and it never trusts a single
// failure:
//
//   - the batch is halved until a failing row stands alone (a half is not probed when its sibling passed: the
//     failure is in it), and that row is settled at once, before the search goes on;
//   - a row is moved only when it fails alone TWICE with the same row-level code, and between the two an
//     insert INTO EVENTS succeeded: the last row an acknowledged events insert of this member stored (a flush
//     or a probe of this search), stored again (the table collapses the copy). Only that proves that events
//     takes rows at that moment: an insert into rejected says nothing about events (a column type that
//     changed under a rolling deploy, a new CONSTRAINT refuse every row, and none of them is a bad row);
//   - no such row yet (a member that never stored one), or the proof fails for whatever reason: nothing more
//     is moved, the caller retries with back-off as for an outage;
//   - any error that is not row-level, or a different code the second time: the search stops;
//   - at most 2·log2(n)+16 inserts, plus 2·log2(n)+4 for every row proven refused (finding the next one costs
//     that much), never more than maxProbes, and IsolateBudget of time;
//   - a search that stops early keeps the rows it has proven: they are moved, so every search makes
//     progress and a batch with a few refused rows far apart is settled in a few searches at most;
//   - each probe takes the insert lock on its own and can be cut like any insert: a revoke, a lost partition
//     or a shutdown ends the search at once (and moves nothing: the batch changed under it).
//
// Rows stored by passing probes are stored again by the next insert (the table collapses them). true: at
// least one row was moved.
func (m *member) isolate(ctx context.Context) bool {
	m.mu.Lock()
	rows := append([]Row(nil), m.rows...)
	gen := m.gen
	proof := m.proof
	m.mu.Unlock()
	if len(rows) == 0 {
		return false
	}
	step := 2 * bits.Len(uint(len(rows)))
	budget := step + 16
	deadline := time.Now().Add(m.cfg.IsolateBudget)
	probes := 0
	errAbort := errors.New("abort")
	// probe is one insert into events: nil = stored; errAbort = stop the search; else the row-level code is
	// in code.
	probe := func(part []Row) (code string, err error) {
		left := time.Until(deadline)
		if probes >= budget || left <= 0 {
			return "", errAbort
		}
		probes++
		m.flushMu.Lock()
		defer m.flushMu.Unlock()
		m.mu.Lock()
		if ctx.Err() != nil || m.revoking > 0 || m.gen != gen {
			m.mu.Unlock()
			return "", errAbort
		}
		actx, cancel := context.WithTimeout(ctx, min(m.cfg.InsertTimeout, left))
		m.cancelAttempt, m.interrupted = cancel, false
		m.mu.Unlock()
		ierr := m.cfg.Sink.Insert(actx, part, nil)
		cancel()
		m.mu.Lock()
		m.cancelAttempt = nil
		interrupted := m.interrupted
		if ierr == nil {
			last := part[len(part)-1]
			proof = &last
			m.proof = proof
		}
		m.mu.Unlock()
		if ierr == nil {
			return "", nil
		}
		if _, c, ok := rowLevel(ierr); ok && !interrupted {
			return c, ierr
		}
		return "", errAbort
	}

	type candidate struct {
		i    int
		code string // of its first failure alone ("" when inferred from its sibling)
		text string
	}
	var bad, unproven []candidate
	// settle decides about a row that stands alone. false: stop the search.
	settle := func(c candidate) bool {
		if c.code == "" { // first failure alone
			code, err := probe(rows[c.i : c.i+1])
			if err == nil {
				return true // it stores: not this row
			}
			if errors.Is(err, errAbort) {
				return false
			}
			c.code, c.text = code, err.Error()
		}
		if proof == nil { // nothing of this member is in events yet: settled when a probe has stored a row
			unproven = append(unproven, c)
			return true
		}
		// the proof: events takes a row it took before
		if _, err := probe([]Row{*proof}); err != nil {
			return false
		}
		// second failure alone, same code
		code, err := probe(rows[c.i : c.i+1])
		if err == nil {
			m.log.Warn("a row the store refused once was stored on the second try: not rejected", "topic", rows[c.i].Topic,
				"partition", rows[c.i].Partition, "offset", rows[c.i].Offset)
			return true
		}
		if errors.Is(err, errAbort) || code != c.code {
			return false
		}
		bad = append(bad, c)
		budget = min(budget+step+4, maxProbes)
		return true
	}
	aborted := false
	// search(lo, hi, failed): failed = the range is known to hold a refused row without having been probed
	var search func(lo, hi int, failed bool) bool
	search = func(lo, hi int, failed bool) (hadFailure bool) {
		if aborted || lo >= hi {
			return false
		}
		var code, text string
		if !failed {
			c, err := probe(rows[lo:hi])
			if err == nil {
				return false
			}
			if errors.Is(err, errAbort) {
				aborted = true
				return false
			}
			code, text = c, err.Error()
		}
		if hi-lo == 1 {
			if !settle(candidate{lo, code, text}) {
				aborted = true
			}
			return true
		}
		mid := lo + (hi-lo)/2
		leftFailed := search(lo, mid, false)
		if aborted {
			return true
		}
		search(mid, hi, !leftFailed)
		return true
	}
	search(0, len(rows), true) // the caller's insert of the whole batch has just failed
	if !aborted && proof != nil {
		// rows that stood alone before any probe had stored one
		todo := unproven
		unproven = nil
		for _, c := range todo {
			if !settle(c) {
				break
			}
		}
	}
	if len(bad) == 0 {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gen != gen {
		return false
	}
	type at struct {
		t topicPartition
		o int64
	}
	isBad := make(map[at]candidate, len(bad))
	for _, c := range bad {
		isBad[at{topicPartition{rows[c.i].Topic, rows[c.i].Partition}, rows[c.i].Offset}] = c
	}
	kept := m.rows[:0]
	for i := range m.rows {
		r := m.rows[i]
		c, found := isBad[at{topicPartition{r.Topic, r.Partition}, r.Offset}]
		if !found {
			kept = append(kept, r)
			continue
		}
		rej := refused(&r, c.code, c.text)
		m.rejected = append(m.rejected, *rej)
		m.bytes += rejBytes(rej) - rowBytes(&r)
		m.log.Error("row refused by the store, moved to rejected", "topic", r.Topic, "partition", r.Partition, "offset", r.Offset,
			"type", r.Type, "code", c.code, "err", rej.Reason)
	}
	clear(m.rows[len(kept):])
	m.rows = kept
	return true
}

// refused is the rejected record of a row the store refused: the Kafka key, the whole masked payload and the
// store's error (code and text, addresses masked), enough to fix the cause and replay the record by hand.
func refused(r *Row, code, text string) *Rejected {
	text = pii.Text(strings.ToValidUTF8(text, "?"))
	if len(text) > 600 {
		text = text[:600]
	}
	ts := r.TS
	if !inRange(ts) {
		ts = time.Unix(0, 0).UTC()
	}
	payload := r.Payload
	if len(payload) > maxRefusedPayload {
		payload = strings.ToValidUTF8(payload[:maxRefusedPayload], "")
	}
	typ, reason := r.Type, "store refused the row ("+code+"): "+text
	if r.Topic == kafkax.AuditTopic {
		// as a record rejected at decoding: audit.<kind>, which the TTL of rejected is keyed on (a refused
		// gateway row is kept the long time, not the short one); the row's own type goes into the reason
		typ, reason = "audit."+r.Source, reason+" [type "+r.Type+"]"
	}
	return &Rejected{TS: ts, Topic: r.Topic, Partition: r.Partition, Offset: r.Offset, Key: r.Key, Type: typ,
		Reason: reason, Payload: payload, Class: "store_refused"}
}

// minimalRejected runs when the store refused a row of the rejected insert itself: every rejected record of
// the batch is reduced to what cannot be refused (topic, partition, offset, a time in range, an ASCII reason;
// key, type and payload left out), so that the record that explains a problem cannot become one. The records
// are still on Kafka.
func (m *member) minimalRejected(code string, cause error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.rejected {
		r := &m.rejected[i]
		reason := []byte(r.Reason)
		for j, c := range reason {
			if c < 0x20 || c > 0x7e {
				reason[j] = '?'
			}
		}
		if len(reason) > 200 {
			reason = reason[:200]
		}
		if !inRange(r.TS) {
			r.TS = time.Unix(0, 0).UTC()
		}
		r.Key, r.Type, r.Payload = "", "", ""
		r.Reason = string(reason) + " [key, type and payload omitted: the store refused the full rejected row, " + code + "]"
		r.Class = "payload_omitted"
	}
	m.log.Error("the store refused a rejected row; the batch's rejected rows are stored without key, type and payload",
		"rows", len(m.rejected), "code", code, "err", cause.Error())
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

// lose: the partitions already belong to another member (the session expired): an insert in flight is cut
// (as in revoke: it must not end, and commit, after the partition came back under a new assignment), what
// is held for them is dropped, nothing is stored or committed for them from now on.
func (m *member) lose(ts []topicPartition) {
	m.mu.Lock()
	m.interrupted = true
	if m.cancelAttempt != nil {
		m.cancelAttempt()
	}
	m.mu.Unlock()
	m.forget(ts)
}

func (m *member) forget(ts []topicPartition) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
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
