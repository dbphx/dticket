package guard

// Per-event waiting rooms: which queue an order belongs to. The guard peeks the order body for its showId,
// maps the show to its event (cached), resolves the event's queue (cached) and runs the checks with that
// queue's parts. An event is gated only by its own waiting room (its gate): while E has a session that is
// not ENDED the order is checked against E (scheduled, prequeue_at to come → SALES_CLOSED QUEUE_NOT_OPEN);
// with none the order passes without an admission. The site-wide main queue never gates an event's order;
// it decides only an order whose body names no known show (the handler rejects that one anyway).

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/idempotency"
	"github.com/dticket/backend/internal/wr/core"
	wrpg "github.com/dticket/backend/internal/wr/pg"
)

const (
	// maxPeekBody: the guard reads the whole order body the handler may parse (the idempotency
	// middleware's limit, which already buffered it), so the guard and the handler see the same showId.
	maxPeekBody = idempotency.MaxBodyBytes
	// maxQueueCacheEntries bounds the show → event and event → queue caches each.
	maxQueueCacheEntries = 10_000
	// unknownShowCache: "no such show" is cached this long only (a show created just now is found soon).
	unknownShowCache = time.Second
	// maxStale: a failed load serves the key's last value only while it is at most this old.
	maxStale = 30 * time.Second
)

// ErrBodyTooLarge: the order body is over maxPeekBody. Never a fallback to main: Middleware answers
// 413 PAYLOAD_TOO_LARGE (the idempotency middleware's code and shape).
var ErrBodyTooLarge = errors.New("order body too large")

// errBodyUnreadable: reading the order body failed (the guard answers INVENTORY_BUSY).
var errBodyUnreadable = errors.New("order body unreadable")

// peekShowID returns the order body's showId (canonical lower-case uuid), "" when the body is absent,
// not JSON, or has no uuid showId (the handler then rejects it). A body over maxPeekBody →
// ErrBodyTooLarge; a read failure → errBodyUnreadable. r.Body is restored so the handler reads it unchanged.
func peekShowID(r *http.Request) (string, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return "", nil
	}
	orig := r.Body
	buf, err := io.ReadAll(io.LimitReader(orig, maxPeekBody+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(buf), orig), orig}
	if mbe := (*http.MaxBytesError)(nil); errors.As(err, &mbe) || len(buf) > maxPeekBody {
		return "", ErrBodyTooLarge
	}
	if err != nil {
		return "", errBodyUnreadable
	}
	var v struct {
		ShowID string `json:"showId"`
	}
	if json.Unmarshal(buf, &v) != nil {
		return "", nil
	}
	id, err := uuid.Parse(v.ShowID)
	if err != nil {
		return "", nil
	}
	return id.String(), nil
}

// showEvent is a show's event ("" = unknown show).
type showEvent struct{ EventID, Slug string }

// target is the queue a request is checked against, and the event it was resolved from ("" = none).
// notOpen: the event's own queue is scheduled and not open yet; the order is refused, whatever qid says.
// ungated: the event has no gate (no session that is not ENDED); the order passes without an admission.
type target struct {
	qid     string
	ev      showEvent
	notOpen *wrpg.EventQueueSession
	ungated bool
}

// eventQueue is what the queue cache keeps per event: its own queue live, or scheduled (notOpen), or neither.
type eventQueue struct {
	live    bool
	notOpen *wrpg.EventQueueSession
}

type queueResolver struct {
	pool     *pgxpool.Pool
	repo     *wrpg.Repo
	fallback string
	shows    *ttlCache[showEvent]
	queues   *ttlCache[eventQueue]
	// showSQL is the show → (event id, slug) read: commerce's sale projection, or catalog's tables
	showSQL string
}

const (
	// a placeholder event row (a command's, before its first snapshot) has no slug yet: ""
	showFromProjection = `SELECT s.event_id::text, coalesce(e.slug, '') FROM commerce.sale_show s
      JOIN commerce.sale_event e ON e.id = s.event_id WHERE s.id = $1`
	showFromCatalog = `SELECT s.event_id::text, e.slug FROM show s JOIN event e ON e.id = s.event_id WHERE s.id = $1`
)

// fromCatalog makes the resolver read catalog's tables (SALE_STATE_SOURCE=catalog) instead of the projection.
func (q *queueResolver) fromCatalog(on bool) *queueResolver {
	if on {
		q.showSQL = showFromCatalog
	}
	return q
}

func newQueueResolver(pool *pgxpool.Pool, fallback string, now func() time.Time, showTTL, queueTTL time.Duration) *queueResolver {
	return &queueResolver{pool: pool, repo: wrpg.NewRepo(pool), fallback: fallback, showSQL: showFromProjection,
		shows: newTTLCache[showEvent](showTTL, maxQueueCacheEntries, now).withTTL(func(s showEvent) time.Duration {
			if s.EventID == "" {
				return min(unknownShowCache, showTTL)
			}
			return showTTL
		}),
		queues: newTTLCache[eventQueue](queueTTL, maxQueueCacheEntries, now)}
}

// target: no readable showId, or a show that does not exist → the fallback queue (main): not an event's
// order (the handler rejects it). Otherwise the event's own gate only. Errors only when PG fails with
// nothing cached for the key (the caller answers INVENTORY_BUSY).
func (q *queueResolver) target(ctx context.Context, r *http.Request) (target, error) {
	showID, err := peekShowID(r)
	if err != nil {
		return target{}, err
	}
	if showID == "" || q.pool == nil {
		return target{qid: q.fallback}, nil
	}
	ev, err := q.shows.get(ctx, showID, func(ctx context.Context) (showEvent, error) {
		var s showEvent
		err := q.pool.QueryRow(ctx, q.showSQL, showID).Scan(&s.EventID, &s.Slug)
		if errors.Is(err, pgx.ErrNoRows) {
			return showEvent{}, nil // cached too (unknownShowCache): a burst of unknown shows costs one read each
		}
		return s, err
	})
	if err != nil {
		return target{}, err
	}
	if ev.EventID == "" {
		return target{qid: q.fallback}, nil
	}
	eq, err := q.queues.get(ctx, ev.EventID, func(ctx context.Context) (eventQueue, error) {
		s, err := q.repo.EventQueueSession(ctx, ev.EventID)
		if err != nil || s == nil {
			return eventQueue{}, err
		}
		if s.Live {
			return eventQueue{live: true}, nil
		}
		return eventQueue{notOpen: s}, nil
	})
	if err != nil {
		return target{}, err
	}
	if eq.notOpen != nil {
		// E's gate is on but its queue opens later: nobody buys E before it opens
		return target{qid: ev.EventID, ev: ev, notOpen: eq.notOpen}, nil
	}
	if !eq.live || !core.ValidQid(ev.EventID) {
		return target{ev: ev, ungated: true}, nil // E's gate is off: main is never consulted for E
	}
	return target{qid: ev.EventID, ev: ev}, nil
}

// ---------- bounded TTL cache ----------

// ttlCache: an LRU of at most max entries, each fresh for ttl. A cold key is loaded once for all its
// concurrent callers; a failed load serves the last value of the key while it is at most maxStale old,
// else returns the error (the guard fails closed).
type ttlCache[V any] struct {
	ttl    time.Duration
	ttlFor func(V) time.Duration // per value; nil = ttl
	max    int
	now    func() time.Time

	mu      sync.Mutex
	ll      *list.List
	items   map[string]*list.Element
	flights map[string]*call[V]
}

type ttlEntry[V any] struct {
	key string
	v   V
	at  time.Time
	ttl time.Duration
}

func newTTLCache[V any](ttl time.Duration, max int, now func() time.Time) *ttlCache[V] {
	return &ttlCache[V]{ttl: ttl, max: max, now: now, ll: list.New(), items: map[string]*list.Element{},
		flights: map[string]*call[V]{}}
}

// withTTL sets a per-value freshness (e.g. shorter for a negative result).
func (c *ttlCache[V]) withTTL(f func(V) time.Duration) *ttlCache[V] {
	c.ttlFor = f
	return c
}

func (c *ttlCache[V]) get(ctx context.Context, key string, load func(context.Context) (V, error)) (V, error) {
	now := c.now()
	c.mu.Lock()
	if el, ok := c.items[key]; ok {
		if e := el.Value.(*ttlEntry[V]); now.Sub(e.at) < e.ttl {
			c.ll.MoveToFront(el)
			c.mu.Unlock()
			return e.v, nil
		}
	}
	f := c.flights[key]
	if f == nil {
		f = newCall[V]()
		c.flights[key] = f
		go func() {
			lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pgLoadTimeout)
			v, err := load(lctx)
			cancel()
			c.mu.Lock()
			if err == nil {
				c.put(key, v, now)
			} else if el, ok := c.items[key]; ok {
				if e := el.Value.(*ttlEntry[V]); now.Sub(e.at) <= maxStale {
					v, err = e.v, nil // a recent stale value beats nothing
				}
			}
			delete(c.flights, key)
			c.mu.Unlock()
			f.finish(v, err)
		}()
	}
	c.mu.Unlock()
	return f.wait(ctx)
}

// put: caller holds mu.
func (c *ttlCache[V]) put(key string, v V, at time.Time) {
	ttl := c.ttl
	if c.ttlFor != nil {
		ttl = c.ttlFor(v)
	}
	if el, ok := c.items[key]; ok {
		e := el.Value.(*ttlEntry[V])
		e.v, e.at, e.ttl = v, at, ttl
		c.ll.MoveToFront(el)
		return
	}
	c.items[key] = c.ll.PushFront(&ttlEntry[V]{key: key, v: v, at: at, ttl: ttl})
	for c.ll.Len() > c.max {
		old := c.ll.Back()
		c.ll.Remove(old)
		delete(c.items, old.Value.(*ttlEntry[V]).key)
	}
}

func (c *ttlCache[V]) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len()
}
