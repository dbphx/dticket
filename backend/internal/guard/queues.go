package guard

// Per-event waiting rooms: which queue an order belongs to. The guard peeks the order body for its showId,
// maps the show to its event (cached), resolves the event's queue (the event queue while it has a live
// session, else main: wrpg.ResolveQueue, cached), and runs the checks with that queue's parts.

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

	"github.com/dticket/backend/internal/wr/core"
	wrpg "github.com/dticket/backend/internal/wr/pg"
)

const (
	// maxPeekBody: the guard reads at most this much of the order body for its showId.
	maxPeekBody = 16 << 10
	// maxQueueCacheEntries bounds the show → event and event → queue caches each.
	maxQueueCacheEntries = 10_000
)

// peekShowID returns the order body's showId (canonical lower-case uuid), "" when the body is absent,
// over maxPeekBody, not JSON, or has no uuid showId. r.Body is restored so the handler reads it unchanged.
func peekShowID(r *http.Request) string {
	if r.Body == nil || r.Body == http.NoBody {
		return ""
	}
	orig := r.Body
	buf, err := io.ReadAll(io.LimitReader(orig, maxPeekBody+1))
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(buf), orig), orig}
	if err != nil || len(buf) > maxPeekBody {
		return ""
	}
	var v struct {
		ShowID string `json:"showId"`
	}
	if json.Unmarshal(buf, &v) != nil {
		return ""
	}
	id, err := uuid.Parse(v.ShowID)
	if err != nil {
		return ""
	}
	return id.String()
}

// showEvent is a show's event ("" = unknown show).
type showEvent struct{ EventID, Slug string }

// target is the queue a request is checked against, and the event it was resolved from ("" = none).
type target struct {
	qid string
	ev  showEvent
}

type queueResolver struct {
	pool     *pgxpool.Pool
	repo     *wrpg.Repo
	fallback string
	shows    *ttlCache[showEvent]
	queues   *ttlCache[string]
}

func newQueueResolver(pool *pgxpool.Pool, fallback string, now func() time.Time, showTTL, queueTTL time.Duration) *queueResolver {
	return &queueResolver{pool: pool, repo: wrpg.NewRepo(pool), fallback: fallback,
		shows:  newTTLCache[showEvent](showTTL, maxQueueCacheEntries, now),
		queues: newTTLCache[string](queueTTL, maxQueueCacheEntries, now)}
}

// target: no readable showId → the fallback queue (main), as before per-event queues. Errors only when PG
// fails with nothing cached for the key (the caller answers INVENTORY_BUSY).
func (q *queueResolver) target(ctx context.Context, r *http.Request) (target, error) {
	showID := peekShowID(r)
	if showID == "" || q.pool == nil {
		return target{qid: q.fallback}, nil
	}
	ev, err := q.shows.get(ctx, showID, func(ctx context.Context) (showEvent, error) {
		var s showEvent
		err := q.pool.QueryRow(ctx, `SELECT s.event_id::text, e.slug FROM show s JOIN event e ON e.id = s.event_id
			WHERE s.id = $1`, showID).Scan(&s.EventID, &s.Slug)
		if errors.Is(err, pgx.ErrNoRows) {
			return showEvent{}, nil // cached too: an unknown show is answered from the cache like a known one
		}
		return s, err
	})
	if err != nil {
		return target{}, err
	}
	if ev.EventID == "" {
		return target{qid: q.fallback}, nil
	}
	qid, err := q.queues.get(ctx, ev.EventID, func(ctx context.Context) (string, error) {
		qid, _, err := q.repo.ResolveQueue(ctx, ev.EventID)
		return qid, err
	})
	if err != nil {
		return target{}, err
	}
	if qid != ev.EventID || !core.ValidQid(qid) {
		qid = q.fallback // main, live or off: main's state decides as before
	}
	return target{qid: qid, ev: ev}, nil
}

// ---------- bounded TTL cache ----------

// ttlCache: an LRU of at most max entries, each fresh for ttl. A cold key is loaded once for all its
// concurrent callers; a failed load serves the last value of the key (however old) when there is one.
type ttlCache[V any] struct {
	ttl time.Duration
	max int
	now func() time.Time

	mu      sync.Mutex
	ll      *list.List
	items   map[string]*list.Element
	flights map[string]*call[V]
}

type ttlEntry[V any] struct {
	key string
	v   V
	at  time.Time
}

func newTTLCache[V any](ttl time.Duration, max int, now func() time.Time) *ttlCache[V] {
	return &ttlCache[V]{ttl: ttl, max: max, now: now, ll: list.New(), items: map[string]*list.Element{},
		flights: map[string]*call[V]{}}
}

func (c *ttlCache[V]) get(ctx context.Context, key string, load func(context.Context) (V, error)) (V, error) {
	now := c.now()
	c.mu.Lock()
	if el, ok := c.items[key]; ok {
		if e := el.Value.(*ttlEntry[V]); now.Sub(e.at) < c.ttl {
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
				v, err = el.Value.(*ttlEntry[V]).v, nil // stale beats nothing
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
	if el, ok := c.items[key]; ok {
		e := el.Value.(*ttlEntry[V])
		e.v, e.at = v, at
		c.ll.MoveToFront(el)
		return
	}
	c.items[key] = c.ll.PushFront(&ttlEntry[V]{key: key, v: v, at: at})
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
