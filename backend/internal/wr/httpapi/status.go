package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// StatusCacheControl is the /wr/v1/status Cache-Control (status.routes.ts).
const StatusCacheControl = "public, s-maxage=1, stale-while-revalidate=2, stale-if-error=300"

const (
	sessionCacheMs = 1_000
	statsTTL       = 3_600 * time.Second
)

// StatusService (spec 06 §7.1) serves the controller's prebuilt JSON; OFF only when PG says there is no
// live session.
type StatusService struct {
	d   Deps
	log *slog.Logger
	k   core.Keys

	mu sync.Mutex
	// cache: known=false = PG unreachable (unknown).
	cacheAt  int64
	cacheSet bool
	session  *pg.SessionRow
	known    bool
}

func newStatusService(d Deps, log *slog.Logger) *StatusService {
	return &StatusService{d: d, log: log, k: core.NewKeys(d.Qid)}
}

// Body is the JSON to send, or a 503 WR_RECOVERING (the CDN then serves stale).
func (s *StatusService) Body(ctx context.Context) ([]byte, error) {
	now := nowMs()
	s.countOrigin(ctx, now)
	session, known := s.liveSession(ctx, now)
	if known && session == nil {
		return json.Marshal(controller.BuildOffStatus(now, s.d.Qid))
	}
	var (
		raw  string
		ok   bool
		cfg  *store.WrCfg
		rerr error
		cerr error
		wg   sync.WaitGroup
	)
	wg.Add(2)
	go func() { defer wg.Done(); raw, ok, rerr = s.d.Store.ReadStatus(ctx) }()
	go func() { defer wg.Done(); cfg, cerr = s.d.Store.ReadCfg(ctx) }()
	wg.Wait()
	if rerr != nil || cerr != nil {
		err := rerr
		if err == nil {
			err = cerr
		}
		s.log.Warn("status: Redis read failed", "err", err.Error())
		return nil, recovering()
	}
	// a live session but no status/cfg (Redis lost data, controller not seeded yet), or the cfg of another
	// session: not sure → 503
	if !ok || raw == "" || cfg == nil || cfg.SessionID == "" || (session != nil && cfg.SessionID != session.ID) {
		return nil, recovering()
	}
	return []byte(raw), nil
}

func (s *StatusService) liveSession(ctx context.Context, now int64) (*pg.SessionRow, bool) {
	s.mu.Lock()
	if s.cacheSet && now-s.cacheAt < sessionCacheMs {
		defer s.mu.Unlock()
		return s.session, s.known
	}
	s.mu.Unlock()
	row, err := s.d.Repo.LiveSession(ctx, s.d.Qid)
	known := true
	if err != nil {
		s.log.Warn("status: PG session lookup failed", "err", err.Error())
		row, known = nil, false
	}
	s.mu.Lock()
	s.cacheAt, s.cacheSet, s.session, s.known = now, true, row, known
	s.mu.Unlock()
	return row, known
}

// countOrigin: `statusOrigin` per second (exposed as wr_status_origin_rps). Best effort.
func (s *StatusService) countOrigin(ctx context.Context, now int64) {
	key := s.k.Stats(now / 1000)
	_, err := s.d.Redis.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.HIncrBy(ctx, key, "statusOrigin", 1)
		p.Expire(ctx, key, statsTTL)
		return nil
	})
	if err != nil {
		s.log.Warn("status: origin counter failed", "err", err.Error())
	}
}

// ---------- routes: public, no auth, no cfg gate (§7) ----------

func (s *Server) getStatus(w http.ResponseWriter, r *http.Request) {
	// detached: a dropped client must not cache "PG unknown" for everyone for 1 s
	body, err := s.statusBody(detached(r), r) // fails before any 200 header is set
	if err != nil {
		writeError(w, err, s.log)
		return
	}
	w.Header().Set("Cache-Control", StatusCacheControl)
	writeRawJSON(w, http.StatusOK, body)
}

// statusBody: `q` names the queue; `event` (never with `q`) resolves it: E's status while E's gate is on
// (a session that is not ENDED), else E's own OFF body (qid E, no opensAt), whatever main's state (the gate is off: the
// waiting page and the event page send the buyer straight to the checkout). The body's qid tells the page which `q` to use. The query must be
// canonical (statusQuery): the edge cache key depends on it.
func (s *Server) statusBody(ctx context.Context, r *http.Request) ([]byte, error) {
	q, event, err := statusQuery(r.URL.RawQuery)
	if err != nil {
		return nil, err
	}
	if event == "" {
		b, err := s.queueFor(ctx, q)
		if err != nil {
			return nil, err
		}
		if b == nil { // not a live queue: OFF, pointing at main
			return json.Marshal(controller.BuildOffStatus(nowMs(), core.MainQid))
		}
		return b.status.Body(ctx)
	}
	now := nowMs()
	res := s.queues.resolve(ctx, event, now)
	if !res.known {
		return nil, recovering()
	}
	if !res.live {
		// E's gate is off: E's own OFF (qid E, no opensAt), so the page stays on E's queue and goes straight
		// to the checkout; not main's status, and not counted in main's metrics
		return json.Marshal(controller.BuildOffStatus(now, event))
	}
	return s.queues.get(res.qid).status.Body(ctx)
}

func (s *Server) getJWKS(w http.ResponseWriter, r *http.Request) {
	// one key set for every queue; `q` is still checked like on every /wr/v1 route
	if _, err := parseQ(r); err != nil {
		writeError(w, err, s.log)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=600")
	writeRawJSON(w, http.StatusOK, s.d.Signer.JWKS())
}
