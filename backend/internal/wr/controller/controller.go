package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// Store is the Redis surface the tick uses (*store.Store).
type Store interface {
	leaderStore
	ReadCfg(ctx context.Context) (*store.WrCfg, error)
	WriteCfg(ctx context.Context, cfg store.WrCfg, leaderID string) (bool, error)
	ResetForSession(ctx context.Context, leaderID string, cfg store.WrCfg) (bool, error)
	PatchCfg(ctx context.Context, leaderID string, fields store.CfgPatch) (bool, error)
	Transition(ctx context.Context, leaderID string, from, to core.WrState, extra store.CfgPatch) (bool, error)
	WriteStatus(ctx context.Context, leaderID, json string) (bool, error)
	PruneActive(ctx context.Context, leaderID string) (int64, error)
	PruneLine(ctx context.Context, leaderID string) (int64, error)
	SyncCarried(ctx context.Context, leaderID string, members map[string]int64) (added, removed int64, err error)
	ClearCarried(ctx context.Context, leaderID string) (int64, error)
	Counters(ctx context.Context) (store.Counters, error)
	Advance(ctx context.Context, leaderID string, step, dtMs int64, counting, skipGaps bool) (serving, activeClock int64, err error)
	SetCeiling(ctx context.Context, leaderID string, value int64) (int64, error)
	StatsWindow(ctx context.Context, fromSec, toSec int64) (map[store.StatsField]int64, error)
	ReadEntryHoldsUsed(ctx context.Context, cids []string) ([]*store.HoldsUsed, error)
	MaxWriterLagMs(ctx context.Context, nowMs, staleMs int64) (int64, error)
	RedisTimeMs(ctx context.Context) (int64, error)
	BootExists(ctx context.Context) (bool, error)
	// the leader's health report for the admin (auto_resume.go)
	WriteQueueHealth(ctx context.Context, h store.QueueHealth) error
	// ticket reconcile (reconcile.go)
	TouchedPage(ctx context.Context, after store.TouchedCursor, limit int64) ([]store.Touched, error)
	ReconcileCursor(ctx context.Context) (store.TouchedCursor, bool, error)
	SetReconcileCursor(ctx context.Context, leaderID, sessionID string, c store.TouchedCursor) error
	FeedHead(ctx context.Context) (int64, int64, error)
	GetEntries(ctx context.Context, cids []string) ([]*store.Entry, error)
	TrimTouched(ctx context.Context, beforeMs int64) error
	// the event gate's armed marker (fix round 2): deleted once the session is ended in Redis
	Disarm(ctx context.Context, epoch int64, sessionID string) (bool, error)
}

// Repo is the PG surface the tick uses (*pg.Repo). The controller role's pool has no query timeout
// (main.ts parity); Stop's deadline cancels a hung call.
type Repo interface {
	LiveSession(ctx context.Context, qid string) (*pg.SessionRow, error)
	SessionByID(ctx context.Context, id string) (*pg.SessionRow, error)
	UpdateSessionState(ctx context.Context, id string, state core.SessionState, from []core.SessionState) (bool, error)
	RaiseCeiling(ctx context.Context, sessionID string, newCeiling int64) error
	AppendServingLog(ctx context.Context, x pg.ServingLogRow) error
	Audit(ctx context.Context, actor, action, target string, details any, c pg.Querier) error
	ActiveAdmissionHolds(ctx context.Context, sessionID string, now time.Time) ([]pg.AdmissionHold, error)
	SyncHoldsUsed(ctx context.Context, rows []pg.HoldsUsed) error
	LatestServing(ctx context.Context, sessionID string) (*pg.LatestServing, error)
	OpenBatch(ctx context.Context, sessionID string) (*pg.OpenBatchRow, error)
	PersistAutoHardPause(ctx context.Context, id string, pausedAt time.Time, reason string) (bool, error)
	// automatic resume (auto_resume.go)
	ProbeWrite(ctx context.Context, id string) error
	AutoResume(ctx context.Context, id string, at time.Time, unpersisted bool, actor string,
		details func(cur *pg.SessionRow) map[string]any) (*pg.SessionRow, error)
	UpsertTicketsSync(ctx context.Context, sessionID string, rows []pg.TicketRow) error
	CarriedOrders(ctx context.Context, qid, sessionID string) ([]pg.CarriedOrder, error)
}

// Sidecar is started/stopped with the controller (e.g. OrderConsumer, §7.6). It runs in this process and
// gates itself on IsLeader.
type Sidecar interface {
	Start(ctx context.Context)
	Stop(ctx context.Context) error
}

// Deps is ControllerDeps.
type Deps struct {
	Store    Store
	Repo     Repo
	Metrics  adapters.MetricsProvider
	Opening  OpeningJob
	Recovery RecoveryJob
	// Events: nil = no events in the status JSON.
	Events adapters.EventAvailabilitySource
	// Clock is the wall clock for transitions and stats windows (nil = time.Now). Lua keeps using Redis TIME.
	Clock func() time.Time
	// ID is the leader id; "" = DefaultLeaderID().
	ID     string
	Logger *slog.Logger
	// Qid "" = "main".
	Qid string
	// LeaderTTL 0 = LeaderTTL (3 s); Interval 0 = 1 s.
	LeaderTTL time.Duration
	Interval  time.Duration
	Sidecars  []Sidecar
	// WriterLag reads the ticket writers' lag (§9.2), a global main-keyed hash (wr:main:writerLag);
	// nil = Store (right for the main queue).
	WriterLag WriterLagReader
	// AutoResumeHealthy is WR_AUTO_RESUME_HEALTHY_S: how long the cause of an automatic hard pause must stay healthy
	// before the leader clears it (auto_resume.go). 0 = never (the zero value: tests opt in).
	AutoResumeHealthy time.Duration
}

// WriterLagReader is the main queue's Store as checkWriterLag sees it.
type WriterLagReader interface {
	MaxWriterLagMs(ctx context.Context, nowMs, staleMs int64) (int64, error)
}

// TickInterval is the default loop period.
const TickInterval = time.Second

// Controller is spec 06 §6. One leader at a time drives the queue: a drift-compensated 1 s loop, each
// tick running the §6.1 steps against Redis (Lua, leader-checked) with PG as the durable copy.
type Controller struct {
	store    Store
	repo     Repo
	metrics  adapters.MetricsProvider
	opening  OpeningJob
	recovery RecoveryJob
	events   adapters.EventAvailabilitySource
	clock    func() time.Time
	log      *slog.Logger
	qid      string
	interval time.Duration
	lock     *LeaderLock
	sidecars []Sidecar
	lag      WriterLagReader

	// errorCount: ticks that failed (Redis errors etc.). PG errors are absorbed and drive the outage brake.
	errorCount atomic.Int64
	// reconcileSkipped: ticket rows the Redis → PG reconcile skipped (PG refused their data)
	reconcileSkipped atomic.Int64

	// loop
	mu       sync.Mutex // guards running, stopLoop, hardStop, loopDone
	running  bool
	stopLoop context.CancelFunc
	hardStop context.CancelFunc
	loopDone chan struct{}
	tickMu   sync.Mutex // one tick at a time, across loops (a restarted loop waits for the in-flight tick)
	// tickFn is TickOnce; tests wrap it (vi.spyOn(c, 'tickOnce')).
	tickFn func(ctx context.Context) (TickReport, error)

	// background jobs
	jobs              sync.WaitGroup
	leaderMu          sync.Mutex
	leaderCtx         context.Context // cancelled when leadership is lost or on Stop; handed to jobs
	leaderCancel      context.CancelFunc
	openingInFlight   atomic.Bool
	recoveryInFlight  atomic.Bool
	reconcileInFlight atomic.Bool

	// Everything below is touched by the tick only (one at a time, tickMu / direct TickOnce calls).

	// per-leadership memory
	leaderTicks int
	lastTickAt  *int64
	steps       []int64
	brake       *core.BrakeState

	// PG durability
	now              int64
	pgDownSince      *int64
	pgWriteFailed    bool
	autoPausePending *autoPause
	// pendingServing: serving-log rows not written yet (PG slow or down), oldest first
	pendingServing []pg.ServingLogRow
	// pgWritesOK: PG writes of the current tick that succeeded (the auto-resume window's write check)
	pgWritesOK int
	// pgFailsTick: PG calls of the current tick that failed (not merely cut short by the tick budget)
	pgFailsTick int
	// window: the healthy streak an automatic hard pause waits for (auto_resume.go)
	window           healthWindow
	autoMu           sync.Mutex
	autoHardPausedAt *int64 // guarded by autoMu (read from other goroutines)
}

type autoPause struct {
	sessionID  string
	pausedAtMs int64
	details    map[string]any
}

// New builds the controller; it does nothing until Start (or TickOnce).
func New(d Deps) *Controller {
	c := &Controller{
		store: d.Store, repo: newTickRepo(d.Repo), metrics: d.Metrics, opening: d.Opening, recovery: d.Recovery, events: d.Events,
		clock: d.Clock, log: d.Logger, qid: d.Qid, interval: d.Interval, sidecars: d.Sidecars, lag: d.WriterLag,
		window: healthWindow{need: d.AutoResumeHealthy.Milliseconds()},
	}
	if c.lag == nil {
		c.lag = d.Store
	}
	if c.clock == nil {
		c.clock = time.Now
	}
	if c.log == nil {
		c.log = slog.Default().With("component", "controller")
	}
	if c.qid == "" {
		c.qid = "main"
	}
	if c.interval <= 0 {
		c.interval = TickInterval
	}
	id := d.ID
	if id == "" {
		id = DefaultLeaderID()
	}
	c.lock = NewLeaderLock(d.Store, id, d.LeaderTTL)
	c.tickFn = c.TickOnce
	return c
}

func (c *Controller) ID() string { return c.lock.ID() }

// IsLeader: true while this instance holds the leader lock (as of its last tick). Safe from any goroutine.
func (c *Controller) IsLeader() bool { return c.lock.IsHeld() }

// ErrorCount is the number of ticks that failed.
func (c *Controller) ErrorCount() int64 { return c.errorCount.Load() }

// AutoHardPausedAt: Redis-clock ms when this controller set hardPause because PG was unwritable (or the
// ticket writers lagged); nil otherwise.
func (c *Controller) AutoHardPausedAt() *int64 {
	c.autoMu.Lock()
	defer c.autoMu.Unlock()
	if c.autoHardPausedAt == nil {
		return nil
	}
	v := *c.autoHardPausedAt
	return &v
}

func (c *Controller) setAutoHardPausedAt(v *int64) {
	c.autoMu.Lock()
	defer c.autoMu.Unlock()
	c.autoHardPausedAt = v
}

// Running reports whether the loop is started (Start called, Stop not yet).
func (c *Controller) Running() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.running
}

// ---------- loop ----------

// Start runs the tick loop and the sidecars in background goroutines. A second Start while running is a
// no-op. ctx bounds the loop: once it is done no further tick starts (Stop is still needed to stop the
// jobs and sidecars). Never returns an error today; the signature leaves room for one.
func (c *Controller) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running {
		return nil
	}
	c.running = true
	sched, stopLoop := context.WithCancel(ctx)
	// in-flight ticks finish on Stop like the TS (awaited, not aborted); only Stop's deadline cancels them
	io, hardStop := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	c.stopLoop, c.hardStop, c.loopDone = stopLoop, hardStop, done
	go c.loop(sched, io, done)
	for _, s := range c.sidecars {
		s.Start(ctx)
	}
	return nil
}

// Stop ends the loop after the in-flight tick, cancels the jobs' ctx (lost leadership semantics) and stops
// the sidecars, then waits for all of it. When ctx is done first, the in-flight tick's I/O is cancelled
// and ctx.Err() is returned. The leader lock is not released (a dying process does not either; it
// expires after LeaderTTL).
func (c *Controller) Stop(ctx context.Context) error {
	c.mu.Lock()
	c.running = false
	stopLoop, hardStop, done := c.stopLoop, c.hardStop, c.loopDone
	c.stopLoop = nil
	c.mu.Unlock()
	if stopLoop != nil {
		stopLoop()
	}
	c.abortLeadership()
	c.markAutoPaused(false) // a stopped role leads nothing: its queue leaves dticket_wr_auto_hard_paused

	var wg sync.WaitGroup
	errs := make([]error, len(c.sidecars))
	for i, s := range c.sidecars {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = s.Stop(ctx)
		}()
	}
	all := make(chan struct{})
	go func() {
		if done != nil {
			<-done
		}
		// the in-flight tick may have started a job on a fresh leadership ctx after the abort above (and marked its
		// queue auto-paused again)
		c.abortLeadership()
		c.markAutoPaused(false)
		c.jobs.Wait()
		wg.Wait()
		close(all)
	}()
	select {
	case <-all:
		if hardStop != nil {
			hardStop()
		}
		return errors.Join(errs...)
	case <-ctx.Done():
		if hardStop != nil {
			hardStop()
		}
		return fmt.Errorf("controller stop: %w", ctx.Err())
	}
}

// loop is the drift-compensated schedule: aim at fixed slots; after a long stall, restart from now
// instead of bursting.
func (c *Controller) loop(sched, io context.Context, done chan struct{}) {
	defer close(done)
	next := time.Now()
	for {
		if sched.Err() != nil {
			return
		}
		// a tick from a previous Start may still be running: never overlap it
		c.tickMu.Lock()
		if sched.Err() != nil {
			c.tickMu.Unlock()
			return
		}
		c.safeTick(io)
		c.tickMu.Unlock()
		if sched.Err() != nil {
			return
		}
		now := time.Now()
		next = next.Add(c.interval)
		if next.Before(now) {
			next = now
		}
		t := time.NewTimer(next.Sub(now))
		select {
		case <-sched.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (c *Controller) safeTick(ctx context.Context) {
	defer func() {
		if p := recover(); p != nil {
			n := c.errorCount.Add(1)
			c.log.Error("controller tick failed", "err", fmt.Sprint(p), "errors", n)
		}
	}()
	if _, err := c.tickFn(ctx); err != nil {
		n := c.errorCount.Add(1)
		c.log.Error("controller tick failed", "err", err, "errors", n)
	}
}

// ---------- jobs ----------

// jobCtx is the leadership ctx (created on demand; TS `leaderAbort ??= new AbortController()`).
func (c *Controller) jobCtx() context.Context {
	c.leaderMu.Lock()
	defer c.leaderMu.Unlock()
	if c.leaderCtx == nil {
		c.leaderCtx, c.leaderCancel = context.WithCancel(context.Background())
	}
	return c.leaderCtx
}

func (c *Controller) abortLeadership() {
	c.leaderMu.Lock()
	defer c.leaderMu.Unlock()
	if c.leaderCancel != nil {
		c.leaderCancel()
	}
	c.leaderCtx, c.leaderCancel = nil, nil
}

// runJob runs fn in its own goroutine; inFlight is cleared when it ends (after the failure is logged).
func (c *Controller) runJob(inFlight *atomic.Bool, what string, attrs []any, fn func(ctx context.Context) error) {
	ctx := c.jobCtx()
	c.jobs.Add(1)
	go func() {
		defer c.jobs.Done()
		defer inFlight.Store(false)
		defer func() {
			if p := recover(); p != nil {
				c.log.Error(what+" job failed", append([]any{"err", fmt.Sprint(p)}, attrs...)...)
			}
		}()
		if err := fn(ctx); err != nil {
			c.log.Error(what+" job failed", append([]any{"err", err}, attrs...)...)
		}
	}()
}

// ---------- controller role wiring (controller.module.ts) ----------

// RoleOptions is ControllerRoleOptions.
type RoleOptions struct {
	Redis   *redis.Client
	Pool    *pgxpool.Pool
	Metrics adapters.MetricsProvider
	// Opening / Recovery: nil = WrOpeningJob / WrRecoveryJob on this role's store and repo.
	Opening  OpeningJob
	Recovery RecoveryJob
	// RedisEvents: failover/reboot events (§9.1) for the default recovery job; nil = a private sink.
	// `POST /internal/redis-events` reaches the controller through Redis (failoverEvent), not this sink.
	RedisEvents *adapters.RedisEventSink
	Events      adapters.EventAvailabilitySource
	Qid         string
	Logger      *slog.Logger
	// ID: leader id; "" = DefaultLeaderID().
	ID string
	// OrderEventsMode is WR_ORDER_EVENTS: kafka (the zero value) = no OrderConsumer sidecar (cmd/queue runs the
	// waitingroom.orders consumer with an OrderSink) and CarriedOrders reads the projection; outbox = the main
	// role polls commerce.outbox (OrderEvents) and CarriedOrders joins commerce's tables.
	OrderEventsMode OrderEvents
	// OrderEvents: order.paid source for the outbox OrderConsumer (§7.6); nil = the PG outbox.
	OrderEvents adapters.OrderEventSource
	Clock       func() time.Time
	// Stores: the per-queue stores shared by the roles of one process; nil = a private registry.
	Stores *store.Registry
	// AutoResumeHealthy is Deps.AutoResumeHealthy (WR_AUTO_RESUME_HEALTHY_S; 0 = off).
	AutoResumeHealthy time.Duration
}

// NewRole wires one queue's controller (WR_ROLE=controller runs one per live queue, see Supervisor):
// store, repo and the controller. Under WR_ORDER_EVENTS=outbox the `main` role also carries the process's one
// OrderConsumer sidecar (all queues, one cursor), which polls only while that role leads.
func NewRole(o RoleOptions) (*Controller, error) {
	if o.Redis == nil || o.Pool == nil {
		return nil, errors.New("controller: Redis and Pool are required")
	}
	qid := o.Qid
	if qid == "" {
		qid = "main"
	}
	stores := o.Stores
	if stores == nil {
		stores = store.NewRegistry(o.Redis)
	}
	st := stores.For(qid)
	repo := pg.NewRepo(o.Pool)
	if o.OrderEventsMode.Outbox() {
		repo.WithCommerceCarried()
	}
	opening := o.Opening
	if opening == nil {
		opening = NewOpeningJob(OpeningDeps{Store: st, Repo: repo, Qid: qid, Logger: o.Logger})
	}
	recovery := o.Recovery
	if recovery == nil {
		recovery = NewRecoveryJob(RecoveryDeps{Store: st, Repo: repo, Opening: opening, Sink: o.RedisEvents, Qid: qid,
			Logger: o.Logger})
	}
	src := o.OrderEvents
	if src == nil {
		src = adapters.NewPgOutboxSource(o.Pool)
	}
	var ctl *Controller
	var sidecars []Sidecar
	if qid == core.MainQid && o.OrderEventsMode.Outbox() {
		sidecars = append(sidecars, NewOrderConsumer(OrderConsumerDeps{
			Stores: stores, Repo: repo, Source: src, Logger: o.Logger,
			IsLeader: func() bool { return ctl != nil && ctl.IsLeader() },
		}))
	}
	ctl = New(Deps{
		Store: st, Repo: repo, Metrics: o.Metrics, Opening: opening, Recovery: recovery, Events: o.Events,
		Qid: qid, Logger: o.Logger, ID: o.ID, Clock: o.Clock, Sidecars: sidecars, WriterLag: stores.For(core.MainQid),
		AutoResumeHealthy: o.AutoResumeHealthy,
	})
	return ctl, nil
}
