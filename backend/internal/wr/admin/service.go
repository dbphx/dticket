// Package admin is spec 06 §7.7, the waiting-room admin API:
// sessions, actions, revoke, live stats, flags, report.
//
// DEVIATION (TS controller ruling, Task 10): the spec puts these routes on `api` under
// /v1/admin/waiting-room/*. They are served by queue-http under /admin/v1/waiting-room/* for now; every
// piece of logic lives here (routes.go is a thin adapter) so the service can move to `api` later.
// TODO(spec 04): RBAC (`waiting_room.control`) and 2FA step-up for write actions; StaffAuth only
// identifies the staff member today.
//
// Writes go to PG only (each with its audit_log row, in the same transaction) and bump `updated_at`; the
// controller's version sync applies them to Redis within one tick (state via its leader-gated CAS
// transition, hard_pause via patchCfg). The one Redis write here is revoke's per-customer Lua, which
// touches only that customer's keys and needs no leader.
package admin

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

const (
	minute                = 60_000
	defaultPrequeueLeadMs = 15 * minute // §4.1: prequeueAt = opensAt − 15 min
	rateConfirmRatio      = 0.5         // §7.7: a rate change of more than ±50 % needs confirm=true
	statsWindowS          = 10          // §10.1: per-second gauges are 10 s averages
	// MaxRevoke is the most customers one revoke call takes.
	MaxRevoke = 1_000
	// WriterLagLimitMs is the limit the controller auto-pauses on (§9.2): resuming while it still holds
	// just re-pauses.
	WriterLagLimitMs = 30_000
	listLimit        = 50
)

// Actions are ADMIN_ACTIONS.
var Actions = []string{"open-prequeue", "open", "pause", "hard-pause", "resume", "drain", "end"}

// ReportEvents are the audit_log actions the report lists as brake / pause / recovery events (§11.3).
var ReportEvents = []string{
	"WR_OPENING", "WR_OPENING_RECONCILED", "WR_BRAKE", "WR_AUTO_HARD_PAUSE", "WR_RECOVERY", "WR_OPEN_PREQUEUE", "WR_OPEN", "WR_PAUSE",
	"WR_HARD_PAUSE", "WR_RESUME", "WR_DRAIN", "WR_END", pg.AutoResumeAuditAction,
}

// Error is the TS ApiError the service throws: code + status + optional details (nil = absent).
// The http layer renders it as `{error:{code,message,details}}`.
type Error struct {
	Code    string
	Status  int
	Details any
	// RetryAfterS sets Retry-After (seconds) when not nil.
	RetryAfterS *int
}

func (e *Error) Error() string { return e.Code }

func badRequest(details any) *Error {
	return &Error{Code: "BAD_REQUEST", Status: 400, Details: details}
}
func notFound() *Error            { return &Error{Code: "NOT_FOUND", Status: 404} }
func conflict(details any) *Error { return &Error{Code: "CONFLICT", Status: 409, Details: details} }

func issuesErr(is issues) *Error {
	return badRequest(map[string]any{"issues": []string(is)})
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// Repo is the PG surface the admin uses (*pg.Repo).
type Repo interface {
	Tx(ctx context.Context, fn func(q pg.Querier) error) error
	SessionByID(ctx context.Context, id string) (*pg.SessionRow, error)
	ListSessionsFiltered(ctx context.Context, f pg.SessionFilter, limit int) ([]*pg.SessionRow, error)
	CreateSession(ctx context.Context, s pg.NewSession, c pg.Querier) (*pg.SessionRow, error)
	LockSession(ctx context.Context, c pg.Querier, id string) (*pg.SessionRow, error)
	PatchSession(ctx context.Context, c pg.Querier, id string, set []pg.ColumnValue) (*pg.SessionRow, error)
	ApplyAdminTransition(ctx context.Context, c pg.Querier, t pg.AdminTransition) (*pg.SessionRow, error)
	Audit(ctx context.Context, actor, action, target string, details any, c pg.Querier) error
	Revoke(ctx context.Context, sessionID string, customerIDs []string, reason, by string, audit *pg.Audit) ([]pg.RevokedAdmission, error)
	Flags(ctx context.Context, sessionID string, f pg.FlagFilter, priorityScore int) ([]pg.ScoredFlag, error)
	OpenFlagCount(ctx context.Context, sessionID string) (int, error)
	LockFlag(ctx context.Context, c pg.Querier, flagID, sessionID string) (*string, error)
	DismissFlag(ctx context.Context, c pg.Querier, flagID string) error
	Report(ctx context.Context, sessionID string, events []string) (*pg.ReportRows, error)
	LiveQueues(ctx context.Context) ([]string, error)
	GateEventRow(ctx context.Context, c pg.Querier, eventID string) (*pg.GateEvent, error)
	LiveEventSession(ctx context.Context, c pg.Querier, eventID string, lock bool) (*pg.SessionRow, error)
}

// Store is the Redis surface the admin uses (*store.Store).
type Store interface {
	ReadCfg(ctx context.Context) (*store.WrCfg, error)
	Counters(ctx context.Context) (store.Counters, error)
	PreCount(ctx context.Context) (int64, error)
	StatsWindow(ctx context.Context, fromSec, toSec int64) (map[store.StatsField]int64, error)
	StatsFieldWindow(ctx context.Context, field string, fromSec, toSec int64) (int64, error)
	MaxWriterLagMs(ctx context.Context, nowMs, staleMs int64) (int64, error)
	RevokeCustomer(ctx context.Context, cid string, jtis []store.RevokedJti) error
	RedisTimeMs(ctx context.Context) (int64, error)
	MarkCustomerBlocked(ctx context.Context, cid string) error
	UnmarkCustomerBlocked(ctx context.Context, cid string) error
	Arm(ctx context.Context, epoch int64, sessionID string) error
	Disarm(ctx context.Context, epoch int64, sessionID string) (bool, error)
	// the controller leader's health report (GO-API-136)
	ReadQueueHealth(ctx context.Context) (*store.QueueHealth, error)
}

var (
	_ Repo  = (*pg.Repo)(nil)
	_ Store = (*store.Store)(nil)
)

// Deps is AdminDeps.
type Deps struct {
	Repo Repo
	// Store is the main queue's store (writer lag, the customer blocklist: global, main-keyed). It is also
	// every queue's store when Stores is nil.
	Store Store
	// Stores hands out one Store per queue id; the admin acts on the queue of the session it is asked about.
	Stores *store.Registry
	// Qid "" = "main".
	Qid string
	// Clock is the wall clock (revoke TTLs, live windows, Redis TIME fallback); nil = time.Now.
	Clock  func() time.Time
	Logger *slog.Logger
	// PGTimeout bounds every PG call (the http role's 3 s query timeout); 0 = none.
	PGTimeout time.Duration
	// Customers is identity's customer administration (GRPCCustomers): the block / unblock routes answer 503
	// without it.
	Customers CustomerAdmin
}

// Service is AdminService.
type Service struct {
	repo      Repo
	store     Store
	stores    *store.Registry
	qid       string
	clock     func() time.Time
	log       *slog.Logger
	pgTimeout time.Duration
	customers CustomerAdmin
}

func New(d Deps) *Service {
	s := &Service{repo: d.Repo, store: d.Store, stores: d.Stores, qid: d.Qid, clock: d.Clock, log: d.Logger, pgTimeout: d.PGTimeout,
		customers: d.Customers}
	if s.qid == "" {
		s.qid = "main"
	}
	if s.clock == nil {
		s.clock = time.Now
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	return s
}

// storeFor is the Store of one queue (a session's queue_id); without a registry the one Store.
func (s *Service) storeFor(qid string) Store {
	if s.stores == nil || qid == "" {
		return s.store
	}
	return s.stores.For(qid)
}

// pgCtx is the deadline of one PG call (or transaction).
func (s *Service) pgCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.pgTimeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, s.pgTimeout)
}

func (s *Service) tx(ctx context.Context, fn func(ctx context.Context, q pg.Querier) error) error {
	ctx, cancel := s.pgCtx(ctx)
	defer cancel()
	return s.repo.Tx(ctx, func(q pg.Querier) error { return fn(ctx, q) })
}

func (s *Service) sessionByID(ctx context.Context, id string) (*pg.SessionRow, error) {
	ctx, cancel := s.pgCtx(ctx)
	defer cancel()
	return s.repo.SessionByID(ctx, id)
}

func (s *Service) sessionOr404(ctx context.Context, id string) (*pg.SessionRow, error) {
	if !IsUUID(id) {
		return nil, notFound()
	}
	row, err := s.sessionByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, notFound()
	}
	return row, nil
}

func (s *Service) lockSession(ctx context.Context, c pg.Querier, id string) (*pg.SessionRow, error) {
	if !IsUUID(id) {
		return nil, notFound()
	}
	row, err := s.repo.LockSession(ctx, c, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, notFound()
	}
	return row, nil
}

// ---------- sessions ----------

// ListSessions lists every queue's sessions newest first; eventID "" = all, else only that event's
// (a lower- or upper-case uuid, else 400).
// ListSessions: eventID / queueID "" = any. queueID is a queue id as stored ("main" or a lower-case uuid).
func (s *Service) ListSessions(ctx context.Context, eventID, queueID string) ([]Session, error) {
	var f pg.SessionFilter
	if eventID != "" {
		if !IsUUID(eventID) {
			return nil, issuesErr(issues{"eventId: Invalid uuid"})
		}
		ev := strings.ToLower(eventID)
		f.EventID = &ev
	}
	if queueID != "" {
		if !core.ValidQid(queueID) {
			return nil, issuesErr(issues{"queueId: Invalid queue id"})
		}
		f.QueueID = &queueID
	}
	ctx, cancel := s.pgCtx(ctx)
	defer cancel()
	rows, err := s.repo.ListSessionsFiltered(ctx, f, listLimit)
	if err != nil {
		return nil, err
	}
	out := make([]Session, len(rows))
	for i := range rows {
		out[i] = ToSession(rows[i])
	}
	return out, nil
}

// GetSession is the session and its health block (GO-API-136).
func (s *Service) GetSession(ctx context.Context, id string) (SessionDetail, error) {
	row, err := s.sessionOr404(ctx, id)
	if err != nil {
		return SessionDetail{}, err
	}
	return SessionDetail{Session: ToSession(row), Health: s.health(ctx, row)}, nil
}

// CreateSession: §4.1 defaults; one live session per queue (wrs_one_live → 409); epoch = max + 1.
func (s *Service) CreateSession(ctx context.Context, body map[string]any, staffID string) (Session, error) {
	v, is := parseCreate(body)
	if len(is) > 0 {
		return Session{}, issuesErr(is)
	}
	prequeueAt := v.OpensAt.Add(-defaultPrequeueLeadMs * time.Millisecond)
	if v.PrequeueAt.Set {
		prequeueAt = v.PrequeueAt.Value
	}
	if err := checkSchedule(prequeueAt, v.OpensAt, v.ClosesAt.ptr()); err != nil {
		return Session{}, err
	}
	qid := s.qid
	if v.EventID.Set {
		qid = v.EventID.Value // an event's session runs in that event's own queue
	}
	ns := pg.NewSession{
		PrequeueAt: prequeueAt, OpensAt: v.OpensAt, ClosesAt: v.ClosesAt.ptr(), Rate: v.Rate, CreatedBy: staffID,
		QueueID: qid, Burst: v.Burst.ptr(), MaxActive: v.MaxActive.ptr(), HoldRate: v.HoldRate.ptr(),
		HoldBudget: v.HoldBudget.ptr(), AdmissionTtlS: v.AdmissionTtlS.ptr(), RedeemWindowS: v.RedeemWindowS.ptr(),
		AutoBrake: v.AutoBrake.ptr(), RequirePhoneVerified: v.RequirePhoneVerified.ptr(),
		TurnstileMode: v.TurnstileMode.ptr(), MessageVi: v.MessageVi.ptr(), MessageEn: v.MessageEn.ptr(),
		EventID: v.EventID.ptr(),
	}
	var out *pg.SessionRow
	err := s.tx(ctx, func(ctx context.Context, c pg.Querier) error {
		row, err := s.repo.CreateSession(ctx, ns, c)
		if err != nil {
			return err
		}
		out = row
		return s.repo.Audit(ctx, staffID, "WR_SESSION_CREATE", row.ID, createAudit(v, prequeueAt, row.Epoch), c)
	})
	if err != nil {
		switch pgCode(err) {
		case "23505":
			return Session{}, conflict(map[string]any{"reason": "LIVE_SESSION_EXISTS"})
		case "23514":
			return Session{}, badRequest(map[string]any{"reason": "CHECK_VIOLATION"})
		}
		return Session{}, err
	}
	return ToSession(out), nil
}

// createAudit is `{ ...v, prequeueAt, epoch }` (absent optional fields are left out, as JSON.stringify does).
func createAudit(v createInput, prequeueAt time.Time, epoch int) map[string]any {
	m := map[string]any{"opensAt": JSDate(v.OpensAt), "rate": v.Rate, "prequeueAt": JSDate(prequeueAt), "epoch": epoch}
	putOpt(m, "closesAt", v.ClosesAt, func(t time.Time) any { return JSDate(t) })
	for k, o := range map[string]opt[int]{"burst": v.Burst, "maxActive": v.MaxActive, "holdRate": v.HoldRate,
		"holdBudget": v.HoldBudget, "admissionTtlS": v.AdmissionTtlS, "redeemWindowS": v.RedeemWindowS} {
		putOpt(m, k, o, func(n int) any { return n })
	}
	putOpt(m, "autoBrake", v.AutoBrake, func(b bool) any { return b })
	putOpt(m, "requirePhoneVerified", v.RequirePhoneVerified, func(b bool) any { return b })
	putOpt(m, "turnstileMode", v.TurnstileMode, func(s string) any { return s })
	putOpt(m, "messageVi", v.MessageVi, func(s string) any { return s })
	putOpt(m, "messageEn", v.MessageEn, func(s string) any { return s })
	putOpt(m, "eventId", v.EventID, func(s string) any { return s })
	return m
}

func putOpt[T any](m map[string]any, k string, o opt[T], conv func(T) any) {
	switch {
	case !o.Set:
	case o.Null:
		m[k] = nil
	default:
		m[k] = conv(o.Value)
	}
}

// PatchSession bumps updated_at (= cfg version); NULL burst/maxActive stay derived from rate (§4.1).
func (s *Service) PatchSession(ctx context.Context, id string, body map[string]any, staffID string) (Session, error) {
	v, is := parsePatch(body)
	if len(is) > 0 {
		return Session{}, issuesErr(is)
	}
	if len(v.Fields) == 0 {
		return Session{}, badRequest(map[string]any{"reason": "EMPTY_PATCH"})
	}
	confirm := v.Confirm.Set && v.Confirm.Value
	var out *pg.SessionRow
	err := s.tx(ctx, func(ctx context.Context, c pg.Querier) error {
		cur, err := s.lockSession(ctx, c, id)
		if err != nil {
			return err
		}
		if cur.State == core.SessionEnded {
			return conflict(map[string]any{"reason": "SESSION_ENDED"})
		}
		_, hasOpens := v.get("opensAt")
		_, hasPre := v.get("prequeueAt")
		if (hasOpens || hasPre) && cur.State != core.SessionScheduled {
			return conflict(map[string]any{"reason": "SCHEDULE_LOCKED", "state": cur.State})
		}
		if r, ok := v.get("rate"); ok {
			to := r.Value.(int)
			if math.Abs(float64(to-cur.Rate)) > float64(cur.Rate)*rateConfirmRatio && !confirm {
				return conflict(map[string]any{"reason": "RATE_CHANGE_NEEDS_CONFIRM", "requiresConfirm": true, "from": cur.Rate, "to": to})
			}
		}
		pre, opens, closes := cur.PrequeueAt, cur.OpensAt, cur.ClosesAt
		if f, ok := v.get("prequeueAt"); ok {
			pre = f.Value.(time.Time)
		}
		if f, ok := v.get("opensAt"); ok {
			opens = f.Value.(time.Time)
		}
		if f, ok := v.get("closesAt"); ok {
			closes = nil
			if t, isT := f.Value.(time.Time); isT {
				closes = &t
			}
		}
		if err := checkSchedule(pre, opens, closes); err != nil {
			return err
		}
		set := make([]pg.ColumnValue, len(v.Fields))
		changes := make(map[string]any, len(v.Fields))
		before := make(map[string]any, len(v.Fields))
		curJSON := ToSession(cur).fields()
		for i, f := range v.Fields {
			set[i] = pg.ColumnValue{Column: f.Column, Value: f.Value}
			changes[f.Key] = jsonValue(f.Value)
			before[f.Key] = curJSON[f.Key]
		}
		row, err := s.repo.PatchSession(ctx, c, id, set)
		if err != nil {
			return err
		}
		out = row
		return s.repo.Audit(ctx, staffID, "WR_SESSION_PATCH", id,
			map[string]any{"changes": changes, "before": before, "confirm": confirm}, c)
	})
	if err != nil {
		return Session{}, err
	}
	return ToSession(out), nil
}

// jsonValue is how JSON.stringify writes a parsed field (Dates as ISO ms).
func jsonValue(v any) any {
	if t, ok := v.(time.Time); ok {
		return JSDate(t)
	}
	return v
}

// ---------- actions (§4.2) ----------

// ActionResult is the session after an action; resume also reports writerLagMs (nil = unreadable).
type ActionResult struct {
	Session
	HasWriterLag bool
	WriterLagMs  *int64
}

// Action is the PG state CAS on the allowed from-states, plus its audit row. The controller applies the
// new state to Redis on its next tick (applyPgState / endIfPgEnded); `open` lets the opening job seal.
func (s *Service) Action(ctx context.Context, id, name, staffID string, body map[string]any) (ActionResult, error) {
	known := false
	for _, a := range Actions {
		known = known || a == name
	}
	if !known {
		return ActionResult{}, badRequest(map[string]any{"reason": "UNKNOWN_ACTION", "action": name})
	}
	o, is := parseActionOpts(body)
	if len(is) > 0 {
		return ActionResult{}, issuesErr(is)
	}
	at := time.UnixMilli(s.redisNow(ctx)).UTC()
	extra := map[string]any{}
	res := ActionResult{}
	if name == "resume" {
		// M3: an automatic pause from writer lag comes straight back while the lag persists
		res.HasWriterLag = true
		lag, err := s.store.MaxWriterLagMs(ctx, time.Now().UnixMilli(), store.WriterLagStaleMs)
		if err != nil {
			s.log.Warn("resume: writer lag unreadable", "err", err.Error())
		} else {
			res.WriterLagMs = &lag
		}
		extra = map[string]any{"writerLagMs": res.WriterLagMs, "force": o.Force}
		if res.WriterLagMs != nil && *res.WriterLagMs > WriterLagLimitMs && !o.Force {
			return ActionResult{}, conflict(map[string]any{"reason": "CAUSE_PERSISTS", "writerLagMs": *res.WriterLagMs, "limitMs": WriterLagLimitMs})
		}
	}
	if name == "end" {
		sess, err := s.sessionOr404(ctx, id)
		if err != nil {
			return ActionResult{}, err
		}
		q := s.queued(ctx, sess)
		extra = map[string]any{"waiting": q.Waiting, "pre": q.Pre, "unknown": q.Unknown, "force": o.Force}
		busy := q.Unknown || q.Waiting > 0 || q.Pre > 0
		if busy && (!o.Force || o.Reason == nil) {
			return ActionResult{}, conflict(map[string]any{"reason": "QUEUE_NOT_EMPTY", "requiresForce": true,
				"waiting": q.Waiting, "pre": q.Pre, "unknown": q.Unknown})
		}
	}
	err := s.tx(ctx, func(ctx context.Context, c pg.Querier) error {
		cur, err := s.lockSession(ctx, c, id)
		if err != nil {
			return err
		}
		t, ok := transitionFor(name, cur)
		if !ok {
			return conflict(map[string]any{"reason": "BAD_STATE", "action": name, "state": cur.State, "hardPause": cur.HardPause})
		}
		row, err := s.repo.ApplyAdminTransition(ctx, c, pg.AdminTransition{
			ID: id, To: string(t.to), PullPrequeue: name == "open-prequeue", PullOpens: name == "open", HardPause: t.hardPause, At: at,
		})
		if err != nil {
			return err
		}
		hp := cur.HardPause
		if t.hardPause != nil {
			hp = *t.hardPause
		}
		details := map[string]any{"from": cur.State, "to": t.to, "hardPause": hp}
		for k, v := range extra {
			details[k] = v
		}
		if o.Reason != nil {
			details["reason"] = *o.Reason
		}
		auditName := "WR_" + strings.Replace(strings.ToUpper(name), "-", "_", 1)
		if err := s.repo.Audit(ctx, staffID, auditName, id, details, c); err != nil {
			return err
		}
		s.log.Info("admin action", "action", name, "sessionId", id, "from", cur.State, "to", t.to, "staffId", staffID)
		res.Session = ToSession(row)
		return nil
	})
	if err != nil {
		return ActionResult{}, err
	}
	return res, nil
}

type queuedSize struct {
	Waiting, Pre int64
	Unknown      bool
}

// queued (§6): queued = issued − serving > 0 or a non-empty pre-queue. Unknown (Redis has another/no cfg)
// counts as queued.
func (s *Service) queued(ctx context.Context, sess *pg.SessionRow) queuedSize {
	if sess.State == core.SessionScheduled || sess.State == core.SessionEnded {
		return queuedSize{}
	}
	st := s.storeFor(sess.QueueID)
	cfg, err := st.ReadCfg(ctx)
	if err != nil {
		s.log.Warn("end: queue size unreadable", "err", err.Error())
		return queuedSize{Unknown: true}
	}
	if cfg == nil || cfg.SessionID != sess.ID {
		return queuedSize{Unknown: true}
	}
	var c store.Counters
	var pre int64
	var cErr, pErr error
	var wg sync.WaitGroup
	wg.Go(func() { c, cErr = st.Counters(ctx) })
	wg.Go(func() { pre, pErr = st.PreCount(ctx) })
	wg.Wait()
	if err := errors.Join(cErr, pErr); err != nil {
		s.log.Warn("end: queue size unreadable", "err", err.Error())
		return queuedSize{Unknown: true}
	}
	return queuedSize{Waiting: max(0, c.Issued-c.Serving), Pre: pre}
}

// ---------- revoke (§7.7) ----------

// RevokeResult is `{ revoked, admissions }`.
type RevokeResult struct {
	Revoked    int `json:"revoked"`
	Admissions int `json:"admissions"`
}

// Revoke: PG first, synchronously (revocation rows, admission.revoked_at, flags → REVOKED, audit; one
// tx), then each customer's own Redis keys (rvc, e.status, active, rv:{jti}) through a non-leader Lua.
// A Redis failure after the PG commit surfaces as 503: retrying is idempotent, and recovery / the
// guard's PG fallback (§7.9 step 4) read the PG half.
func (s *Service) Revoke(ctx context.Context, id string, body map[string]any, staffID string) (RevokeResult, error) {
	v, is := parseRevoke(body)
	if len(is) > 0 {
		return RevokeResult{}, issuesErr(is)
	}
	seen := map[string]bool{}
	var cids []string
	for _, c := range v.CustomerIDs {
		c = strings.ToLower(c)
		if !seen[c] {
			seen[c] = true
			cids = append(cids, c)
		}
	}
	sess, err := s.sessionOr404(ctx, id)
	if err != nil {
		return RevokeResult{}, err
	}
	st := s.storeFor(sess.QueueID)
	pctx, cancel := s.pgCtx(ctx)
	rows, err := s.repo.Revoke(pctx, id, cids, v.Reason, staffID, &pg.Audit{
		Action: "WR_REVOKE", Details: map[string]any{"customerIds": cids, "reason": v.Reason},
	})
	cancel()
	if err != nil {
		return RevokeResult{}, err
	}
	// the keys carry no epoch: only touch Redis while it runs this session (else recovery restores from PG)
	cfg, err := st.ReadCfg(ctx)
	if err != nil {
		return RevokeResult{}, err
	}
	if cfg != nil && cfg.SessionID == id {
		now := s.clock().UnixMilli()
		for _, cid := range cids {
			jtis := []store.RevokedJti{}
			for _, r := range rows {
				if r.CustomerID == cid {
					jtis = append(jtis, store.RevokedJti{Jti: r.JTI, TtlMs: r.ExpiresAt.UnixMilli() - now})
				}
			}
			if err := st.RevokeCustomer(ctx, cid, jtis); err != nil {
				return RevokeResult{}, err
			}
		}
	}
	s.log.Warn("customers revoked", "sessionId", id, "n", len(cids), "staffId", staffID)
	return RevokeResult{Revoked: len(cids), Admissions: len(rows)}, nil
}

// ---------- block a customer (round 3) ----------

// BlockResult is POST /admin/v1/waiting-room/customers/{cid}/block and …/unblock.
type BlockResult struct {
	CustomerID string  `json:"customerId"`
	Locked     bool    `json:"locked"`
	Status     string  `json:"status"`
	SessionID  *string `json:"sessionId"` // block: the live session the customer was revoked in; null = none running
	Admissions int     `json:"admissions"`
}

func parseBlock(cid string, body map[string]any) (string, string, issues) {
	var is issues
	if !IsUUID(cid) {
		is.add("customerId", "Invalid uuid")
	}
	rv, present := field(body, "reason")
	reason, _ := reasonField(&is, "reason", rv, present)
	strictKeys(&is, body, []string{"reason"})
	return strings.ToLower(cid), reason, is
}

// errNoIdentity: the queue was started without identity's CustomerAdminService client.
var errNoIdentity = &Error{Code: "SERVICE_UNAVAILABLE", Status: 503}

// BlockCustomer locks the account at once instead of waiting for its access token to expire (≤ 15 min,
// the token says blocked=false until then):
//  0. the marker id:blocked:{cid} (no TTL) in the waiting room's Redis, which the api (BuyerAuth) and the
//     queue's join read on every request (blocklist.Checker; the locked set from identity every 2 s holds it
//     without Redis). It is written BEFORE identity's commit (GO-API-116): an unblock (another replica) that
//     commits after the block clears it after its own commit, so a marker written after the block's commit
//     could outlive that unblock and refuse an active customer. A failed step 1 takes it back (best effort);
//  1. identity (CustomerAdminService.BlockCustomer, the source of truth): customer.status = 'locked' (active
//     or deletion_pending; deleted → 404), its sessions revoked, the state event commerce projects, identity's
//     own CUSTOMER_BLOCK audit and its own marker (identity re-reads the status after it); identity refuses a
//     locked customer at login and refresh;
//  2. the waiting room's audit CUSTOMER_BLOCK {reason, previousStatus};
//  3. in the session Redis is running, the customer revocation (as Revoke), so admissions die too.
//
// Every step is idempotent: a failure after 1 answers an error and a retry completes the rest.
// TODO(spec 04): gate on a dedicated permission; RBAC does not exist yet (any staff may call it).
func (s *Service) BlockCustomer(ctx context.Context, cid string, body map[string]any, staffID string) (BlockResult, error) {
	cid, reason, is := parseBlock(cid, body)
	if len(is) > 0 {
		return BlockResult{}, issuesErr(is)
	}
	if s.customers == nil {
		return BlockResult{}, errNoIdentity
	}
	if err := s.store.MarkCustomerBlocked(ctx, cid); err != nil {
		return BlockResult{}, err
	}
	prev, err := s.customers.Block(ctx, cid, reason, staffID)
	if err != nil {
		// not blocked (or not known to be): no marker of ours stays behind. A block that did commit behind a
		// lost answer is still refused by the locked set within 2 s, and the staff member retries.
		if uerr := s.store.UnmarkCustomerBlocked(context.WithoutCancel(ctx), cid); uerr != nil {
			s.log.Warn("block failed and its marker was not taken back", "customerId", cid, "err", uerr.Error())
		}
		return BlockResult{}, err
	}
	pctx, cancel := s.pgCtx(ctx)
	err = s.repo.Tx(pctx, func(q pg.Querier) error {
		return s.repo.Audit(pctx, staffID, "CUSTOMER_BLOCK", cid, map[string]any{"reason": reason, "previousStatus": prev}, q)
	})
	cancel()
	if err != nil {
		return BlockResult{}, err
	}
	out := BlockResult{CustomerID: cid, Locked: true, Status: "locked"}
	// every queue that runs a session: main and each event's own
	lctx, lcancel := s.pgCtx(ctx)
	qids, err := s.repo.LiveQueues(lctx)
	lcancel()
	if err != nil {
		return BlockResult{}, err
	}
	slices.SortStableFunc(qids, func(a, b string) int { // main first: it is the one a single sessionId names
		isMain := func(q string) int {
			if q == core.MainQid {
				return 0
			}
			return 1
		}
		return cmp.Compare(isMain(a), isMain(b))
	})
	done := map[string]bool{}
	var errs []error
	for _, qid := range qids {
		cfg, err := s.storeFor(qid).ReadCfg(ctx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if cfg == nil || cfg.SessionID == "" || cfg.State == core.StateOff || done[cfg.SessionID] {
			continue
		}
		done[cfg.SessionID] = true
		r, err := s.Revoke(ctx, cfg.SessionID, map[string]any{"customerIds": []any{cid}, "reason": reason}, staffID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if out.SessionID == nil {
			sid := cfg.SessionID
			out.SessionID = &sid
		}
		out.Admissions += r.Admissions
	}
	if err := errors.Join(errs...); err != nil {
		return BlockResult{}, err
	}
	s.log.Warn("customer blocked", "customerId", cid, "staffId", staffID)
	return out, nil
}

// UnblockCustomer reverses BlockCustomer (identity's UnblockCustomer, then the waiting room's audit
// CUSTOMER_UNBLOCK): the status before the block comes back and the marker is removed. Not undone: revoked
// identity sessions (the customer logs in again) and a waiting-room revocation in a running session (final
// for that session, spec §9.1). Idempotent.
func (s *Service) UnblockCustomer(ctx context.Context, cid string, body map[string]any, staffID string) (BlockResult, error) {
	cid, reason, is := parseBlock(cid, body)
	if len(is) > 0 {
		return BlockResult{}, issuesErr(is)
	}
	if s.customers == nil {
		return BlockResult{}, errNoIdentity
	}
	status, err := s.customers.Unblock(ctx, cid, reason, staffID)
	if err != nil {
		return BlockResult{}, err
	}
	pctx, cancel := s.pgCtx(ctx)
	err = s.repo.Tx(pctx, func(q pg.Querier) error {
		return s.repo.Audit(pctx, staffID, "CUSTOMER_UNBLOCK", cid, map[string]any{"reason": reason, "status": status}, q)
	})
	cancel()
	if err != nil {
		return BlockResult{}, err
	}
	if err := s.store.UnmarkCustomerBlocked(ctx, cid); err != nil {
		return BlockResult{}, err
	}
	s.log.Warn("customer unblocked", "customerId", cid, "staffId", staffID)
	return BlockResult{CustomerID: cid, Locked: false, Status: status}, nil
}

// ---------- live (§10.1) ----------

// Live: S4 — Redis first. When Redis runs this session the gauges are the point of /live, so a saturated
// PG pool only blanks pgState; otherwise PG answers (a PG outage → 503 via the error filter).
func (s *Service) Live(ctx context.Context, id string) (any, error) {
	if !IsUUID(id) {
		return nil, notFound()
	}
	// the session's own queue: its queue_id from PG. When PG cannot answer, probe the queues this process
	// already has a store for: the first that runs this session serves the gauges (pgState blank).
	sess, pgErr := s.sessionByID(ctx, id)
	var st Store
	var cfg *store.WrCfg
	if pgErr == nil && sess != nil {
		st = s.storeFor(sess.QueueID)
		c, err := st.ReadCfg(ctx)
		if err != nil {
			return nil, err
		}
		cfg = c
	} else if pgErr != nil {
		s.log.Warn("live: PG session read failed", "err", pgErr.Error())
		qids := []string{core.MainQid}
		if s.stores != nil {
			qids = append(qids, s.stores.Known()...)
		}
		for _, q := range qids {
			cand := s.storeFor(q)
			c, err := cand.ReadCfg(ctx)
			if err != nil {
				return nil, err
			}
			if c != nil && c.SessionID == id {
				st, cfg = cand, c
				break
			}
		}
	}
	if st == nil {
		st = s.store
	}
	if cfg == nil || cfg.SessionID != id {
		if pgErr != nil {
			return nil, pgErr
		}
		if sess == nil {
			return nil, notFound()
		}
		return LiveOff{SessionID: id, Live: false, State: string(sess.State)}, nil
	}
	now := s.clock().UnixMilli()
	sec := now / 1000
	var (
		c                         store.Counters
		pre, origin, hold503, lag int64
		w10, w120                 map[store.StatsField]int64
		flagsOpen                 *int
		errs                      [9]error
	)
	var wg sync.WaitGroup
	wg.Go(func() { c, errs[0] = st.Counters(ctx) })
	wg.Go(func() { pre, errs[1] = st.PreCount(ctx) })
	wg.Go(func() { w10, errs[2] = st.StatsWindow(ctx, sec-statsWindowS+1, sec) })
	wg.Go(func() { w120, errs[3] = st.StatsWindow(ctx, sec-120, sec-20) })
	wg.Go(func() { origin, errs[5] = st.StatsFieldWindow(ctx, "statusOrigin", sec-statsWindowS+1, sec) })
	// written by the api's AdmissionGuard (internal/guard, hold_budget.lua) on a global valve 2 reject
	wg.Go(func() { hold503, errs[6] = st.StatsFieldWindow(ctx, "hold503", sec-statsWindowS+1, sec) })
	wg.Go(func() { lag, errs[7] = s.store.MaxWriterLagMs(ctx, time.Now().UnixMilli(), store.WriterLagStaleMs) })
	// the Redis gauges are the point of /live: a PG hiccup only blanks this one
	wg.Go(func() {
		pctx, cancel := s.pgCtx(ctx)
		defer cancel()
		n, err := s.repo.OpenFlagCount(pctx, id)
		if err != nil {
			s.log.Warn("live: flag count failed", "err", err.Error())
			return
		}
		flagsOpen = &n
	})
	wg.Wait()
	if err := errors.Join(errs[:]...); err != nil {
		return nil, err
	}
	per := func(n int64) float64 { return float64(n) / statsWindowS }
	redeemRatio := core.PlanRatio(store.StatsWindowOf(w120), float64(now-cfg.OpensAt)/1000)
	backlog := float64(c.Door) // GO-API-124 F2: the door, as the stepper sees it
	effectiveRate := cfg.Rate * cfg.BrakeFactor
	waiting := max(0, c.Issued-c.Serving)
	var pgState *string
	if sess != nil {
		st := string(sess.State)
		pgState = &st
	}
	var eta *float64
	if effectiveRate > 0 {
		e := math.Ceil(float64(waiting) / effectiveRate)
		eta = &e
	}
	return LiveStats{
		SessionID: id, Live: true, State: string(cfg.State), PgState: pgState, Gen: cfg.Gen, Version: cfg.Version,
		Issued: c.Issued, Serving: c.Serving, Waiting: waiting, PreCount: pre,
		JoinsPerSec: per(w10["joins"]), CalledPerSec: per(w10["called"]), RedeemsPerSec: per(w10["redeems"]),
		Redeem429PerSec: per(w10["redeem429"]), AbandonsPerSec: per(w10["abandons"]),
		RedeemRatio: redeemRatio, Backlog: backlog,
		ActiveAdmissions: c.Admitted(), Carried: c.Carried, MaxActive: cfg.MaxActive,
		HoldsPerSec: per(w10["holds"]), HoldBudget429PerSec: per(w10["hold429"]),
		HoldGlobal503PerSec: per(hold503),
		BrakeFactor:         cfg.BrakeFactor, Rate: cfg.Rate, EffectiveRate: effectiveRate,
		EtaLastSeconds:  eta,
		StatusOriginRps: per(origin),
		WriterLagMs:     lag,
		Ceiling:         c.Ceiling, CeilingHeadroom: c.Ceiling - c.Issued,
		FlagsOpen: flagsOpen,
		HardPause: cfg.HardPause, AutoHardPausedAt: cfg.AutoHardPausedAt,
		At: JSDate(time.UnixMilli(now)),
	}, nil
}

// ---------- flags (§8.2) ----------

// Flags: customers whose total score is ≥ 60 come first (§8.2).
func (s *Service) Flags(ctx context.Context, id string, f pg.FlagFilter) ([]FlagView, error) {
	if _, err := s.sessionOr404(ctx, id); err != nil {
		return nil, err
	}
	ctx, cancel := s.pgCtx(ctx)
	defer cancel()
	rows, err := s.repo.Flags(ctx, id, f, controller.FlagPriorityScore)
	if err != nil {
		return nil, err
	}
	out := make([]FlagView, len(rows))
	for i, x := range rows {
		out[i] = FlagView{
			ID: x.ID, SessionID: x.SessionID, CustomerID: x.CustomerID, Rule: x.Rule, Score: x.Score,
			Details: x.Details, Status: x.Status, CreatedAt: JSDate(x.CreatedAt),
			CustomerScore: x.CustomerScore, Priority: x.CustomerScore >= controller.FlagPriorityScore,
		}
	}
	return out, nil
}

func (s *Service) DismissFlag(ctx context.Context, id, flagID, staffID string) error {
	if !IsUUID(flagID) {
		return notFound()
	}
	return s.tx(ctx, func(ctx context.Context, c pg.Querier) error {
		st, err := s.repo.LockFlag(ctx, c, flagID, id)
		if err != nil {
			return err
		}
		if st == nil {
			return notFound()
		}
		if *st != "OPEN" {
			return conflict(map[string]any{"reason": "FLAG_NOT_OPEN", "status": *st})
		}
		if err := s.repo.DismissFlag(ctx, c, flagID); err != nil {
			return err
		}
		return s.repo.Audit(ctx, staffID, "WR_FLAG_DISMISS", id, map[string]any{"flagId": flagID}, c)
	})
}

// ---------- report (§11.3) ----------

func (s *Service) Report(ctx context.Context, id string) (SessionReport, error) {
	sess, err := s.sessionOr404(ctx, id)
	if err != nil {
		return SessionReport{}, err
	}
	pctx, cancel := s.pgCtx(ctx)
	r, err := s.repo.Report(pctx, id, ReportEvents)
	cancel()
	if err != nil {
		return SessionReport{}, err
	}
	called := r.Called
	if cfg, err := s.storeFor(sess.QueueID).ReadCfg(ctx); err != nil {
		s.log.Warn("report: Redis unreadable; called from PG only", "err", err.Error())
	} else if cfg != nil && cfg.SessionID == id {
		c, err := s.storeFor(sess.QueueID).Counters(ctx)
		if err != nil {
			s.log.Warn("report: Redis unreadable; called from PG only", "err", err.Error())
		} else {
			called = max(called, c.Serving)
		}
	}
	var ratio *float64
	if called > 0 {
		x := float64(r.Redeems) / float64(called)
		ratio = &x
	}
	p := func(i int) *float64 {
		if i < len(r.WaitP) {
			return r.WaitP[i]
		}
		return nil
	}
	events := make([]ReportEvent, len(r.Events))
	var seed *string
	for i, e := range r.Events {
		events[i] = ReportEvent{Action: e.Action, Actor: e.Actor, At: JSDate(e.CreatedAt), Details: e.Details}
		if seed == nil && e.Action == "WR_OPENING" {
			seed = auditSeed(e.Details)
		}
	}
	if seed == nil && len(r.Seeds) > 0 {
		seed = &r.Seeds[0]
	}
	return SessionReport{
		SessionID: id, Epoch: sess.Epoch, State: string(sess.State),
		Joins:  ReportJoins{Total: r.JoinsTotal, Pre: r.JoinsPre, Post: r.JoinsPost},
		Called: called, Redeems: r.Redeems, RedeemRatio: ratio,
		WaitSeconds: ReportWaits{P50: p(0), P95: p(1), P99: p(2)},
		Orders:      r.Orders,
		Flags:       ReportFlags{Total: r.FlagsTotal, Open: r.FlagsOpen, Revoked: r.FlagsRevoked, Dismissed: r.FlagsDismissed},
		Revocations: r.Revocations,
		Events:      events,
		ShuffleSeed: seed,
	}, nil
}

// ---------- helpers ----------

// redisNow is Redis TIME (M2): hard_pause_cleared_at must come from the clock autoHardPausedAt uses, so
// the sync's "resume newer than the pause" comparison never depends on host clock skew. Falls back to
// the local clock (logged) when Redis is unreachable.
func (s *Service) redisNow(ctx context.Context) int64 {
	ms, err := s.store.RedisTimeMs(ctx)
	if err != nil {
		s.log.Warn("Redis TIME unreadable; using the local clock", "err", err.Error())
		return s.clock().UnixMilli()
	}
	return ms
}

func checkSchedule(prequeueAt, opensAt time.Time, closesAt *time.Time) error {
	if prequeueAt.After(opensAt) {
		return badRequest(map[string]any{"reason": "PREQUEUE_AFTER_OPEN"})
	}
	if closesAt != nil && !closesAt.After(opensAt) {
		return badRequest(map[string]any{"reason": "CLOSES_BEFORE_OPEN"})
	}
	return nil
}

type transition struct {
	to        core.SessionState
	hardPause *bool
}

func bp(b bool) *bool { return &b }

// transitionFor: §4.2 admin transitions on the PG state. ok=false = not allowed from the current state.
func transitionFor(a string, s *pg.SessionRow) (transition, bool) {
	st := s.State
	switch a {
	case "open-prequeue":
		return transition{to: core.SessionPrequeue}, st == core.SessionScheduled
	case "open":
		return transition{to: core.SessionOpening}, st == core.SessionPrequeue
	case "pause":
		return transition{to: core.SessionPaused}, st == core.SessionActive
	case "hard-pause":
		return transition{to: core.SessionPaused, hardPause: bp(true)}, st == core.SessionActive || st == core.SessionPaused
	case "resume":
		// resume also clears an automatic hard-pause in ACTIVE / DRAINING (hard_pause_cleared_at)
		if st == core.SessionPaused {
			return transition{to: core.SessionActive, hardPause: bp(false)}, true
		}
		return transition{to: st, hardPause: bp(false)}, st == core.SessionActive || st == core.SessionDraining
	case "drain":
		return transition{to: core.SessionDraining}, st == core.SessionActive || st == core.SessionPaused
	case "end":
		return transition{to: core.SessionEnded}, st != core.SessionEnded
	}
	return transition{}, false
}
