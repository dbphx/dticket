// Package guard is the AdmissionGuard (spec 06 §7.9) for
// POST /v1/me/orders: state → token → verify → revocation → valve 2 per admission → valve 2 global (the
// last two are one atomic Lua; a global 503 burns no budget).
//
// Redis failures (B1): only a connection-class error (refused / reset / closed, READONLY | LOADING |
// MASTERDOWN, see classify) or an open breaker counts as "Redis down" and moves a step to its in-process
// or PG fallback. A timeout on a connected client is "slow": the step answers 503 INVENTORY_BUSY, never
// counts toward the breaker and never takes an in-process token.
package guard

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/wr/core"
)

// Tuning: every field is used as given (0 cache = no cache); start from DefaultTuning().
type Tuning struct {
	// StateCache: cfg state cache (§7.9 step 1), default 1 s.
	StateCache time.Duration
	// PgStateCache: PG live-session cache (state + epoch fallback), default 5 s.
	PgStateCache time.Duration
	// RevocationCache: rv:{jti} / rvc:{sub} per-value cache, default 1 s.
	RevocationCache time.Duration
	// PgRevocationRefresh: PG revocation list refresh while Redis is down, default 30 s.
	PgRevocationRefresh time.Duration
	// RedisTimeout: Redis call timeout, default 250 ms. A timeout is "slow" (503), never "down" (B1).
	RedisTimeout time.Duration
	// JwksCacheMaxAge: JWKS cache, default 10 min (§5.2).
	JwksCacheMaxAge time.Duration
	// JwksTimeout: JWKS fetch timeout, default 500 ms (a failure falls back to the last good JWKS).
	JwksTimeout time.Duration
	// HoldSpacing: spacing between two holds of one admission, default 3 s.
	HoldSpacing time.Duration
	// LocalBudgetMaxEntries bounds the in-process per-jti budget, default 100 000.
	LocalBudgetMaxEntries int
	// ShowCache: show → event (and slug) of the order, default 30 s (unknown shows are cached too).
	ShowCache time.Duration
	// QueueCache: event → its gate (its own queue live, "scheduled, not open yet", or none), default 1 s.
	QueueCache time.Duration
}

func DefaultTuning() Tuning {
	return Tuning{
		StateCache: time.Second, PgStateCache: 5 * time.Second, RevocationCache: time.Second,
		PgRevocationRefresh: 30 * time.Second, RedisTimeout: 250 * time.Millisecond, JwksCacheMaxAge: 10 * time.Minute,
		JwksTimeout: 500 * time.Millisecond, HoldSpacing: 3 * time.Second, LocalBudgetMaxEntries: 100_000,
		ShowCache: 30 * time.Second, QueueCache: time.Second,
	}
}

type Deps struct {
	// Redis: a client set up with TuneRedisOptions, so that "no connection" fails fast as a down error
	// instead of outliving RedisTimeout (which would make it "slow").
	Redis redis.UniversalClient
	Pool  *pgxpool.Pool
	// JwksURL: the queue's GET /wr/v1/.well-known/jwks.json.
	JwksURL string
	// Qid: the queue of an order whose body names no known show (never an event's order: an event is
	// gated only by its own queue), default "main".
	Qid string
	// TaskCount: live replicas sharing holdRate when Redis is down (§7.9 step 6); nil = 1.
	TaskCount func() int
	Now       func() time.Time
	Log       *slog.Logger
	// Tuning: nil = DefaultTuning().
	Tuning *Tuning
	// HTTPClient for the JWKS fetch (tests); nil = default.
	HTTPClient *http.Client
	// QueueSource is GUARD_QUEUE_SOURCE: where the PG reads of the waiting room go (Resolve and the Redis-down
	// fallbacks): "projection" ("" too: commerce.wr_queue / wr_revocation) or "wrpg" (the rollback: the waiting
	// room's tables, ops/grant-wr-to-commerce.sql). Directory, when set, wins (tests).
	QueueSource string
	Directory   QueueDirectory
	// SaleFromCatalog (SALE_STATE_SOURCE=catalog, the rollback): the show → event lookup reads catalog's show /
	// event tables. false (the default): commerce's sale projection (commerce.sale_show / sale_event).
	SaleFromCatalog bool
}

// TuneRedisOptions fits a go-redis client to the guard's down / slow split (B1). go-redis defaults retry a
// failed command (MaxRetries 3) and a failed dial (5 attempts, 100 ms apart): a refused connection would
// then surface only after ~400 ms, past RedisTimeout, and count as "slow" (503) instead of "down"
// (in-process / PG fallbacks). With this a lost connection fails within one dial: no command retry, one
// dial attempt, DialTimeout 80 % of redisTimeout.
func TuneRedisOptions(o *redis.Options, redisTimeout time.Duration) {
	if redisTimeout <= 0 {
		redisTimeout = DefaultTuning().RedisTimeout
	}
	o.MaxRetries = -1
	o.DialerRetries = 1
	if d := redisTimeout * 4 / 5; o.DialTimeout <= 0 || o.DialTimeout > d {
		o.DialTimeout = d
	}
}

// Guard checks an order against its own queue: the parts (state, revocations, valve 2) are per queue,
// created the first time a queue is resolved; State / Revocations / Valve are the fallback queue's (main).
type Guard struct {
	State       *StateResolver
	Verifier    *Verifier
	Revocations *RevocationChecker
	Valve       *HoldValve
	Breaker     *Breaker
	log         *slog.Logger

	queues   *queueResolver
	newParts func(qid string) *queueParts
	mu       sync.Mutex
	parts    map[string]*queueParts
}

// queueParts are one queue's state resolver, revocation checker and valve 2.
type queueParts struct {
	state *StateResolver
	rev   *RevocationChecker
	valve *HoldValve
}

func New(d Deps) *Guard {
	t := DefaultTuning()
	if d.Tuning != nil {
		t = *d.Tuning
	}
	if d.Qid == "" {
		d.Qid = "main"
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	log := logOrDiscard(d.Log)
	// M2: one breaker for the guard's Redis calls: a burst of connection failures anywhere means Redis is down
	// (the gate witness read of the directory too)
	breaker := NewBreaker(d.Now)
	dir := d.Directory
	if dir == nil {
		var err error
		if dir, err = NewQueueDirectory(d.Pool, d.QueueSource, WithGateCfg(d.Redis, t.RedisTimeout, log), WithBreaker(breaker)); err != nil {
			panic(err) // a config bug: LoadConfig validates GUARD_QUEUE_SOURCE
		}
	}
	newParts := func(qid string) *queueParts {
		return &queueParts{
			state: NewStateResolver(StateResolverOptions{Redis: d.Redis, Pool: d.Pool, Directory: dir, Qid: qid, Now: d.Now,
				Cache: t.StateCache, PgCache: t.PgStateCache, RedisTimeout: t.RedisTimeout, Log: log}),
			rev: NewRevocationChecker(RevocationOptions{Redis: d.Redis, Pool: d.Pool, Directory: dir, Qid: qid, Now: d.Now,
				Cache: t.RevocationCache, PgRefresh: t.PgRevocationRefresh, RedisTimeout: t.RedisTimeout, Breaker: breaker, Log: log}),
			valve: NewHoldValve(HoldValveOptions{Redis: d.Redis, Qid: qid, Now: d.Now, TaskCount: d.TaskCount,
				Spacing: t.HoldSpacing, RedisTimeout: t.RedisTimeout, LocalMaxEntries: t.LocalBudgetMaxEntries, Breaker: breaker, Log: log}),
		}
	}
	main := newParts(d.Qid)
	return &Guard{
		State: main.state,
		Verifier: NewVerifier(VerifierOptions{JwksURL: d.JwksURL, Now: d.Now, MaxAge: t.JwksCacheMaxAge,
			FetchTimeout: t.JwksTimeout, HTTPClient: d.HTTPClient, Log: log}),
		Revocations: main.rev,
		Valve:       main.valve,
		Breaker:     breaker,
		log:         log,
		queues:      newQueueResolver(d.Pool, dir, d.Qid, d.Now, t.ShowCache, t.QueueCache).fromCatalog(d.SaleFromCatalog),
		newParts:    newParts,
		parts:       map[string]*queueParts{d.Qid: main},
	}
}

// partsOf returns queue qid's parts, creating them on first use. Only a qid the resolver returned gets
// here (the fallback queue, or an event queue that had a live session), so the map does not grow from
// request input.
func (g *Guard) partsOf(qid string) *queueParts {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.parts[qid]
	if p == nil {
		p = g.newParts(qid)
		g.parts[qid] = p
	}
	return p
}

// Check returns nil when the request may create a hold, else a *core.WrError, or ErrBodyTooLarge (the
// order body is over idempotency.MaxBodyBytes; Middleware answers 413 PAYLOAD_TOO_LARGE). customerID is the
// authenticated buyer (identity token sub).
func (g *Guard) Check(ctx context.Context, r *http.Request, customerID string) error {
	_, err := g.CheckAdmission(ctx, r, customerID)
	return err
}

// CheckAdmission is Check that also returns the verified admission's jti ("" when the waiting room is OFF
// and no token was checked).
func (g *Guard) CheckAdmission(ctx context.Context, r *http.Request, customerID string) (string, error) {
	a, err := g.checkVerified(ctx, r, customerID)
	return a.Jti, err
}

// checkVerified is CheckAdmission returning the verified admission (zero when the waiting room is OFF).
func (g *Guard) checkVerified(ctx context.Context, r *http.Request, customerID string) (VerifiedAdmission, error) {
	a, err := g.check(ctx, r, customerID)
	if err == nil {
		return a, nil
	}
	return VerifiedAdmission{}, g.classify(err)
}

func (g *Guard) classify(err error) error {
	if errors.Is(err, ErrBodyTooLarge) {
		return err
	}
	var we *core.WrError
	if errors.As(err, &we) {
		return we
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		// the request's own context ended while the guard waited
		g.log.Warn("admission guard: request context ended, answering INVENTORY_BUSY", "err", err.Error())
		return busy()
	}
	// a bug (e.g. an unexpected hold_budget.lua reply): still fail closed, but loudly
	g.log.Error("admission guard: unexpected failure, answering INVENTORY_BUSY", "err", err.Error())
	return busy()
}

func (g *Guard) check(ctx context.Context, r *http.Request, customerID string) (VerifiedAdmission, error) {
	// 0. the order's queue: its show's event queue while E's gate is on; none while it is off
	tg, err := g.queues.target(ctx, r)
	if errors.Is(err, ErrBodyTooLarge) {
		return VerifiedAdmission{}, err
	}
	if err != nil {
		g.log.Warn("admission guard: cannot resolve the order's queue, answering INVENTORY_BUSY", "err", err.Error())
		return VerifiedAdmission{}, busy()
	}
	if tg.notOpen != nil {
		return VerifiedAdmission{}, queueNotOpen(tg.notOpen)
	}
	if tg.ungated {
		return VerifiedAdmission{}, nil
	}
	p := g.partsOf(tg.qid)
	// 1. state
	snap, err := p.state.Snapshot(ctx)
	if err != nil {
		return VerifiedAdmission{}, err
	}
	if snap.State == core.StateOff && tg.qid != g.queues.fallback {
		// the go-live / end window: PG already names E's queue (prequeue_at has come) but E's Redis cfg says
		// OFF until its controller ticks (or E has just ended). E's gate is on, so the order must not pass
		// without E's admission: ask the buyer to retry in a second (main is never consulted for E).
		return VerifiedAdmission{}, busy()
	}
	if snap.State == core.StateOff {
		return VerifiedAdmission{}, nil
	}
	// 2. token
	token := ExtractToken(r)
	if token == "" {
		queueURL := "/waiting?return=" + encodeURIComponent(r.URL.RequestURI())
		if tg.ev.EventID != "" {
			queueURL = "/waiting?return=/checkout/" + encodeURIComponent(tg.ev.Slug) + "&event=" + tg.ev.EventID
		}
		return VerifiedAdmission{}, core.NewWrError(core.ErrAdmissionRequired, map[string]any{"queueUrl": queueURL})
	}
	// 3. verify
	a, err := g.Verifier.Verify(ctx, token)
	if err != nil {
		return VerifiedAdmission{}, err
	}
	if snap.Epoch == nil {
		// neither Redis nor PG can name the session: cannot check ep → fail closed, transiently
		g.log.Error("admission guard: no epoch known, refusing holds")
		return VerifiedAdmission{}, busy()
	}
	// an admission buys only in its own queue (one for event A never buys event B, nor main's)
	if a.Qid != tg.qid || a.Ep != *snap.Epoch || !strings.EqualFold(a.Sub, customerID) {
		auditlog.With(ctx, guardReasonKey, "MISMATCH")
		return VerifiedAdmission{}, core.NewWrError(core.ErrAdmissionInvalid, nil)
	}
	// 4. revocation: rv:/rvc: are only trusted when the state was read from a Redis that has not lost its
	// data and is not RECOVERING (recovery restores revocations last, §9.1); otherwise PG is checked too
	recovering := snap.State == core.StateRecovering || snap.BootMissing
	pgAuthoritative := snap.Source != SourceRedis || recovering
	revoked, err := p.rev.IsRevoked(ctx, a.Jti, a.Sub, snap.SessionID, pgAuthoritative)
	if errors.Is(err, ErrRevocationUnknown) {
		return VerifiedAdmission{}, busy()
	}
	if err != nil {
		return VerifiedAdmission{}, err
	}
	if revoked {
		auditlog.With(ctx, guardReasonKey, "REVOKED")
		auditlog.With(ctx, auditlog.KeyAdmissionJTI, a.Jti)
		return VerifiedAdmission{}, core.NewWrError(core.ErrAdmissionInvalid, nil)
	}
	// 5–6. valve 2
	if err := p.valve.Check(ctx, a.Sub, a.Jti, HoldCheckOpts{
		Limits: &HoldLimits{HoldBudget: snap.HoldBudget, HoldRate: snap.HoldRate}, Recovering: recovering}); err != nil {
		return VerifiedAdmission{}, err
	}
	return a, nil
}

// auditRefusal emits the limit record of a guard refusal, after it was answered (rule "guard", the code
// answered, and the reason when the guard knows one: MISMATCH (another queue, epoch or customer), REVOKED,
// QUEUE_NOT_OPEN, or the valve's own reason). INVENTORY_BUSY is the guard failing closed on its own
// dependencies, not something the buyer did: not recorded.
func auditRefusal(ctx context.Context, we *core.WrError) {
	if we.Code == core.ErrInventoryBusy || !auditlog.Enabled() {
		return
	}
	attrs := map[string]string{}
	if reason := auditlog.Get(ctx, guardReasonKey); reason != "" {
		attrs["reason"] = reason
	} else if s, ok := we.Details["reason"].(string); ok {
		attrs["reason"] = s
	}
	auditlog.Limit(ctx, "guard", "REFUSED", string(we.Code), attrs)
}

// guardReasonKey carries why an admission was refused from check to auditRefusal (the answer says only
// ADMISSION_INVALID).
const guardReasonKey = "guard_reason"

// queueNotOpen: the order's event has its own waiting room, scheduled, not open yet (prequeue_at to come).
// The sale window may already be open; nobody buys before the queue opens.
func queueNotOpen(s *EventQueueSession) *core.WrError {
	return core.NewWrError(core.ErrSalesClosed, map[string]any{"reason": "QUEUE_NOT_OPEN",
		"prequeueAt": s.PrequeueAt.UTC().Format(time.RFC3339), "opensAt": s.OpensAt.UTC().Format(time.RFC3339)})
}

type admissionKey struct{}

// AdmissionJti is the jti of the admission token Middleware verified for this request ("" when the waiting
// room was OFF, or outside the guard). Orders store it: order.paid carries it to free the checkout slot.
func AdmissionJti(ctx context.Context) string {
	a, _ := ctx.Value(admissionKey{}).(VerifiedAdmission)
	return a.Jti
}

// AdmissionQid is the queue of the admission Middleware verified for this request ("" when the waiting room
// was OFF or outside the guard). The order route's health is counted per queue (apihealth, GO-API-124 F1).
func AdmissionQid(ctx context.Context) string {
	a, _ := ctx.Value(admissionKey{}).(VerifiedAdmission)
	return a.Qid
}

// AdmissionIssuedAt is the iat of the admission Middleware verified for this request (ok = false when the
// waiting room was OFF, outside the guard, or the token had no iat). The checkout rules time the order
// against it (risk SUPERHUMAN_CHECKOUT).
func AdmissionIssuedAt(ctx context.Context) (time.Time, bool) {
	a, _ := ctx.Value(admissionKey{}).(VerifiedAdmission)
	return a.IssuedAt, !a.IssuedAt.IsZero()
}

// Middleware guards a handler (POST /v1/me/orders). customerID returns the authenticated buyer (run the
// auth middleware first). A guard refusal is answered here with Render.
func Middleware(g *Guard, customerID func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a, err := g.checkVerified(r.Context(), r, customerID(r))
			if err == nil {
				if a.Jti != "" {
					// the request's audit records name the admission it spent (memory only)
					auditlog.With(r.Context(), auditlog.KeyAdmissionJTI, a.Jti)
					auditlog.With(r.Context(), auditlog.KeyQueueID, a.Qid)
					r = r.WithContext(context.WithValue(r.Context(), admissionKey{}, a))
				}
				next.ServeHTTP(w, r)
				return
			}
			if errors.Is(err, ErrBodyTooLarge) {
				api.RenderError(w, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "The request body is too large.",
					map[string]any{"maxBytes": int64(maxPeekBody)})
				return
			}
			we, ok := err.(*core.WrError) // otherwise Check only returns *core.WrError
			if !ok {
				we = busy()
			}
			Render(w, we)
			auditRefusal(r.Context(), we)
		})
	}
}
