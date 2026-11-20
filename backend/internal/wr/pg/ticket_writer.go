package pg

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	ticketChunk          = 5000
	defaultFlushInterval = time.Second
	defaultMaxBuffer     = 500_000
	defaultFlushTimeout  = 3 * time.Second
)

// ErrBufferFull is returned by Enqueue when the buffer holds maxBuffer rows (the HTTP layer maps it to 503).
var ErrBufferFull = errors.New("TicketWriter buffer full")

type ticketUpserter interface {
	UpsertTicketsSync(ctx context.Context, sessionID string, rows []TicketRow) error
}

type buffered struct {
	row TicketRow
	// since is the wall-clock ms the oldest still-unflushed version of this row was enqueued.
	since int64
}

// WriterOption tunes a TicketWriter (defaults are the TS constants).
type WriterOption func(*TicketWriter)

func WithInterval(d time.Duration) WriterOption { return func(w *TicketWriter) { w.interval = d } }

// WithFlushTimeout bounds each chunk upsert (TS: the http pool's 3 s query_timeout).
func WithFlushTimeout(d time.Duration) WriterOption {
	return func(w *TicketWriter) { w.flushTimeout = d }
}
func WithMaxBuffer(n int) WriterOption { return func(w *TicketWriter) { w.maxBuffer = n } }

// TicketWriter batches ticket upserts to PG. It keeps rows in memory while PG is down and retries on the
// next interval. Safe for concurrent use.
type TicketWriter struct {
	up           ticketUpserter
	log          *slog.Logger
	interval     time.Duration
	maxBuffer    int
	flushTimeout time.Duration

	mu    sync.Mutex // guards buf, count
	buf   map[string]map[string]buffered
	count int

	flushMu sync.Mutex // serialises flushes

	loopMu sync.Mutex // guards cancel, done
	cancel context.CancelFunc
	done   chan struct{}
}

func NewTicketWriter(repo *Repo, log *slog.Logger, opts ...WriterOption) *TicketWriter {
	return newTicketWriter(repo, log, opts...)
}

func newTicketWriter(up ticketUpserter, log *slog.Logger, opts ...WriterOption) *TicketWriter {
	if log == nil {
		log = slog.Default()
	}
	w := &TicketWriter{up: up, log: log, interval: defaultFlushInterval, maxBuffer: defaultMaxBuffer, flushTimeout: defaultFlushTimeout,
		buf: map[string]map[string]buffered{}}
	for _, o := range opts {
		o(w)
	}
	return w
}

// Enqueue buffers a row; it returns ErrBufferFull (wrapped) when the buffer is full.
func (w *TicketWriter) Enqueue(sessionID string, row TicketRow) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.put(sessionID, row, time.Now().UnixMilli(), true, false)
}

func (w *TicketWriter) Size() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.count
}

// put requires w.mu.
func (w *TicketWriter) put(sessionID string, row TicketRow, since int64, enforceMax, incomingIsOlder bool) error {
	m := w.buf[sessionID]
	if m == nil {
		m = map[string]buffered{}
		w.buf[sessionID] = m
	}
	cur, ok := m[row.CustomerID]
	if !ok {
		if enforceMax && w.count >= w.maxBuffer {
			return fmt.Errorf("%w (%d)", ErrBufferFull, w.maxBuffer)
		}
		m[row.CustomerID] = buffered{row: row, since: since}
		w.count++
		return nil
	}
	// Newest UpdatedAt wins; on a tie the later arrival wins, except a restored (older) snapshot, which never
	// beats what is buffered. The oldest enqueue time is kept for lag.
	keep := cur.row
	if row.UpdatedAt.After(cur.row.UpdatedAt) || (row.UpdatedAt.Equal(cur.row.UpdatedAt) && !incomingIsOlder) {
		keep = row
	}
	m[row.CustomerID] = buffered{row: keep, since: min(cur.since, since)}
	return nil
}

// LagMs is the age in ms of the oldest unflushed row (0 when the buffer is empty).
func (w *TicketWriter) LagMs() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	oldest := int64(-1)
	for _, m := range w.buf {
		for _, b := range m {
			if oldest < 0 || b.since < oldest {
				oldest = b.since
			}
		}
	}
	if oldest < 0 {
		return 0
	}
	return time.Now().UnixMilli() - oldest
}

// Flush writes everything buffered; calls are serialised. On failure the error is logged and returned and
// the unflushed rows are kept for the next flush.
func (w *TicketWriter) Flush(ctx context.Context) error {
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	return w.doFlush(ctx)
}

func (w *TicketWriter) doFlush(ctx context.Context) error {
	w.mu.Lock()
	if w.count == 0 {
		w.mu.Unlock()
		return nil
	}
	snap := w.buf
	w.buf = map[string]map[string]buffered{}
	w.count = 0
	w.mu.Unlock()

	var firstErr error
	for sessionID, m := range snap {
		items := make([]buffered, 0, len(m))
		for _, b := range m {
			items = append(items, b)
		}
		// I5: chunks in customer_id order (UpsertTicketsSync sorts within a chunk too)
		slices.SortFunc(items, func(a, b buffered) int { return strings.Compare(a.row.CustomerID, b.row.CustomerID) })
		for i := 0; i < len(items); i += ticketChunk {
			if firstErr != nil {
				w.restore(sessionID, items[i:])
				break
			}
			chunk := items[i:min(i+ticketChunk, len(items))]
			rows := make([]TicketRow, len(chunk))
			for j, b := range chunk {
				rows[j] = b.row
			}
			uctx, cancel := context.WithTimeout(ctx, w.flushTimeout)
			err := w.up.UpsertTicketsSync(uctx, sessionID, rows)
			cancel()
			if err != nil {
				firstErr = err
				w.log.Error("TicketWriter flush failed", "err", err)
				w.restore(sessionID, items[i:])
				break
			}
		}
	}
	return firstErr
}

// restore puts unflushed rows back, merged with anything enqueued meanwhile (latest wins).
func (w *TicketWriter) restore(sessionID string, items []buffered) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, b := range items {
		_ = w.put(sessionID, b.row, b.since, false, true)
	}
}

// Start launches the single background flush goroutine (no-op if already started).
func (w *TicketWriter) Start() {
	w.loopMu.Lock()
	defer w.loopMu.Unlock()
	if w.cancel != nil {
		return
	}
	lctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w.cancel, w.done = cancel, done
	go func() {
		defer close(done)
		t := time.NewTicker(w.interval)
		defer t.Stop()
		for {
			select {
			case <-lctx.Done():
				return
			case <-t.C:
				_ = w.Flush(lctx) // errors are logged by doFlush; rows are kept
			}
		}
	}()
}

// Stop ends the background goroutine, waits for it, then flushes once more with ctx.
func (w *TicketWriter) Stop(ctx context.Context) error {
	w.loopMu.Lock()
	cancel, done := w.cancel, w.done
	w.cancel, w.done = nil, nil
	w.loopMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	return w.Flush(ctx)
}
