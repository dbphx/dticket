package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"time"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// TickReport is what one tick did (the metrics hook, §10).
type TickReport struct {
	Leader           bool
	State            core.WrState
	Step             int64
	Serving          int64
	Issued           int64
	BrakeFactor      float64
	Transitioned     *[2]core.WrState
	OpeningTriggered bool
	Recovering       bool
	HardPause        bool
	// Carried: buyers already in the checkout without an admission, counted in `active` (syncCarried)
	Carried int64
}

// SystemActor is audit_log.actor for actions the controller takes on its own.
const SystemActor = "00000000-0000-0000-0000-000000000000"

const (
	ceilingLowWater  = 25_000 // §5.5
	ceilingBlock     = 50_000
	pgOutagePauseMs  = 30_000 // §9.2
	writerLagPauseMs = 30_000 // §9.2: ticket writer (queue-http) lag
	everyNTicks      = 5      // brake + holdsUsed sync + ticket reconcile
	advanceWindow    = 30     // ticks averaged into advancePerSec
	maxDtMs          = 5_000  // upper bound on one tick's activeClock increment: a stalled process never jumps the window
)

// AdvancePerSec is the mean actual step over the last 30 ticks (people called per second). Call it between
// ticks (it reads tick-owned memory).
func (c *Controller) AdvancePerSec() float64 {
	if len(c.steps) == 0 {
		return 0
	}
	var sum int64
	for _, s := range c.steps {
		sum += s
	}
	return float64(sum) / float64(len(c.steps))
}

// TickOnce runs one tick (§6.1). Redis errors fail the tick; PG errors are absorbed and drive the §9.2
// outage brake instead. The loop calls it one at a time; a direct caller must not overlap it with a
// running loop.
func (c *Controller) TickOnce(ctx context.Context) (TickReport, error) {
	started := time.Now()
	ctx = withTickBudget(ctx, started)
	now := c.clock().UnixMilli()
	c.now = now

	// 1. leader
	leader, gained, err := c.lock.Ensure(ctx)
	if err != nil {
		return TickReport{}, err
	}
	if !leader {
		c.resetLeadership()
		cfg, err := c.store.ReadCfg(ctx)
		if err != nil {
			return TickReport{}, err
		}
		r := TickReport{State: core.StateOff, BrakeFactor: 1}
		if cfg != nil {
			r.State, r.BrakeFactor = cfg.State, cfg.BrakeFactor
		}
		return r, nil
	}
	if gained {
		c.resetLeadership()
		c.log.Info("became leader", "id", c.ID())
	}
	c.jobCtx()
	// a tick slowed by PG (at most TickPGBudget) leaves the lease renewed, whichever way it returns (review round 1)
	defer func() {
		if time.Since(started) > c.lock.ttl/3 {
			if leader, _, err := c.lock.Ensure(ctx); err == nil && !leader {
				c.resetLeadership()
			}
		}
	}()
	c.leaderTicks++
	c.pgWritesOK, c.pgFailsTick = 0, 0
	dtMs := int64(c.interval / time.Millisecond)
	if c.lastTickAt != nil {
		dtMs = min(maxDtMs, max(0, now-*c.lastTickAt))
	}
	c.lastTickAt = &now

	// 2. recovery (§9.1) runs as a job; ticks keep renewing the lock and skip everything else meanwhile
	// (no PG reads while it runs)
	recovering := TickReport{Leader: true, State: core.StateRecovering, BrakeFactor: 1, Recovering: true}
	if c.recoveryInFlight.Load() {
		c.window.reset() // the auto-resume window restarts after a recovery
		return recovering, nil
	}

	// Pending PG writes first, so a PG that just came back sees them before we read it. The session read
	// serves both the recovery check and the version sync (3).
	c.flushAutoPause(ctx)
	session, known := pgRead(c, func() (*pg.SessionRow, error) { return c.repo.LiveSession(ctx, c.qid) })
	if known && session != nil {
		need, err := c.recovery.Needed(ctx, session)
		if err != nil {
			return TickReport{}, err
		}
		if need {
			if err := c.startRecovery(ctx); err != nil {
				return TickReport{}, err
			}
			return recovering, nil
		}
	}

	// 3. version sync
	if known && session == nil {
		if err := c.endIfPgEnded(ctx); err != nil {
			return TickReport{}, err
		}
		// the session has ENDED (or there is none): its carried buyers no longer count anywhere
		if err := c.clearCarried(ctx); err != nil {
			return TickReport{}, err
		}
		if err := c.writeStatus(ctx, BuildOffStatus(now, c.qid)); err != nil {
			return TickReport{}, err
		}
		c.pushStep(0)
		return TickReport{Leader: true, State: core.StateOff, BrakeFactor: 1}, nil
	}
	cfg, err := c.store.ReadCfg(ctx)
	if err != nil {
		return TickReport{}, err
	}
	if session != nil {
		if cfg, err = c.syncCfg(ctx, cfg, session); err != nil {
			return TickReport{}, err
		}
		// re-read: the opening job / admin may have moved state or gen since the snapshot above
		if cfg, err = c.store.ReadCfg(ctx); err != nil {
			return TickReport{}, err
		}
		// admin state changes (PG only) reach Redis through the leader's CAS transition
		if cfg != nil {
			applied, err := c.applyPgState(ctx, *cfg, session)
			if err != nil {
				return TickReport{}, err
			}
			if applied {
				if cfg, err = c.store.ReadCfg(ctx); err != nil {
					return TickReport{}, err
				}
			}
		}
		if cfg != nil {
			c.reconcilePgState(ctx, *cfg, session)
		}
	}
	if cfg == nil {
		c.log.Warn("no cfg in Redis and PG unreachable; idle tick")
		c.pushStep(0)
		return TickReport{Leader: true, State: core.StateOff, BrakeFactor: 1}, nil
	}
	cur := *cfg

	// 6. prune active, bring the carried buyers up to date (before anything below can open admissions), then
	// one consistent read of the counters
	if _, err := c.store.PruneActive(ctx, c.ID()); err != nil {
		return TickReport{}, err
	}
	// GO-API-142: drop no-shows from the line so redeem's FIFO check (§7.3 step 10a) stays on its fast path
	// Best-effort: a failed prune only makes redeem's check more conservative, so it must not stop the tick
	// (the advance below); only a lost lead ends it.
	if _, err := c.store.PruneLine(ctx, c.ID()); err != nil {
		if errors.Is(err, store.ErrNotLeader) {
			return TickReport{}, err
		}
		c.log.Warn("prune line failed; tick continues", "err", err.Error())
	}
	if err := c.syncCarried(ctx, cur.SessionID); err != nil {
		return TickReport{}, err
	}
	cnt, err := c.store.Counters(ctx)
	if err != nil {
		return TickReport{}, err
	}

	// 5. time-based transitions (§4.2)
	from := cur.State
	var to core.WrState
	var pgState core.SessionState
	var pgFrom []core.SessionState
	openingTriggered := false
	sessState := core.SessionState("")
	if session != nil {
		sessState = session.State
	}
	switch {
	case from == core.StateOff && sessState == core.SessionScheduled && now >= cur.PrequeueAt:
		to, pgState, pgFrom = core.StatePrequeue, core.SessionPrequeue, []core.SessionState{core.SessionScheduled}
	case (from == core.StatePrequeue && (now >= cur.OpensAt || sessState == core.SessionOpening)) || from == core.StateOpening:
		// (PG OPENING while Redis PREQUEUE = an admin `open` before opensAt)
		// The job seals the pre-queue and sets OPENING in one Lua (§6.2 step 1). Writing OPENING here first
		// would let joins take numbers below the pre-queue block. OPENING without a running job = failover.
		openingTriggered = c.triggerOpening()
	case (from == core.StateActive || from == core.StatePaused) && cur.ClosesAt != nil && now >= *cur.ClosesAt:
		// OPENING: backstop for a missed OPENING → ACTIVE write (reconcilePgState normally fixes it first)
		to, pgState = core.StateDraining, core.SessionDraining
		pgFrom = []core.SessionState{core.SessionActive, core.SessionPaused, core.SessionOpening}
	case from == core.StateDraining && cnt.Serving >= cnt.Issued && cnt.Admitted() == 0:
		// (carried buyers do not keep a draining queue open: they never needed it)
		// ACTIVE/PAUSED too: the DRAINING write may have been missed (reconcilePgState not yet run)
		to, pgState = core.StateOff, core.SessionEnded
		pgFrom = []core.SessionState{core.SessionDraining, core.SessionActive, core.SessionPaused, core.SessionOpening}
	}
	var transitioned *[2]core.WrState
	if to != "" && pgState != "" {
		// CAS on the from-state: a concurrent writer (opening job, admin) wins and we retry next tick
		ok, err := c.store.Transition(ctx, c.ID(), from, to, store.CfgPatch{})
		if err != nil {
			return TickReport{}, err
		}
		if ok {
			cur.State = to
			transitioned = &[2]core.WrState{from, to}
			c.log.Info("state transition", "from", from, "to", to, "sessionId", cur.SessionID)
			sid := cur.SessionID
			// CAS in PG too: an admin change (e.g. `end`) wins and the next tick converges Redis to it.
			// A PG error → reconcilePgState retries.
			applied := true
			c.pgWrite(func() error {
				var err error
				applied, err = c.repo.UpdateSessionState(ctx, sid, pgState, pgFrom)
				return err
			})
			if !applied {
				c.log.Warn("PG state changed concurrently (admin); Redis follows next tick", "sessionId", sid, "to", pgState)
			}
			if pgState == core.SessionEnded {
				// after the PG write, and never failing the tick: PG must reach ENDED whatever Redis does here;
				// a failed clear is retried by every later tick with no live session
				if err := c.clearCarried(ctx); err != nil {
					c.log.Warn("session ended: clearing the carried buyers failed; a later tick retries", "err", err.Error())
				} else {
					cnt.ActiveCount, cnt.Carried = max(0, cnt.ActiveCount-cnt.Carried), 0
				}
			}
		} else {
			c.log.Warn("transition lost a race; state changed concurrently", "from", from, "to", to)
		}
	}

	// GO-API-124 F3: a tick slowed by PG (bounded by TickPGBudget) renews its lease before it writes N, so the
	// lease never runs out under a working leader; a lost lease ends the tick here
	if time.Since(started) > c.lock.ttl/3 {
		if leader, _, err := c.lock.Ensure(ctx); err != nil || !leader {
			c.resetLeadership()
			return TickReport{State: cur.State, BrakeFactor: cur.BrakeFactor}, err
		}
	}

	// 4 + 7. activeClock and N in one leader-checked Lua
	var step int64
	serving, activeClock := cnt.Serving, cnt.ActiveClock
	st := cur.State
	advancing := st == core.StateActive || st == core.StateDraining || st == core.StatePaused
	if advancing {
		// activeClock stops in hardPause and RECOVERING; RECOVERING never reaches here
		counting := !cur.HardPause
		frozen := st == core.StatePaused || cur.HardPause
		var want int64
		if !frozen {
			if want, err = c.wantStep(ctx, cur, cnt, now); err != nil {
				return TickReport{}, err
			}
		}
		// §6.3 last note: inside a recovery gap (numbers nobody holds) advance.lua jumps to its end instead
		sv, ac, err := c.store.Advance(ctx, c.ID(), want, dtMs, counting, !frozen)
		if err != nil {
			return TickReport{}, err
		}
		step, serving, activeClock = sv-cnt.Serving, sv, ac
	}
	c.pushStep(step)

	// 8. ceiling (§5.5): PG first, then Redis
	if cnt.Ceiling-cnt.Issued < ceilingLowWater {
		target := cnt.Issued + ceilingBlock
		sid := cur.SessionID
		if c.pgWrite(func() error { return c.repo.RaiseCeiling(ctx, sid, target) }) {
			if _, err := c.store.SetCeiling(ctx, c.ID(), target); err != nil {
				return TickReport{}, err
			}
		}
	}

	// 9. status JSON (§7.1)
	events := c.listEvents(ctx)
	if err := c.writeStatus(ctx, BuildStatus(cur, StatusCounts{Serving: serving, Issued: cnt.Issued, AdvancePerSec: c.AdvancePerSec()},
		events, now, c.qid)); err != nil {
		return TickReport{}, err
	}

	// 10. serving log; every 5 ticks: brake (§6.4) and holdsUsed sync (§9.1)
	if advancing {
		c.pendingServing = append(c.pendingServing, pg.ServingLogRow{SessionID: cur.SessionID, ActiveClockMs: activeClock,
			Serving: serving, Issued: cnt.Issued})
	}
	c.flushServingLog(ctx)
	if c.leaderTicks%everyNTicks == 0 {
		if cur, err = c.updateBrake(ctx, cur, now); err != nil {
			return TickReport{}, err
		}
		if err := c.syncHoldsUsed(ctx, cur, now); err != nil {
			return TickReport{}, err
		}
		if cur, err = c.checkWriterLag(ctx, cur); err != nil {
			return TickReport{}, err
		}
		// chaos CH-14: Redis → PG for entries the writers may not have flushed (reconcile.go)
		c.kickReconcile()
	}

	// §9.2: PG unwritable ≥ 30 s → hardPause; cleared by itself once the cause has been healthy for
	// WR_AUTO_RESUME_HEALTHY_S (GO-API-136, auto_resume.go), and the leader's health report
	if cur, err = c.checkPgOutage(ctx, cur, now); err != nil {
		return TickReport{}, err
	}
	if cur, err = c.checkAutoResume(ctx, cur, session, now); err != nil {
		return TickReport{}, err
	}

	// 11. metrics: no sink yet (spec §10); the TickReport is the hook.
	return TickReport{
		Leader: true, State: cur.State, Step: step, Serving: serving, Issued: cnt.Issued, BrakeFactor: cur.BrakeFactor,
		HardPause: cur.HardPause, Transitioned: transitioned, OpeningTriggered: openingTriggered, Carried: cnt.Carried,
	}, nil
}

// syncCarried (spec 06 §6): buyers who took a hold while the waiting room was off count against maxActive.
// Every leader tick of a live session mirrors PG's carried orders for this queue into `active` (carry:{orderId},
// score = hold expiry): paid / expired / cancelled orders leave on the next tick. PG unreadable → the members
// already there stay and expire by their score (an outage never freezes admissions for longer than a hold).
func (c *Controller) syncCarried(ctx context.Context, sessionID string) error {
	rows, known := pgRead(c, func() ([]pg.CarriedOrder, error) { return c.repo.CarriedOrders(ctx, c.qid, sessionID) })
	if !known {
		c.log.Warn("carried orders unreadable; keeping the carried members until they expire")
		return nil
	}
	if len(rows) >= pg.MaxCarried {
		c.log.Warn("carried orders capped", "limit", pg.MaxCarried)
	}
	return syncCarriedRows(ctx, c.store, c.ID(), rows, c.log)
}

// clearCarried: the session ended; its carry: members leave `active` and `carried` (idempotent).
func (c *Controller) clearCarried(ctx context.Context) error {
	n, err := c.store.ClearCarried(ctx, c.ID())
	if err != nil {
		return err
	}
	if n > 0 {
		c.log.Info("session ended: carried buyers cleared", "removed", n)
	}
	return nil
}

// carriedSyncer is the store side of syncCarried (the tick's and the recovery job's store).
type carriedSyncer interface {
	SyncCarried(ctx context.Context, leaderID string, members map[string]int64) (added, removed int64, err error)
}

func syncCarriedRows(ctx context.Context, st carriedSyncer, leaderID string, rows []pg.CarriedOrder, log *slog.Logger) error {
	members := make(map[string]int64, len(rows))
	for _, r := range rows {
		members[r.OrderID] = r.ExpiresAtMs
	}
	added, removed, err := st.SyncCarried(ctx, leaderID, members)
	if err != nil {
		return err
	}
	if added > 0 || removed > 0 {
		log.Info("carried buyers synced", "added", added, "removed", removed, "carried", len(members))
	}
	return nil
}

// ---------- steps ----------

func (c *Controller) writeStatus(ctx context.Context, s StatusJSON) error {
	b, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("status json: %w", err)
	}
	_, err = c.store.WriteStatus(ctx, c.ID(), string(b))
	return err
}

func (c *Controller) resetLeadership() {
	c.abortLeadership()
	// whatever we still owed PG belongs to the leadership we lost; the next leader works from PG/Redis
	c.autoPausePending = nil
	c.window.reset()
	c.markAutoPaused(false)
	c.leaderTicks = 0
	c.lastTickAt = nil
	c.steps = nil
	c.brake = nil
}

func (c *Controller) pushStep(step int64) {
	c.steps = append(c.steps, step)
	if len(c.steps) > advanceWindow {
		c.steps = c.steps[1:]
	}
}

func (c *Controller) startRecovery(ctx context.Context) error {
	reason, err := c.recoveryReason(ctx)
	if err != nil {
		return err
	}
	c.recoveryInFlight.Store(true)
	c.log.Warn("recovery needed", "reason", reason)
	jc := JobCtx{LeaderID: c.ID()}
	c.runJob(&c.recoveryInFlight, "recovery", []any{"reason", reason}, func(jctx context.Context) error {
		return c.recovery.Run(jctx, reason, jc)
	})
	return nil
}

// recoveryReason: Needed only says yes/no; tell the job which §9.1 trigger we can see.
func (c *Controller) recoveryReason(ctx context.Context) (RecoveryReason, error) {
	boot, err := c.store.BootExists(ctx)
	if err != nil {
		return "", err
	}
	if !boot {
		return RecoveryBootMissing, nil
	}
	cfg, err := c.store.ReadCfg(ctx)
	if err != nil {
		return "", err
	}
	if cfg != nil && cfg.SessionID != "" {
		sid := cfg.SessionID
		last, _ := pgRead(c, func() (*pg.LatestServing, error) { return c.repo.LatestServing(ctx, sid) })
		if last != nil {
			cnt, err := c.store.Counters(ctx)
			if err != nil {
				return "", err
			}
			if cnt.Issued < last.Issued {
				return RecoveryIssuedRegressed, nil
			}
		}
	}
	return RecoveryFailoverEvent, nil
}

func (c *Controller) triggerOpening() bool {
	if !c.openingInFlight.CompareAndSwap(false, true) {
		return false
	}
	jc := JobCtx{LeaderID: c.ID()}
	c.runJob(&c.openingInFlight, "opening", nil, func(jctx context.Context) error { return c.opening.Run(jctx, jc) })
	return true
}

// syncCfg is step 3. `updated_at` (ms) is the version. For the same session only the PG-owned params are
// patched (never state/gen/epoch, nor brakeFactor unless autoBrake is off). A missing cfg or a new session
// is seeded with a full WriteCfg.
func (c *Controller) syncCfg(ctx context.Context, cfg *store.WrCfg, s *pg.SessionRow) (*store.WrCfg, error) {
	version := s.UpdatedAt.UnixMilli()
	same := cfg != nil && cfg.SessionID == s.ID
	if same && cfg.Version >= version {
		return cfg, nil
	}
	var prev *store.WrCfg
	if same {
		prev = cfg
	}
	hardPause := c.syncedHardPause(prev, s)
	params := SessionParams(s)
	params.HardPause = &hardPause
	// an automatic pause ends only with it (an admin resume newer than the pause)
	if same && cfg.AutoHardPausedAt != nil && !hardPause {
		params.AutoHardPausedAt = store.Null[int64]()
	}
	var next store.WrCfg
	if same {
		patch := params
		if !s.AutoBrake {
			patch.BrakeFactor = store.Ptr(1.0)
		}
		ok, err := c.store.PatchCfg(ctx, c.ID(), patch)
		if err != nil {
			return nil, err
		}
		if !ok {
			return cfg, nil
		}
		next = ApplyPatch(*cfg, patch)
	} else {
		// seeding: nothing else owns this cfg yet
		var gen int64
		if cfg != nil {
			gen = cfg.Gen
		}
		next = CfgFromSession(s, CfgOverrides{Gen: &gen})
		next.HardPause = hardPause
		// a different session: the old session's keys carry no epoch, so they all go (between sessions only)
		var seeded bool
		var err error
		if cfg == nil {
			seeded, err = c.store.WriteCfg(ctx, next, c.ID())
		} else {
			seeded, err = c.store.ResetForSession(ctx, c.ID(), next)
		}
		if err != nil {
			return nil, err
		}
		if !seeded {
			return cfg, nil
		}
		if cfg != nil {
			c.log.Info("new session: Redis keys of the previous session reset", "from", cfg.SessionID, "to", s.ID)
		}
		c.brake = nil
	}
	if !next.HardPause {
		c.setAutoHardPausedAt(nil) // an admin resumed
	}
	c.log.Info("cfg synced from PG", "sessionId", s.ID, "version", version)
	return &next, nil
}

// syncedHardPause is the hardPause to sync from PG. PG `hard_pause` wins when true. When false, an
// automatic hard-pause in Redis (`autoHardPausedAt`) is kept unless PG holds an admin resume
// (`hard_pause_cleared_at`) newer than it: an unrelated admin edit, or an auto-pause a dead leader never
// persisted, must not silently un-pause.
func (c *Controller) syncedHardPause(cfg *store.WrCfg, s *pg.SessionRow) bool {
	if s.HardPause || c.autoPausePending != nil {
		return true
	}
	if cfg == nil || !cfg.HardPause || cfg.AutoHardPausedAt == nil {
		return false
	}
	return !(s.HardPauseClearedAt != nil && s.HardPauseClearedAt.UnixMilli() > *cfg.AutoHardPausedAt)
}

// applyPgState: admin actions write PG `state` only. The allowed directions reach Redis through the
// leader-gated CAS: OFF → PREQUEUE (open-prequeue; or `open` from SCHEDULED, the opening job follows on the
// next tick), ACTIVE ⇄ PAUSED, ACTIVE/PAUSED → DRAINING. PREQUEUE → OPENING belongs to the opening job
// (step 5), → ENDED to endIfPgEnded. Anything else is left to the controller's own transitions.
func (c *Controller) applyPgState(ctx context.Context, cfg store.WrCfg, s *pg.SessionRow) (bool, error) {
	if cfg.SessionID != s.ID {
		return false, nil
	}
	from := cfg.State
	var to core.WrState
	switch {
	case from == core.StateOff && s.State == core.SessionPrequeue:
		to = core.StatePrequeue
	case from == core.StateOff && s.State == core.SessionOpening:
		// an admin `open` from SCHEDULED — unless the opening already ran (a batch exists): then Redis OFF
		// means the session ended while PG missed OPENING → ACTIVE, and reopening it would resurrect it
		// (reconcilePgState ends it in PG instead)
		batch, known := pgRead(c, func() (*pg.OpenBatchRow, error) { return c.repo.OpenBatch(ctx, s.ID) })
		if known && batch == nil {
			to = core.StatePrequeue
		}
	case from == core.StateActive && s.State == core.SessionPaused:
		to = core.StatePaused
	case from == core.StatePaused && s.State == core.SessionActive:
		to = core.StateActive
	case (from == core.StateActive || from == core.StatePaused) && s.State == core.SessionDraining:
		to = core.StateDraining
	}
	if to == "" {
		return false, nil
	}
	ok, err := c.store.Transition(ctx, c.ID(), from, to, store.CfgPatch{})
	if err != nil || !ok {
		return false, err
	}
	c.log.Info("state applied from PG (admin)", "from", from, "to", to, "sessionId", s.ID)
	return true, nil
}

// endIfPgEnded: no live session in PG; if Redis still runs a session PG has ENDED (admin `end`), CAS it to OFF.
func (c *Controller) endIfPgEnded(ctx context.Context) error {
	cfg, err := c.store.ReadCfg(ctx)
	if err != nil {
		return err
	}
	if cfg == nil || cfg.State == core.StateOff || cfg.SessionID == "" {
		return nil
	}
	sid := cfg.SessionID
	row, _ := pgRead(c, func() (*pg.SessionRow, error) { return c.repo.SessionByID(ctx, sid) })
	if row == nil || row.State != core.SessionEnded {
		return nil
	}
	ok, err := c.store.Transition(ctx, c.ID(), cfg.State, core.StateOff, store.CfgPatch{})
	if err != nil {
		return err
	}
	if ok {
		c.log.Info("session ended in PG: Redis state OFF", "from", cfg.State, "sessionId", sid)
	}
	// the gate's armed marker of this session goes with it (a later gate's marker stays; a failure only leaves a
	// marker the guard ignores once its projection holds this epoch)
	if _, err := c.store.Disarm(ctx, int64(row.Epoch), sid); err != nil {
		c.log.Warn("armed marker not cleared", "sessionId", sid, "err", err.Error())
	}
	return nil
}

func window(m map[store.StatsField]int64) core.Window { return store.StatsWindowOf(m) }

// wantStep is §6.3.
func (c *Controller) wantStep(ctx context.Context, cfg store.WrCfg, cnt store.Counters, now int64) (int64, error) {
	t := int64(math.Floor(float64(now) / 1000))
	w120, err := c.store.StatsWindow(ctx, t-120, t-20)
	if err != nil {
		return 0, err
	}
	// GO-API-124 F2: the show-up ratio from arrivals (not valve-1-capped redeems); the backlog is the door
	// (called buyers refused by valve 1 and still retrying), not an estimate that was ≈ 0 by construction
	ratio := core.PlanRatio(window(w120), float64(now-cfg.OpensAt)/1000)
	backlog := float64(cnt.Door)
	return int64(core.ComputeStep(core.StepInput{
		Rate: cfg.Rate, BrakeFactor: cfg.BrakeFactor, RedeemRatio: ratio, Backlog: backlog,
		Active: float64(cnt.ActiveCount), MaxActive: float64(cfg.MaxActive), Issued: float64(cnt.Issued), Serving: float64(cnt.Serving),
	})), nil
}

// updateBrake is §6.4. BrakeState lives in memory for the current leadership.
func (c *Controller) updateBrake(ctx context.Context, cfg store.WrCfg, now int64) (store.WrCfg, error) {
	var factor float64
	if !cfg.AutoBrake {
		c.brake = nil
		factor = 1
	} else {
		if c.brake == nil {
			b := core.BrakeState{Factor: cfg.BrakeFactor, LastChangeMs: now}
			if cfg.BrakeFactor == 0 {
				b.ZeroSinceMs = store.Ptr(now)
			}
			c.brake = &b
		}
		// metrics: the api's order-route health, global (wr:main:apiHealth), the same for every queue's role
		var h *core.Health
		if c.metrics != nil {
			var err error
			if h, err = c.metrics.Read(ctx); err != nil {
				c.log.Warn("health read failed", "err", err)
				h = nil
			}
		}
		next := core.NextBrake(*c.brake, h, now)
		c.brake = &next
		factor = next.Factor
	}
	if factor == cfg.BrakeFactor {
		return cfg, nil
	}
	ok, err := c.store.PatchCfg(ctx, c.ID(), store.CfgPatch{BrakeFactor: &factor})
	if err != nil || !ok {
		return cfg, err
	}
	next := cfg
	next.BrakeFactor = factor
	c.log.Warn("brakeFactor changed", "from", cfg.BrakeFactor, "to", factor)
	// §11.3: the report lists brake events (best effort; a failure feeds the PG outage streak)
	if sid := cfg.SessionID; sid != "" {
		details := map[string]any{"from": cfg.BrakeFactor, "to": factor, "autoBrake": cfg.AutoBrake}
		c.pgWrite(func() error { return c.repo.Audit(ctx, SystemActor, "WR_BRAKE", sid, details, nil) })
	}
	return next, nil
}

// syncHoldsUsed is §9.1: PG keeps holdsUsed within 5 s of Redis, only for the admission the entry
// currently holds.
func (c *Controller) syncHoldsUsed(ctx context.Context, cfg store.WrCfg, now int64) error {
	if cfg.SessionID == "" {
		return nil
	}
	rows, _ := pgRead(c, func() ([]pg.AdmissionHold, error) {
		return c.repo.ActiveAdmissionHolds(ctx, cfg.SessionID, time.UnixMilli(now))
	})
	if len(rows) == 0 {
		return nil
	}
	cids := make([]string, len(rows))
	for i, r := range rows {
		cids[i] = r.CustomerID
	}
	vals, err := c.store.ReadEntryHoldsUsed(ctx, cids)
	if err != nil {
		return err
	}
	var changed []pg.HoldsUsed
	for i, r := range rows {
		if i >= len(vals) {
			break
		}
		v := vals[i]
		if v != nil && v.Jti != nil && *v.Jti == r.JTI && v.HoldsUsed != int64(r.HoldsUsed) {
			changed = append(changed, pg.HoldsUsed{JTI: r.JTI, HoldsUsed: int(v.HoldsUsed)})
		}
	}
	if len(changed) > 0 {
		c.pgWrite(func() error { return c.repo.SyncHoldsUsed(ctx, changed) })
	}
	return nil
}

func (c *Controller) listEvents(ctx context.Context) []adapters.EventAvailability {
	if c.events == nil {
		return nil
	}
	l, err := c.events.List(ctx)
	if err != nil {
		c.log.Warn("event availability failed", "err", err)
		return nil
	}
	return l
}

// ---------- PG durability (§9.2) ----------

// reconcilePgState: PG catches up with a forward transition Redis already made (the PG write after the
// CAS failed, or the leader died in between). Only the controller-owned transitions; nothing ever moves back.
func (c *Controller) reconcilePgState(ctx context.Context, cfg store.WrCfg, s *pg.SessionRow) {
	if cfg.SessionID != s.ID {
		return
	}
	var want core.SessionState
	openingReconciled := false
	switch {
	case (cfg.State == core.StatePrequeue || cfg.State == core.StateOpening) && s.State == core.SessionScheduled:
		want = core.SessionPrequeue
	case cfg.State == core.StateDraining && (s.State == core.SessionActive || s.State == core.SessionPaused):
		want = core.SessionDraining
	case cfg.State == core.StateOff && s.State == core.SessionDraining:
		want = core.SessionEnded
	case s.State == core.SessionOpening && !c.openingInFlight.Load():
		// Redis finished the opening (finishOpening) but PG missed OPENING → ACTIVE (crash / leader loss in
		// between). Nothing re-runs the job from ACTIVE, so PG is caught up here. Redis OFF: the session has
		// since ended in Redis (applyPgState did not reopen it because a batch exists) → ENDED.
		switch cfg.State {
		case core.StateActive, core.StatePaused, core.StateDraining:
			want = core.SessionActive
		case core.StateOff:
			if b, _ := pgRead(c, func() (*pg.OpenBatchRow, error) { return c.repo.OpenBatch(ctx, s.ID) }); b != nil {
				want = core.SessionEnded
			}
		}
		openingReconciled = want != ""
	}
	if want == "" {
		return
	}
	// CAS on the state this snapshot saw: an admin write since then wins
	applied := false
	ok := c.pgWrite(func() error {
		var err error
		applied, err = c.repo.UpdateSessionState(ctx, s.ID, want, []core.SessionState{s.State})
		return err
	})
	if ok && applied {
		c.log.Info("PG session state caught up", "sessionId", s.ID, "from", s.State, "to", want)
		if openingReconciled {
			details := map[string]any{"from": s.State, "to": want, "redisState": cfg.State, "leaderId": c.ID()}
			c.pgWrite(func() error { return c.repo.Audit(ctx, SystemActor, "WR_OPENING_RECONCILED", s.ID, details, nil) })
		}
	}
}

func (c *Controller) checkPgOutage(ctx context.Context, cfg store.WrCfg, now int64) (store.WrCfg, error) {
	if c.pgDownSince == nil || !c.pgWriteFailed || now-*c.pgDownSince < pgOutagePauseMs {
		return cfg, nil
	}
	failingSince := *c.pgDownSince
	next, changed, err := c.autoHardPause(ctx, cfg, map[string]any{"reason": "PG_UNWRITABLE", "failingSinceMs": failingSince})
	if err != nil {
		return cfg, err
	}
	if changed {
		c.log.Error("PG unwritable for 30 s: hardPause set (P1); it resumes by itself once PG stays healthy (WR_AUTO_RESUME_HEALTHY_S)",
			"failingSinceMs", failingSince)
	}
	return next, nil
}

// checkWriterLag is §9.2: the ticket writers (queue-http, `wr:main:writerLag`, global: every queue's role
// reads it) are > 30 s behind → the same auto hard-pause. The stale cut-off uses the host wall clock, like the http role that stamps it.
func (c *Controller) checkWriterLag(ctx context.Context, cfg store.WrCfg) (store.WrCfg, error) {
	if cfg.HardPause || cfg.State == core.StateOff {
		return cfg, nil
	}
	lag, err := c.lag.MaxWriterLagMs(ctx, time.Now().UnixMilli(), store.WriterLagStaleMs)
	if err != nil {
		c.log.Warn("writer lag read failed", "err", err)
		return cfg, nil
	}
	if lag <= writerLagPauseMs {
		return cfg, nil
	}
	next, changed, err := c.autoHardPause(ctx, cfg, map[string]any{"reason": "WRITER_LAG", "writerLagMs": lag})
	if err != nil {
		return cfg, err
	}
	if changed {
		c.log.Error("ticket writer lag > 30 s: hardPause set (P1); it resumes by itself once the lag stays ≤ 30 s (WR_AUTO_RESUME_HEALTHY_S)",
			"writerLagMs", lag)
	}
	return next, nil
}

// autoHardPause sets hardPause + autoHardPausedAt in Redis (PatchCfg); the PG write and its audit stay
// pending until PG accepts them (flushAutoPause). Cleared by an admin resume newer than `autoHardPausedAt`
// (syncedHardPause), or by the leader itself once the cause stays healthy (checkAutoResume, GO-API-136).
func (c *Controller) autoHardPause(ctx context.Context, cfg store.WrCfg, details map[string]any) (store.WrCfg, bool, error) {
	if cfg.HardPause {
		return cfg, false, nil
	}
	// Redis TIME, not this host's clock: the admin service stamps hard_pause_cleared_at from the same clock,
	// so "resume newer than the pause" never depends on skew between the controller and http hosts
	now, err := c.store.RedisTimeMs(ctx)
	if err != nil {
		return cfg, false, err
	}
	ok, err := c.store.PatchCfg(ctx, c.ID(), store.CfgPatch{HardPause: store.Ptr(true), AutoHardPausedAt: store.Some(now)})
	if err != nil || !ok {
		return cfg, false, err
	}
	c.setAutoHardPausedAt(&now)
	c.autoPausePending = &autoPause{sessionID: cfg.SessionID, pausedAtMs: now, details: details}
	next := cfg
	next.HardPause, next.AutoHardPausedAt = true, &now
	return next, true, nil
}

// flushAutoPause persists the automatic hardPause and its audit once PG accepts writes again.
func (c *Controller) flushAutoPause(ctx context.Context) {
	p := c.autoPausePending
	if p == nil {
		return
	}
	// conditional: an admin resume newer than the pause wins over this late write
	if !c.pgWrite(func() error {
		reason, _ := p.details["reason"].(string)
		_, err := c.repo.PersistAutoHardPause(ctx, p.sessionID, time.UnixMilli(p.pausedAtMs), reason)
		return err
	}) {
		return
	}
	details := maps.Clone(p.details)
	details["pausedAtMs"], details["leaderId"] = p.pausedAtMs, c.ID()
	if !c.pgWrite(func() error { return c.repo.Audit(ctx, SystemActor, "WR_AUTO_HARD_PAUSE", p.sessionID, details, nil) }) {
		return
	}
	c.autoPausePending = nil
	c.log.Info("auto hardPause persisted and audited", "details", details)
}

// maxPendingServing bounds the serving-log rows kept for a slow PG (about 10 minutes of ticks); older ones are
// dropped first (the log is a recovery aid, its latest rows matter most).
const maxPendingServing = 600

// flushServingLog writes the pending serving-log rows in order and keeps the ones a failed or skipped write
// left (review round 1, item 4: a row skipped because PG was slow is written on a later tick, no gap).
func (c *Controller) flushServingLog(ctx context.Context) {
	if n := len(c.pendingServing); n > maxPendingServing {
		c.pendingServing = c.pendingServing[n-maxPendingServing:]
	}
	for len(c.pendingServing) > 0 {
		row := c.pendingServing[0]
		if !c.pgWrite(func() error { return c.repo.AppendServingLog(ctx, row) }) {
			return
		}
		c.pendingServing = c.pendingServing[1:]
	}
}

func (c *Controller) pgWrite(fn func() error) bool {
	if err := fn(); err != nil {
		c.pgFailed(err, true)
		return false
	}
	c.pgWritesOK++
	c.pgDownSince = nil
	c.pgWriteFailed = false
	return true
}

// pgRead: known=false = PG error (unknown). A read success only ends a streak no write has failed in.
func pgRead[T any](c *Controller, fn func() (T, error)) (v T, known bool) {
	v, err := fn()
	if err != nil {
		c.pgFailed(err, false)
		var zero T
		return zero, false
	}
	if !c.pgWriteFailed {
		c.pgDownSince = nil
	}
	return v, true
}

func (c *Controller) pgFailed(err error, write bool) {
	if errors.Is(err, errTickBudget) {
		// PG answered earlier calls of this tick: slow, not down (review round 1, item 4)
		c.log.Warn("PG slow: the tick's PG budget is spent, call skipped", "err", err, "write", write)
		return
	}
	c.pgFailsTick++
	if c.pgDownSince == nil {
		now := c.now
		c.pgDownSince = &now
	}
	if write {
		c.pgWriteFailed = true
	}
	c.log.Warn("PG call failed", "err", err, "write", write, "failingForMs", c.now-*c.pgDownSince)
}
