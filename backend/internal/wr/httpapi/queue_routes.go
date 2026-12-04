package httpapi

import (
	"context"
	"net/http"
	"time"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

// Spec 06 §7.2–7.5 (queue.routes.ts). Order on every route: cfg gate (503 WR_RECOVERING), then the bearer
// token. Origin responses carry `serverTime` (ms), the waiting page's clock source (Task 12 fix); never
// added to /status, which a CDN may serve stale.
//
// Node never cancels a request when the client goes away; neither do these routes: the work runs on
// context.WithoutCancel(r.Context()) (Review Focus #1: a redeem whose client disconnects after the Redis
// reservation still INSERTs + commits, or rolls back, exactly as TS). Every PG call keeps its own 3 s
// deadline (DeadlineRepo) and go-redis its own timeouts, so nothing here can hang.

type joinResponse struct {
	Ticket      string           `json:"ticket"`
	Status      core.EntryStatus `json:"status"`
	Seq         *int64           `json:"seq"`
	Admission   *string          `json:"admission"`
	PollAfterMs int              `json:"pollAfterMs"`
	ServerTime  int64            `json:"serverTime"`
}

type meResponse struct {
	Ticket     string           `json:"ticket"`
	Status     core.EntryStatus `json:"status"`
	Seq        *int64           `json:"seq"`
	Admission  *string          `json:"admission"`
	ServerTime int64            `json:"serverTime"`
}

type redeemResponse struct {
	Admission  string `json:"admission"`
	ExpiresAt  string `json:"expiresAt"`
	ServerTime int64  `json:"serverTime"`
}

// isoMs is Date.prototype.toISOString.
func isoMs(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z") }

func detached(r *http.Request) context.Context { return context.WithoutCancel(r.Context()) }

type cfgAndCaller struct {
	cfg *store.WrCfg
	who Caller
	svc *QueueService
}

// gate is the request's queue (`q`: 400 WR_QUEUE_INVALID, 409 WR_OFF when not live) + requireCfg + authenticate.
func (s *Server) gate(ctx context.Context, r *http.Request) (*cfgAndCaller, error) {
	b, err := s.queueOf(ctx, r)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, wrError(core.ErrOff, nil) // not a live queue
	}
	auditlog.With(ctx, auditlog.KeyQueueID, b.qid)
	cfg, err := b.svc.RequireCfg(ctx)
	if err != nil {
		return nil, err
	}
	who, err := authenticate(ctx, s.d.Adapters.AccessToken, r, s.tp, s.d.TrustCloudfrontHeader)
	if err != nil {
		return nil, err
	}
	return &cfgAndCaller{cfg, who, b.svc}, nil
}

// gateLimited is gate plus the account's limit of route (GO-API-124 F6).
func (s *Server) gateLimited(ctx context.Context, r *http.Request, route string, l Limit) (*cfgAndCaller, error) {
	g, err := s.gate(ctx, r)
	if err != nil {
		return nil, err
	}
	if err := limitAccount(ctx, s.d.Redis, g.svc.k, route, g.who.Cid, l); err != nil {
		return nil, err
	}
	return g, nil
}

func (s *Server) postJoin(w http.ResponseWriter, r *http.Request, body any) {
	ctx := detached(r)
	g, err := s.gate(ctx, r)
	if err != nil {
		writeError(w, err, s.log)
		return
	}
	res, err := g.svc.Join(ctx, g.cfg, g.who, obj(body))
	if err != nil {
		writeError(w, err, s.log)
		return
	}
	w.Header().Add("Set-Cookie", ticketCookie(res.Ticket))
	writeJSON(w, http.StatusOK, joinResponse{res.Ticket, res.Status, res.Seq, res.Admission, res.PollAfterMs, nowMs()})
}

func (s *Server) postRedeem(w http.ResponseWriter, r *http.Request, body any) {
	ctx := detached(r)
	g, err := s.gateLimited(ctx, r, "redeem", s.limits.Redeem)
	if err != nil {
		writeError(w, err, s.log)
		return
	}
	res, err := g.svc.Redeem(ctx, g.cfg, g.who, obj(body))
	if err != nil {
		writeError(w, err, s.log)
		return
	}
	w.Header().Add("Set-Cookie", admissionCookie(res.Admission, float64(res.ExpiresAtMs-nowMs())/1000))
	writeJSON(w, http.StatusOK, redeemResponse{res.Admission, isoMs(res.ExpiresAtMs), nowMs()})
}

func (s *Server) getMe(w http.ResponseWriter, r *http.Request) {
	ctx := detached(r)
	g, err := s.gateLimited(ctx, r, "me", s.limits.Me)
	if err != nil {
		writeError(w, err, s.log)
		return
	}
	tickets := []any{nil, nil}
	if v, ok := cookie(r, "dt_wrt"); ok {
		tickets[0] = v
	}
	if vs := r.Header.Values("X-Queue-Ticket"); len(vs) > 0 {
		tickets[1] = vs[0]
	}
	res, err := g.svc.Me(ctx, g.cfg, g.who, tickets)
	if err != nil {
		writeError(w, err, s.log)
		return
	}
	w.Header().Add("Set-Cookie", ticketCookie(res.Ticket))
	writeJSON(w, http.StatusOK, meResponse{res.Ticket, res.Status, res.Seq, res.Admission, nowMs()})
}

func (s *Server) deleteMe(w http.ResponseWriter, r *http.Request) {
	ctx := detached(r)
	g, err := s.gate(ctx, r)
	if err != nil {
		writeError(w, err, s.log)
		return
	}
	if err := g.svc.Leave(ctx, g.cfg, g.who); err != nil {
		writeError(w, err, s.log)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// postRelease (Task 10): the buyer leaves the checkout; the place goes back at once. 204 whether or not
// there was an admission to release (idempotent); the dt_wr cookie is cleared either way.
func (s *Server) postRelease(w http.ResponseWriter, r *http.Request, _ any) {
	ctx := detached(r)
	g, err := s.gateLimited(ctx, r, "release", s.limits.Release)
	if err != nil {
		writeError(w, err, s.log)
		return
	}
	if _, err := g.svc.Release(ctx, g.cfg, g.who); err != nil {
		writeError(w, err, s.log)
		return
	}
	w.Header().Add("Set-Cookie", admissionCookie("", 0))
	w.WriteHeader(http.StatusNoContent)
}
