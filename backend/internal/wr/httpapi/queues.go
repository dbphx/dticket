package httpapi

// Per-event waiting rooms: queue-http serves any live queue. A request names its queue with `q` (default
// main); each live queue gets a service bundle (queue service + status) on its own store and restorer, built
// on first use and cached while the queue stays live. The ticket writer (keyed by session id) and the flag recorder (keys passed per call, hits
// keyed by session) are shared by every queue.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

// snapshotMs: the live-queue snapshot is refreshed at most once a second (one PG query for the process).
const snapshotMs = 1_000

// queueBundle is everything bound to one queue.
type queueBundle struct {
	qid    string
	svc    *QueueService
	status *StatusService
}

type resolved struct {
	qid   string
	live  bool
	known bool // false = PG has not answered yet
}

// liveSnapshot: every queue with a non-ENDED session → its prequeue_at.
type liveSnapshot struct {
	at     int64
	ok     bool // loaded at least once
	queues map[string]time.Time
}

// queueSet hands out the bundle of main and of each live queue. A queue id that is not live gets no bundle,
// store, Redis key or PG query: the routes answer OFF for it. Bundles of queues that left the snapshot are
// dropped (main is kept).
type queueSet struct {
	base  Deps
	repo  *DeadlineRepo
	log   *slog.Logger
	flags *FlagRecorder
	main  *queueBundle

	mu sync.Mutex
	m  map[string]*queueBundle

	smu       sync.Mutex
	snap      liveSnapshot
	refreshMu sync.Mutex

	// absent: queues a fresh lookup did not find although their cfg is live → until (ms)
	amu    sync.Mutex
	absent map[string]int64
}

func newQueueSet(d Deps, repo *DeadlineRepo, flags *FlagRecorder, log *slog.Logger) *queueSet {
	q := &queueSet{base: d, repo: repo, log: log, flags: flags, m: map[string]*queueBundle{}}
	q.main = q.build(d)
	q.m[d.Qid] = q.main
	return q
}

func (q *queueSet) build(d Deps) *queueBundle {
	return &queueBundle{qid: d.Qid, svc: newQueueService(d, q.flags, q.log), status: newStatusService(d, q.log)}
}

// get is the bundle of qid; the caller has checked that qid is main or live.
func (q *queueSet) get(qid string) *queueBundle {
	q.mu.Lock()
	defer q.mu.Unlock()
	if b, ok := q.m[qid]; ok {
		return b
	}
	d := q.base
	st := store.New(q.base.Redis, qid)
	d.Qid, d.Store, d.Restorer = qid, st, q.restorerFor(qid, st)
	b := q.build(d)
	q.m[qid] = b
	return b
}

// bundles is how many queues have a bundle (tests).
func (q *queueSet) bundles() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.m)
}

// snapshot is the live-queue snapshot, refreshed at most once a second. While one caller refreshes, the
// others use the previous snapshot (only the very first load waits). A failed refresh keeps the previous
// snapshot and is retried a second later. ok=false: PG has never answered.
func (q *queueSet) snapshot(ctx context.Context, now int64) (map[string]time.Time, bool) {
	return q.snapshotWithin(ctx, now, now-snapshotMs+1, false)
}

// snapshotWithin is a snapshot taken at or after minAt (ms). wait = false: while another caller refreshes,
// use the previous snapshot; wait = true: wait for that refresh, and refresh again if it is still older than
// minAt (a forced lookup, queueFor: concurrent callers share one refresh).
func (q *queueSet) snapshotWithin(ctx context.Context, now, minAt int64, wait bool) (map[string]time.Time, bool) {
	q.smu.Lock()
	s := q.snap
	q.smu.Unlock()
	if s.ok && s.at >= minAt {
		return s.queues, true
	}
	if !q.refreshMu.TryLock() {
		if s.ok && !wait {
			return s.queues, true
		}
		q.refreshMu.Lock()
	}
	defer q.refreshMu.Unlock()
	q.smu.Lock()
	s = q.snap
	q.smu.Unlock()
	if (s.ok || s.at > 0) && s.at >= minAt {
		return s.queues, s.ok
	}
	rows, err := q.repo.LiveQueueSessions(ctx)
	if err != nil {
		q.log.Warn("live-queue snapshot: PG lookup failed; keeping the previous one", "err", err.Error())
		q.smu.Lock()
		q.snap.at = now
		s = q.snap
		q.smu.Unlock()
		return s.queues, s.ok
	}
	live := make(map[string]time.Time, len(rows))
	for _, r := range rows {
		if core.ValidQid(r.Qid) { // never build keys from a queue id PG should not hold
			live[r.Qid] = r.PrequeueAt
		}
	}
	q.smu.Lock()
	q.snap = liveSnapshot{at: now, ok: true, queues: live}
	q.smu.Unlock()
	q.mu.Lock()
	for qid := range q.m {
		if _, ok := live[qid]; !ok && qid != q.base.Qid {
			delete(q.m, qid)
		}
	}
	q.mu.Unlock()
	return live, true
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

// parseQ reads `q`: "" = absent (the default queue). An invalid value never reaches a Redis key.
func parseQ(r *http.Request) (string, error) {
	vs, ok := r.URL.Query()["q"]
	if !ok {
		return "", nil
	}
	if len(vs) != 1 || !core.ValidQid(vs[0]) {
		return "", queueInvalid()
	}
	return vs[0], nil
}

// queueOf is the request's queue bundle; nil (no error) = a queue that is not live: the caller answers OFF.
// PG never answered about live queues → 503 for any queue but the default one.
func (s *Server) queueOf(ctx context.Context, r *http.Request) (*queueBundle, error) {
	qid, err := parseQ(r)
	if err != nil {
		return nil, err
	}
	return s.queueFor(ctx, qid)
}

// queueFor is queueOf for a parsed qid ("" = the default queue).
func (s *Server) queueFor(ctx context.Context, qid string) (*queueBundle, error) {
	if qid == "" || qid == s.d.Qid {
		return s.queues.main, nil
	}
	live, ok := s.queues.snapshot(ctx, nowMs())
	if !ok {
		return nil, recovering()
	}
	if _, in := live[qid]; !in {
		// GO-API-124 F5: the snapshot may predate the queue (up to 1 s, more while a refresh is in flight). A
		// queue whose Redis cfg is live (its controller writes cfg after PG has the session) is looked up again
		// in a snapshot taken after this check; callers waiting together share one refresh. A random queue id
		// costs one Redis read, never a PG query.
		if s.queues.knownAbsent(qid) || !s.queues.cfgLive(ctx, qid) {
			return nil, nil
		}
		if live, ok = s.queues.snapshotWithin(ctx, nowMs(), nowMs(), true); !ok {
			return nil, recovering()
		}
		if _, in := live[qid]; !in {
			s.queues.markAbsent(qid)
			return nil, nil
		}
	}
	return s.queues.get(qid), nil
}

// absentForMs: a queue whose live cfg a fresh lookup did not find in PG (ended there, the controller not caught
// up yet) is not looked up again for this long (review round 1: one PG query a second, not one per request).
const absentForMs = 1_000

func (q *queueSet) knownAbsent(qid string) bool {
	q.amu.Lock()
	defer q.amu.Unlock()
	until, ok := q.absent[qid]
	if ok && nowMs() >= until {
		delete(q.absent, qid)
		return false
	}
	return ok
}

func (q *queueSet) markAbsent(qid string) {
	q.amu.Lock()
	defer q.amu.Unlock()
	if q.absent == nil {
		q.absent = map[string]int64{}
	}
	for id, until := range q.absent { // keep it small: drop the expired ones
		if nowMs() >= until {
			delete(q.absent, id)
		}
	}
	q.absent[qid] = nowMs() + absentForMs
}

// cfgLive: qid's Redis cfg holds a state other than OFF (a Redis error counts as not live: the snapshot stays
// the authority).
func (q *queueSet) cfgLive(ctx context.Context, qid string) bool {
	st, err := q.base.Redis.HGet(ctx, core.NewKeys(qid).Cfg, "state").Result()
	return err == nil && st != "" && st != string(core.StateOff)
}

// statusQuery reads /status's query from the raw string, not URL.Query(): the edge caches /status under
// $arg_q/$arg_event, whose names match in any case and whose values are not decoded, so a 200 is answered
// only for the one canonical spelling of each key — "" (main), `q=<qid>` or `event=<lower-case uuid>`, no
// other parameter, no %-encoding, no duplicate. Anything else is WR_QUEUE_INVALID (no-store, never cached).
func statusQuery(raw string) (q, event string, err error) {
	switch {
	case raw == "":
		return "", "", nil
	case strings.HasPrefix(raw, "q="):
		if v := raw[len("q="):]; core.ValidQid(v) {
			return v, "", nil
		}
	case strings.HasPrefix(raw, "event="):
		if v := raw[len("event="):]; v != core.MainQid && core.ValidQid(v) {
			return "", v, nil
		}
	}
	return "", "", queueInvalid()
}

// resolve is Resolve(event) answered from the snapshot: the event's queue while it has a non-ENDED
// session (its gate is on) — live once its prequeue_at has come (pg.Repo.ResolveQueue's rule), and also
// while it is only scheduled: the guard refuses E's orders until then (SALES_CLOSED QUEUE_NOT_OPEN), so
// the page shows E's own status (OFF with opensAt). Else not live (the gate is off: the buyer goes
// straight to the checkout); main is never consulted for an event.
func (q *queueSet) resolve(ctx context.Context, event string, now int64) resolved {
	live, ok := q.snapshot(ctx, now)
	if !ok {
		return resolved{}
	}
	if _, in := live[event]; in && event != core.MainQid {
		return resolved{qid: event, live: true, known: true}
	}
	return resolved{known: true}
}

// publishFailover writes the event to every live queue (LiveQueues ∪ main): a Redis failover hits them
// all. PG down: main plus the last snapshot. All are tried; the first error is returned.
func (q *queueSet) publishFailover(ctx context.Context, ev adapters.RedisEvent) error {
	var qids []string
	rows, err := q.repo.LiveQueueSessions(ctx)
	if err != nil {
		q.log.Warn("redis event: PG live-queue lookup failed; using the last snapshot", "err", err.Error())
		q.smu.Lock()
		for k := range q.snap.queues {
			qids = append(qids, k)
		}
		q.smu.Unlock()
	}
	for _, r := range rows {
		qids = append(qids, r.Qid)
	}
	seen := map[string]bool{q.base.Qid: true}
	first := q.main.svc.d.Store.PublishFailoverEvent(ctx, ev)
	for _, qid := range append([]string{core.MainQid}, qids...) {
		if seen[qid] || !core.ValidQid(qid) {
			continue
		}
		seen[qid] = true
		if err := store.New(q.base.Redis, qid).PublishFailoverEvent(ctx, ev); err != nil && first == nil {
			first = err
		}
	}
	return first
}
