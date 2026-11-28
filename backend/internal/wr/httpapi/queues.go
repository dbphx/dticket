package httpapi

// Per-event waiting rooms: queue-http serves any queue. A request names its queue with `q` (default main);
// each queue gets a service bundle (queue service + status) on its own store and restorer, built on first
// use and cached. The ticket writer (keyed by session id) and the flag recorder (keys passed per call, hits
// keyed by session) are shared by every queue.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

const (
	// resolveCacheMs: Resolve(event) is cached ≤ 1 s per event (plan: Global Constraints).
	resolveCacheMs = 1_000
	// resolveCacheMax bounds the per-event cache; past it, expired entries are dropped (then all of them).
	resolveCacheMax = 4_096
)

// queueBundle is everything bound to one queue.
type queueBundle struct {
	qid    string
	svc    *QueueService
	status *StatusService
}

type resolved struct {
	at    int64
	qid   string
	live  bool
	known bool // false = PG could not answer
}

// queueSet hands out the bundle of each valid queue id.
type queueSet struct {
	base   Deps
	repo   *DeadlineRepo
	log    *slog.Logger
	flags  *FlagRecorder
	stores *store.Registry
	main   *queueBundle

	mu sync.Mutex
	m  map[string]*queueBundle

	rmu      sync.Mutex
	resolved map[string]resolved
}

func newQueueSet(d Deps, repo *DeadlineRepo, flags *FlagRecorder, log *slog.Logger) *queueSet {
	q := &queueSet{
		base: d, repo: repo, log: log, flags: flags, m: map[string]*queueBundle{}, resolved: map[string]resolved{},
	}
	if d.Redis != nil {
		q.stores = store.NewRegistry(d.Redis)
	}
	q.main = q.build(d)
	q.m[d.Qid] = q.main
	return q
}

func (q *queueSet) build(d Deps) *queueBundle {
	return &queueBundle{qid: d.Qid, svc: newQueueService(d, q.flags, q.log), status: newStatusService(d, q.log)}
}

// get is the bundle of qid; the caller has validated it (core.ValidQid).
func (q *queueSet) get(qid string) *queueBundle {
	q.mu.Lock()
	defer q.mu.Unlock()
	if b, ok := q.m[qid]; ok {
		return b
	}
	d := q.base
	st := q.stores.For(qid)
	d.Qid, d.Store, d.Restorer = qid, st, q.restorerFor(qid, st)
	b := q.build(d)
	q.m[qid] = b
	return b
}

func (q *queueSet) restorerFor(qid string, st *store.Store) EntryRestorer {
	if q.base.RestorerFor != nil {
		return q.base.RestorerFor(qid, st)
	}
	if q.repo.hasRestorerReads() {
		return controller.NewEntryRestorer(st, q.repo, nil)
	}
	return noRestorer{}
}

// noRestorer: the repo cannot read tickets; a restore answers 503 (never "new customer").
type noRestorer struct{}

func (noRestorer) RestoreEntryFromPG(context.Context, string, string, *int64) (*store.Entry, error) {
	return nil, errors.New("httpapi: no entry restorer for this queue")
}

func queueInvalid() *ApiError { return wrError(core.ErrQueueInvalid, nil) }

// queueOf reads `q` (default main). An invalid value never reaches a Redis key.
func (s *Server) queueOf(r *http.Request) (*queueBundle, error) {
	vs, ok := r.URL.Query()["q"]
	if !ok {
		return s.queues.main, nil // Deps.Qid: main
	}
	if len(vs) != 1 || !core.ValidQid(vs[0]) {
		return nil, queueInvalid()
	}
	return s.queues.get(vs[0]), nil
}

// eventOf reads `event` for /status: "" = absent. An event id is a uuid (any case; lower-cased).
func eventOf(r *http.Request) (string, error) {
	vs, ok := r.URL.Query()["event"]
	if !ok {
		return "", nil
	}
	if len(vs) != 1 || !uuidRe.MatchString(vs[0]) {
		return "", queueInvalid()
	}
	return strings.ToLower(vs[0]), nil
}

// resolve is Resolve(event), cached ≤ 1 s per event (a PG failure too: known=false).
func (q *queueSet) resolve(ctx context.Context, event string, now int64) resolved {
	q.rmu.Lock()
	if r, ok := q.resolved[event]; ok && now-r.at < resolveCacheMs {
		q.rmu.Unlock()
		return r
	}
	q.rmu.Unlock()
	qid, live, err := q.repo.ResolveQueue(ctx, event)
	r := resolved{at: now, qid: qid, live: live, known: true}
	if err != nil {
		q.log.Warn("status: PG queue lookup failed", "err", err.Error())
		r = resolved{at: now}
	} else if live && !core.ValidQid(qid) {
		r = resolved{at: now} // never build keys from a queue id PG should not hold
	}
	q.rmu.Lock()
	if len(q.resolved) >= resolveCacheMax {
		for k, v := range q.resolved {
			if now-v.at >= resolveCacheMs {
				delete(q.resolved, k)
			}
		}
		if len(q.resolved) >= resolveCacheMax {
			q.resolved = map[string]resolved{}
		}
	}
	q.resolved[event] = r
	q.rmu.Unlock()
	return r
}

// publishFailover writes the event to every live queue (LiveQueues ∪ main): a Redis failover hits them
// all. PG down: main plus every queue this process serves. All are tried; the first error is returned.
func (q *queueSet) publishFailover(ctx context.Context, ev adapters.RedisEvent) error {
	qids, err := q.repo.LiveQueues(ctx)
	if err != nil {
		q.log.Warn("redis event: PG live-queue lookup failed; using the queues served here", "err", err.Error())
		q.mu.Lock()
		for k := range q.m {
			qids = append(qids, k)
		}
		q.mu.Unlock()
	}
	seen := map[string]bool{}
	var first error
	for _, qid := range append([]string{core.MainQid}, qids...) {
		if seen[qid] || !core.ValidQid(qid) {
			continue
		}
		seen[qid] = true
		if err := q.get(qid).svc.d.Store.PublishFailoverEvent(ctx, ev); err != nil && first == nil {
			first = err
		}
	}
	return first
}
