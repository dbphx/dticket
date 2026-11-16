import {
  computeBacklog, computeRedeemRatio, computeStep, nextBrake, toWrState,
  type BrakeState, type SessionState, type WrState,
} from '@dticket/wr-core';
import type { MetricsProvider } from '../adapters/metrics.js';
import type { EventAvailability, EventAvailabilitySource } from '../adapters/event-availability.js';
import type { WrRepo } from '../pg/repo.js';
import type { SessionRow } from '../pg/types.js';
import type { CfgPatch, Counters, WrCfg, WrStore } from '../redis/store.js';
import type { JobCtx, OpeningJob, RecoveryJob, RecoveryReason } from './jobs.js';
import { LEADER_TTL_MS, LeaderLock, defaultLeaderId } from './leader.js';
import { sessionParams } from './session-cfg.js';
import { buildOffStatus, buildStatus } from './status-builder.js';

export interface Logger {
  info(msg: string, meta?: unknown): void;
  warn(msg: string, meta?: unknown): void;
  error(msg: string, meta?: unknown): void;
}

const consoleLogger: Logger = {
  info: (m, x) => console.info(`[controller] ${m}`, x ?? ''),
  warn: (m, x) => console.warn(`[controller] ${m}`, x ?? ''),
  error: (m, x) => console.error(`[controller] ${m}`, x ?? ''),
};

export interface ControllerDeps {
  store: WrStore;
  repo: WrRepo;
  metrics: MetricsProvider;
  opening: OpeningJob;
  recovery: RecoveryJob;
  events?: EventAvailabilitySource;
  /** Wall clock in ms for transitions and stats windows. Lua keeps using Redis TIME. */
  clock?: () => number;
  id?: string;
  logger?: Logger;
  qid?: string;
  leaderTtlMs?: number;
  intervalMs?: number;
  /**
   * Started/stopped with the controller (e.g. OrderConsumer, §7.6). They run in this process and gate
   * themselves on `isLeader`.
   */
  sidecars?: { start(): void; stop(): Promise<void> }[];
}

export interface TickReport {
  leader: boolean;
  state: WrState;
  step: number;
  serving: number;
  issued: number;
  brakeFactor: number;
  transitioned?: [WrState, WrState];
  openingTriggered?: boolean;
  recovering?: boolean;
  hardPause?: boolean;
}

/** audit_log.actor for actions the controller takes on its own. */
export const SYSTEM_ACTOR = '00000000-0000-0000-0000-000000000000';
const CEILING_LOW_WATER = 25_000;   // §5.5
const CEILING_BLOCK = 50_000;
const PG_OUTAGE_PAUSE_MS = 30_000;  // §9.2
const WRITER_LAG_PAUSE_MS = 30_000; // §9.2: ticket writer (queue-http) lag
const EVERY_N_TICKS = 5;            // brake + holdsUsed sync
const ADVANCE_WINDOW = 30;          // ticks averaged into advancePerSec
/** Upper bound on one tick's activeClock increment, so a stalled process never jumps the window. */
const MAX_DT_MS = 5_000;

/**
 * Spec 06 §6. One leader at a time drives the queue: a drift-compensated 1 s loop, each tick running
 * the §6.1 steps against Redis (Lua, leader-checked) with PG as the durable copy.
 */
export class Controller {
  readonly id: string;
  /** Ticks that threw (Redis errors etc.). PG errors are absorbed and drive the outage brake instead. */
  errorCount = 0;
  /** Clock ms when this controller set hardPause because PG was unwritable; null otherwise. */
  autoHardPausedAt: number | null = null;

  private readonly store: WrStore;
  private readonly repo: WrRepo;
  private readonly metrics: MetricsProvider;
  private readonly opening: OpeningJob;
  private readonly recovery: RecoveryJob;
  private readonly events?: EventAvailabilitySource;
  private readonly clock: () => number;
  private readonly log: Logger;
  private readonly qid: string;
  private readonly intervalMs: number;
  private readonly lock: LeaderLock;

  // loop
  private running = false;
  /** Bumped by start()/stop(); a loop whose generation is stale exits (no two loops, ever). */
  private loopGen = 0;
  private timer: NodeJS.Timeout | null = null;
  private inflight: Promise<void> | null = null;
  private nextAt = 0;

  // per-leadership memory
  private leaderTicks = 0;
  private lastTickAt: number | null = null;
  private steps: number[] = [];
  private brake: BrakeState | null = null;
  /** Aborted when leadership is lost or on stop(); handed to jobs (JobCtx.signal). */
  private leaderAbort: AbortController | null = null;

  // background jobs
  private openingInFlight = false;
  private recoveryInFlight = false;

  // PG durability
  private now = 0;
  private pgDownSince: number | null = null;
  private pgWriteFailed = false;
  private autoPausePending: { sessionId: string; pausedAtMs: number; details: Record<string, unknown> } | null = null;
  private readonly sidecars: { start(): void; stop(): Promise<void> }[];

  constructor(d: ControllerDeps) {
    this.store = d.store;
    this.repo = d.repo;
    this.metrics = d.metrics;
    this.opening = d.opening;
    this.recovery = d.recovery;
    this.events = d.events;
    this.clock = d.clock ?? Date.now;
    this.log = d.logger ?? consoleLogger;
    this.qid = d.qid ?? 'main';
    this.intervalMs = d.intervalMs ?? 1_000;
    this.id = d.id ?? defaultLeaderId();
    this.lock = new LeaderLock(d.store, this.id, d.leaderTtlMs ?? LEADER_TTL_MS);
    this.sidecars = d.sidecars ?? [];
  }

  /** True while this instance holds the leader lock (as of its last tick). */
  get isLeader(): boolean {
    return this.lock.isHeld;
  }

  // ---------- loop ----------

  start(): void {
    if (this.running) return;
    this.running = true;
    const gen = ++this.loopGen;
    this.nextAt = performance.now();
    this.schedule(gen, 0);
    for (const s of this.sidecars) s.start();
  }

  async stop(): Promise<void> {
    this.running = false;
    this.loopGen++;
    if (this.timer) clearTimeout(this.timer);
    this.timer = null;
    this.leaderAbort?.abort();
    this.leaderAbort = null;
    await Promise.all([this.inflight, ...this.sidecars.map((s) => s.stop())]);
  }

  private schedule(gen: number, delayMs: number): void {
    this.timer = setTimeout(() => void this.loop(gen), Math.max(0, delayMs));
  }

  private async loop(gen: number): Promise<void> {
    // a tick from a previous start() may still be running: never overlap it
    while (this.inflight) await this.inflight;
    if (!this.running || gen !== this.loopGen) return;
    const tick = this.safeTick();
    this.inflight = tick;
    await tick;
    if (this.inflight === tick) this.inflight = null;
    if (!this.running || gen !== this.loopGen) return;
    // drift compensation: aim at fixed slots; after a long stall, restart from now instead of bursting
    const now = performance.now();
    this.nextAt += this.intervalMs;
    if (this.nextAt < now) this.nextAt = now;
    this.schedule(gen, this.nextAt - now);
  }

  private async safeTick(): Promise<void> {
    try {
      await this.tickOnce();
    } catch (err) {
      this.errorCount++;
      this.log.error('controller tick failed', { err, errors: this.errorCount });
    }
  }

  /** Mean actual step over the last 30 ticks (people called per second). */
  advancePerSec(): number {
    if (this.steps.length === 0) return 0;
    return this.steps.reduce((a, b) => a + b, 0) / this.steps.length;
  }

  // ---------- one tick (§6.1) ----------

  async tickOnce(): Promise<TickReport> {
    const now = this.clock();
    this.now = now;

    // 1. leader
    const { leader, gained } = await this.lock.ensure();
    if (!leader) {
      this.resetLeadership();
      const cfg = await this.store.readCfg();
      return { leader: false, state: cfg?.state ?? 'OFF', step: 0, serving: 0, issued: 0, brakeFactor: cfg?.brakeFactor ?? 1 };
    }
    if (gained) {
      this.resetLeadership();
      this.log.info('became leader', { id: this.id });
    }
    this.leaderAbort ??= new AbortController();
    this.leaderTicks++;
    const dtMs = this.lastTickAt === null ? this.intervalMs : Math.min(MAX_DT_MS, Math.max(0, now - this.lastTickAt));
    this.lastTickAt = now;

    // 2. recovery (§9.1) runs as a job; ticks keep renewing the lock and skip everything else meanwhile
    // (no PG reads while it runs)
    const recovering: TickReport = { leader: true, state: 'RECOVERING', step: 0, serving: 0, issued: 0, brakeFactor: 1, recovering: true };
    if (this.recoveryInFlight) return recovering;

    // Pending PG writes first, so a PG that just came back sees them before we read it. The session read
    // serves both the recovery check and the version sync (3).
    await this.flushAutoPause();
    const session = await this.pgRead(() => this.repo.liveSession(this.qid)); // undefined = PG unknown
    if (session && (await this.recovery.needed(session))) {
      await this.startRecovery();
      return recovering;
    }

    // 3. version sync
    if (session === null) {
      await this.endIfPgEnded();
      await this.store.writeStatus(this.id, JSON.stringify(buildOffStatus(now, this.qid)));
      this.pushStep(0);
      return { leader: true, state: 'OFF', step: 0, serving: 0, issued: 0, brakeFactor: 1 };
    }
    let cfg = await this.store.readCfg();
    if (session) {
      cfg = await this.syncCfg(cfg, session);
      // re-read: the opening job / admin may have moved state or gen since the snapshot above
      cfg = await this.store.readCfg();
      // admin state changes (PG only) reach Redis through the leader's CAS transition
      if (cfg && (await this.applyPgState(cfg, session))) cfg = await this.store.readCfg();
      if (cfg) await this.reconcilePgState(cfg, session);
    }
    if (!cfg) {
      this.log.warn('no cfg in Redis and PG unreachable; idle tick');
      this.pushStep(0);
      return { leader: true, state: 'OFF', step: 0, serving: 0, issued: 0, brakeFactor: 1 };
    }

    // 6. prune active, then one consistent read of the counters
    await this.store.pruneActive(this.id);
    const c = await this.store.counters();

    // 5. time-based transitions (§4.2)
    const from = cfg.state;
    let to: WrState | null = null;
    let pgState: SessionState | null = null;
    let pgFrom: SessionState[] = [];
    let openingTriggered = false;
    if (from === 'OFF' && session?.state === 'SCHEDULED' && now >= cfg.prequeueAt) {
      to = 'PREQUEUE'; pgState = 'PREQUEUE'; pgFrom = ['SCHEDULED'];
    } else if ((from === 'PREQUEUE' && (now >= cfg.opensAt || session?.state === 'OPENING')) || from === 'OPENING') {
      // (PG OPENING while Redis PREQUEUE = an admin `open` before opensAt)
      // The job seals the pre-queue and sets OPENING in one Lua (§6.2 step 1). Writing OPENING here first
      // would let joins take numbers below the pre-queue block. OPENING without a running job = failover.
      openingTriggered = this.triggerOpening();
    } else if ((from === 'ACTIVE' || from === 'PAUSED') && cfg.closesAt !== null && now >= cfg.closesAt) {
      // OPENING: backstop for a missed OPENING → ACTIVE write (reconcilePgState normally fixes it first)
      to = 'DRAINING'; pgState = 'DRAINING'; pgFrom = ['ACTIVE', 'PAUSED', 'OPENING'];
    } else if (from === 'DRAINING' && c.serving >= c.issued && c.activeCount === 0) {
      // ACTIVE/PAUSED too: the DRAINING write may have been missed (reconcilePgState not yet run)
      to = 'OFF'; pgState = 'ENDED'; pgFrom = ['DRAINING', 'ACTIVE', 'PAUSED', 'OPENING'];
    }
    let transitioned: [WrState, WrState] | undefined;
    if (to && pgState) {
      // CAS on the from-state: a concurrent writer (opening job, admin) wins and we retry next tick
      if (await this.store.transition(this.id, from, to)) {
        cfg = { ...cfg, state: to };
        transitioned = [from, to];
        this.log.info('state transition', { from, to, sessionId: cfg.sessionId });
        const sid = cfg.sessionId;
        // CAS in PG too: an admin change (e.g. `end`) wins and the next tick converges Redis to it.
        // A PG error → reconcilePgState retries.
        let applied = true;
        await this.pgWrite(async () => { applied = await this.repo.updateSessionState(sid, pgState, pgFrom); });
        if (!applied) this.log.warn('PG state changed concurrently (admin); Redis follows next tick', { sessionId: sid, to: pgState });
      } else {
        this.log.warn('transition lost a race; state changed concurrently', { from, to });
      }
    }

    // 4 + 7. activeClock and N in one leader-checked Lua
    let step = 0;
    let serving = c.serving;
    let activeClock = c.activeClock;
    const st = cfg.state;
    const advancing = st === 'ACTIVE' || st === 'DRAINING' || st === 'PAUSED';
    if (advancing) {
      // activeClock stops in hardPause and RECOVERING; RECOVERING never reaches here (step 2 / not advancing)
      const counting = !cfg.hardPause;
      const frozen = st === 'PAUSED' || cfg.hardPause;
      const want = frozen ? 0 : await this.wantStep(cfg, c, now);
      // §6.3 last note: inside a recovery gap (numbers nobody holds) advance.lua jumps to its end instead
      const r = await this.store.advance(this.id, want, dtMs, counting, !frozen);
      step = r.serving - c.serving;
      serving = r.serving;
      activeClock = r.activeClock;
    }
    this.pushStep(step);

    // 8. ceiling (§5.5): PG first, then Redis
    if (c.ceiling - c.issued < CEILING_LOW_WATER) {
      const target = c.issued + CEILING_BLOCK;
      const sid = cfg.sessionId;
      if (await this.pgWrite(() => this.repo.raiseCeiling(sid, target))) await this.store.setCeiling(this.id, target);
    }

    // 9. status JSON (§7.1)
    const events = await this.listEvents();
    await this.store.writeStatus(this.id, JSON.stringify(
      buildStatus(cfg, { serving, issued: c.issued, advancePerSec: this.advancePerSec() }, events, now, this.qid)));

    // 10. serving log; every 5 ticks: brake (§6.4) and holdsUsed sync (§9.1)
    if (advancing) {
      const sid = cfg.sessionId;
      await this.pgWrite(() => this.repo.appendServingLog({ sessionId: sid, activeClockMs: activeClock, serving, issued: c.issued }));
    }
    if (this.leaderTicks % EVERY_N_TICKS === 0) {
      cfg = await this.updateBrake(cfg, now);
      await this.syncHoldsUsed(cfg, now);
      cfg = await this.checkWriterLag(cfg, now);
    }

    // §9.2: PG unwritable ≥ 30 s → hardPause (never cleared automatically)
    cfg = await this.checkPgOutage(cfg, now);

    // 11. metrics: no sink yet (spec §10); the TickReport is the hook.
    const report: TickReport = {
      leader: true, state: cfg.state, step, serving, issued: c.issued, brakeFactor: cfg.brakeFactor, hardPause: cfg.hardPause,
    };
    if (transitioned) report.transitioned = transitioned;
    if (openingTriggered) report.openingTriggered = true;
    return report;
  }

  // ---------- steps ----------

  private resetLeadership(): void {
    this.leaderAbort?.abort();
    this.leaderAbort = null;
    // whatever we still owed PG belongs to the leadership we lost; the next leader works from PG/Redis
    this.autoPausePending = null;
    this.leaderTicks = 0;
    this.lastTickAt = null;
    this.steps = [];
    this.brake = null;
  }

  private pushStep(step: number): void {
    this.steps.push(step);
    if (this.steps.length > ADVANCE_WINDOW) this.steps.shift();
  }

  private async startRecovery(): Promise<void> {
    const reason = await this.recoveryReason();
    this.recoveryInFlight = true;
    this.log.warn('recovery needed', { reason });
    let p: Promise<void>;
    try {
      p = this.recovery.run(reason, this.jobCtx());
    } catch (err) {
      p = Promise.reject(err);
    }
    p.catch((err) => this.log.error('recovery job failed', { err, reason }))
      .finally(() => { this.recoveryInFlight = false; });
  }

  /** needed() only says yes/no; tell the job which §9.1 trigger we can see. */
  private async recoveryReason(): Promise<RecoveryReason> {
    if (!(await this.store.bootExists())) return 'BOOT_MISSING';
    const sid = (await this.store.readCfg())?.sessionId;
    if (sid) {
      const last = await this.pgRead(() => this.repo.latestServing(sid));
      if (last && (await this.store.counters()).issued < last.issued) return 'ISSUED_REGRESSED';
    }
    return 'FAILOVER_EVENT';
  }

  private jobCtx(): JobCtx {
    this.leaderAbort ??= new AbortController();
    return { leaderId: this.id, signal: this.leaderAbort.signal };
  }

  private triggerOpening(): boolean {
    if (this.openingInFlight) return false;
    this.openingInFlight = true;
    let p: Promise<void>;
    try {
      p = this.opening.run(this.jobCtx());
    } catch (err) {
      p = Promise.reject(err);
    }
    p.catch((err) => this.log.error('opening job failed', { err }))
      .finally(() => { this.openingInFlight = false; });
    return true;
  }

  /**
   * Step 3. `updated_at` (ms) is the version. For the same session only the PG-owned params are
   * patched (never state/gen/epoch, nor brakeFactor unless autoBrake is off). A missing cfg or a new
   * session is seeded with a full writeCfg.
   */
  private async syncCfg(cfg: WrCfg | null, s: SessionRow): Promise<WrCfg | null> {
    const version = s.updatedAt.getTime();
    const same = cfg !== null && cfg.sessionId === s.id;
    if (same && cfg.version >= version) return cfg;
    const hardPause = this.syncedHardPause(same ? cfg : null, s);
    const params: CfgPatch = { ...sessionParams(s), hardPause };
    // an automatic pause ends only with it (an admin resume newer than the pause)
    if (same && cfg.autoHardPausedAt != null && !hardPause) params.autoHardPausedAt = null;
    let next: WrCfg;
    if (same) {
      const patch: CfgPatch = s.autoBrake ? params : { ...params, brakeFactor: 1 };
      if (!(await this.store.patchCfg(this.id, patch))) return cfg;
      next = { ...cfg, ...patch };
    } else {
      // seeding: nothing else owns this cfg yet
      next = { ...sessionParams(s), hardPause, state: toWrState(s.state), epoch: s.epoch, gen: cfg?.gen ?? 0, brakeFactor: 1 };
      // a different session: the old session's keys carry no epoch, so they all go (between sessions only)
      const seeded = cfg === null
        ? await this.store.writeCfg(next, this.id)
        : await this.store.resetForSession(this.id, next);
      if (!seeded) return cfg;
      if (cfg !== null) this.log.info('new session: Redis keys of the previous session reset', { from: cfg.sessionId, to: s.id });
      this.brake = null;
    }
    if (!next.hardPause) this.autoHardPausedAt = null; // an admin resumed
    this.log.info('cfg synced from PG', { sessionId: s.id, version });
    return next;
  }

  /**
   * hardPause to sync from PG. PG `hard_pause` wins when true. When false, an automatic hard-pause in Redis
   * (`autoHardPausedAt`) is kept unless PG holds an admin resume (`hard_pause_cleared_at`) newer than it:
   * an unrelated admin edit, or an auto-pause a dead leader never persisted, must not silently un-pause.
   */
  private syncedHardPause(cfg: WrCfg | null, s: SessionRow): boolean {
    if (s.hardPause || this.autoPausePending !== null) return true;
    if (!cfg || !cfg.hardPause || cfg.autoHardPausedAt == null) return false;
    const cleared = s.hardPauseClearedAt?.getTime() ?? null;
    return !(cleared !== null && cleared > cfg.autoHardPausedAt);
  }

  /**
   * Admin actions write PG `state` only (Task 10). The allowed directions reach Redis through the
   * leader-gated CAS: OFF → PREQUEUE (open-prequeue; or `open` from SCHEDULED, the opening job follows on
   * the next tick), ACTIVE ⇄ PAUSED, ACTIVE/PAUSED → DRAINING. PREQUEUE → OPENING belongs to the opening
   * job (step 5), → ENDED to endIfPgEnded. Anything else is left to the controller's own transitions.
   */
  private async applyPgState(cfg: WrCfg, s: SessionRow): Promise<boolean> {
    if (cfg.sessionId !== s.id) return false;
    const from = cfg.state;
    let to: WrState | null = null;
    if (from === 'OFF' && s.state === 'PREQUEUE') to = 'PREQUEUE';
    else if (from === 'OFF' && s.state === 'OPENING') {
      // an admin `open` from SCHEDULED — unless the opening already ran (a batch exists): then Redis OFF
      // means the session ended while PG missed OPENING → ACTIVE, and reopening it would resurrect it
      // (reconcilePgState ends it in PG instead)
      const batch = await this.pgRead(() => this.repo.openBatch(s.id));
      if (batch === null) to = 'PREQUEUE';
    }
    else if (from === 'ACTIVE' && s.state === 'PAUSED') to = 'PAUSED';
    else if (from === 'PAUSED' && s.state === 'ACTIVE') to = 'ACTIVE';
    else if ((from === 'ACTIVE' || from === 'PAUSED') && s.state === 'DRAINING') to = 'DRAINING';
    if (!to) return false;
    if (!(await this.store.transition(this.id, from, to))) return false;
    this.log.info('state applied from PG (admin)', { from, to, sessionId: s.id });
    return true;
  }

  /** No live session in PG: if Redis still runs a session PG has ENDED (admin `end`), CAS it to OFF. */
  private async endIfPgEnded(): Promise<void> {
    const cfg = await this.store.readCfg();
    if (!cfg || cfg.state === 'OFF' || !cfg.sessionId) return;
    const sid = cfg.sessionId;
    const row = await this.pgRead(() => this.repo.sessionById(sid));
    if (row?.state !== 'ENDED') return;
    if (await this.store.transition(this.id, cfg.state, 'OFF')) {
      this.log.info('session ended in PG: Redis state OFF', { from: cfg.state, sessionId: sid });
    }
  }

  /** §6.3 */
  private async wantStep(cfg: WrCfg, c: Counters, now: number): Promise<number> {
    const t = Math.floor(now / 1000);
    const [w120, w60] = await Promise.all([this.store.statsWindow(t - 120, t - 20), this.store.statsWindow(t - 60, t)]);
    const redeemRatio = computeRedeemRatio(w120.redeems, w120.called, (now - cfg.opensAt) / 1000);
    const backlog = computeBacklog(w60.called, w60.redeems, redeemRatio);
    return computeStep({
      rate: cfg.rate, brakeFactor: cfg.brakeFactor, redeemRatio, backlog,
      active: c.activeCount, maxActive: cfg.maxActive, issued: c.issued, serving: c.serving,
    });
  }

  /** §6.4. BrakeState lives in memory for the current leadership. */
  private async updateBrake(cfg: WrCfg, now: number): Promise<WrCfg> {
    let factor: number;
    if (!cfg.autoBrake) {
      this.brake = null;
      factor = 1;
    } else {
      this.brake ??= {
        factor: cfg.brakeFactor ?? 1, lastChangeMs: now,
        zeroSinceMs: cfg.brakeFactor === 0 ? now : null, okSinceMs: null,
      };
      let h = null;
      try {
        h = await this.metrics.read();
      } catch (err) {
        this.log.warn('health read failed', { err });
      }
      this.brake = nextBrake(this.brake, h, now);
      factor = this.brake.factor;
    }
    if (factor === cfg.brakeFactor) return cfg;
    if (!(await this.store.patchCfg(this.id, { brakeFactor: factor }))) return cfg;
    const next = { ...cfg, brakeFactor: factor };
    this.log.warn('brakeFactor changed', { from: cfg.brakeFactor, to: factor });
    // §11.3: the report lists brake events (best effort; a failure feeds the PG outage streak)
    const sid = cfg.sessionId;
    const details = { from: cfg.brakeFactor, to: factor, autoBrake: cfg.autoBrake };
    if (sid) await this.pgWrite(() => this.repo.audit(SYSTEM_ACTOR, 'WR_BRAKE', sid, details));
    return next;
  }

  /** §9.1: PG keeps holdsUsed within 5 s of Redis, only for the admission the entry currently holds. */
  private async syncHoldsUsed(cfg: WrCfg, now: number): Promise<void> {
    if (!cfg.sessionId) return;
    const rows = await this.pgRead(() => this.repo.activeAdmissionHolds(cfg.sessionId, new Date(now)));
    if (!rows || rows.length === 0) return;
    const vals = await this.store.readEntryHoldsUsed(rows.map((r) => r.customerId));
    const changed = rows.flatMap((r, i) => {
      const v = vals[i];
      return v && v.jti === r.jti && v.holdsUsed !== r.holdsUsed ? [{ jti: r.jti, holdsUsed: v.holdsUsed }] : [];
    });
    if (changed.length > 0) await this.pgWrite(() => this.repo.syncHoldsUsed(changed));
  }

  private async listEvents(): Promise<EventAvailability[]> {
    if (!this.events) return [];
    try {
      return await this.events.list();
    } catch (err) {
      this.log.warn('event availability failed', { err });
      return [];
    }
  }

  // ---------- PG durability (§9.2) ----------

  /**
   * PG catches up with a forward transition Redis already made (the PG write after the CAS failed,
   * or the leader died in between). Only the controller-owned transitions; nothing ever moves back.
   */
  private async reconcilePgState(cfg: WrCfg, s: SessionRow): Promise<void> {
    if (cfg.sessionId !== s.id) return;
    let want: SessionState | null = null;
    let openingReconciled = false;
    if ((cfg.state === 'PREQUEUE' || cfg.state === 'OPENING') && s.state === 'SCHEDULED') want = 'PREQUEUE';
    else if (cfg.state === 'DRAINING' && (s.state === 'ACTIVE' || s.state === 'PAUSED')) want = 'DRAINING';
    else if (cfg.state === 'OFF' && s.state === 'DRAINING') want = 'ENDED';
    else if (s.state === 'OPENING' && !this.openingInFlight) {
      // Redis finished the opening (finishOpening) but PG missed OPENING → ACTIVE (crash / leader loss in
      // between). Nothing re-runs the job from ACTIVE, so PG is caught up here. Redis OFF: the session has
      // since ended in Redis (applyPgState did not reopen it because a batch exists) → ENDED.
      if (cfg.state === 'ACTIVE' || cfg.state === 'PAUSED' || cfg.state === 'DRAINING') want = 'ACTIVE';
      else if (cfg.state === 'OFF' && (await this.pgRead(() => this.repo.openBatch(s.id)))) want = 'ENDED';
      openingReconciled = want !== null;
    }
    if (!want) return;
    const state = want;
    // CAS on the state this snapshot saw: an admin write since then wins
    let applied = false;
    const ok = await this.pgWrite(async () => { applied = await this.repo.updateSessionState(s.id, state, [s.state]); });
    if (ok && applied) {
      this.log.info('PG session state caught up', { sessionId: s.id, from: s.state, to: state });
      if (openingReconciled) {
        const details = { from: s.state, to: state, redisState: cfg.state, leaderId: this.id };
        await this.pgWrite(() => this.repo.audit(SYSTEM_ACTOR, 'WR_OPENING_RECONCILED', s.id, details));
      }
    }
  }

  private async checkPgOutage(cfg: WrCfg, now: number): Promise<WrCfg> {
    if (this.pgDownSince === null || !this.pgWriteFailed || now - this.pgDownSince < PG_OUTAGE_PAUSE_MS) return cfg;
    const failingSinceMs = this.pgDownSince;
    const next = await this.autoHardPause(cfg, { reason: 'PG_UNWRITABLE', failingSinceMs });
    if (next !== cfg) this.log.error('PG unwritable for 30 s: hardPause set (P1); resume is manual', { failingSinceMs });
    return next;
  }

  /** §9.2: the ticket writers (queue-http, `wr:{qid}:writerLag`) are > 30 s behind → same auto hard-pause. */
  private async checkWriterLag(cfg: WrCfg, now: number): Promise<WrCfg> {
    if (cfg.hardPause || cfg.state === 'OFF') return cfg;
    let lag: number;
    try {
      lag = await this.store.maxWriterLagMs();
    } catch (err) {
      this.log.warn('writer lag read failed', { err });
      return cfg;
    }
    if (lag <= WRITER_LAG_PAUSE_MS) return cfg;
    const next = await this.autoHardPause(cfg, { reason: 'WRITER_LAG', writerLagMs: lag });
    if (next !== cfg) this.log.error('ticket writer lag > 30 s: hardPause set (P1); resume is manual', { writerLagMs: lag });
    return next;
  }

  /**
   * hardPause + autoHardPausedAt in Redis (patchCfg); the PG write and its audit stay pending until PG
   * accepts them (flushAutoPause). Never cleared automatically: only an admin resume newer than
   * `autoHardPausedAt` clears it (syncedHardPause).
   */
  private async autoHardPause(cfg: WrCfg, details: Record<string, unknown>): Promise<WrCfg> {
    if (cfg.hardPause) return cfg;
    // Redis TIME, not this host's clock: AdminService stamps hard_pause_cleared_at from the same clock, so
    // "resume newer than the pause" never depends on skew between the controller and http hosts
    const now = await this.store.redisTimeMs();
    if (!(await this.store.patchCfg(this.id, { hardPause: true, autoHardPausedAt: now }))) return cfg;
    this.autoHardPausedAt = now;
    this.autoPausePending = { sessionId: cfg.sessionId, pausedAtMs: now, details };
    return { ...cfg, hardPause: true, autoHardPausedAt: now };
  }

  /** Persist the automatic hardPause and its audit once PG accepts writes again. */
  private async flushAutoPause(): Promise<void> {
    const p = this.autoPausePending;
    if (!p) return;
    // conditional: an admin resume newer than the pause wins over this late write
    if (!(await this.pgWrite(() => this.repo.persistAutoHardPause(p.sessionId, new Date(p.pausedAtMs))))) return;
    const details = { ...p.details, pausedAtMs: p.pausedAtMs, leaderId: this.id };
    if (!(await this.pgWrite(() => this.repo.audit(SYSTEM_ACTOR, 'WR_AUTO_HARD_PAUSE', p.sessionId, details)))) return;
    this.autoPausePending = null;
    this.log.info('auto hardPause persisted and audited', details);
  }

  private async pgWrite(fn: () => Promise<unknown>): Promise<boolean> {
    try {
      await fn();
      this.pgDownSince = null;
      this.pgWriteFailed = false;
      return true;
    } catch (err) {
      this.pgFailed(err, true);
      return false;
    }
  }

  /** undefined = PG error (unknown). A read success only ends a streak no write has failed in. */
  private async pgRead<T>(fn: () => Promise<T>): Promise<T | undefined> {
    try {
      const v = await fn();
      if (!this.pgWriteFailed) this.pgDownSince = null;
      return v;
    } catch (err) {
      this.pgFailed(err, false);
      return undefined;
    }
  }

  private pgFailed(err: unknown, write: boolean): void {
    this.pgDownSince ??= this.now;
    if (write) this.pgWriteFailed = true;
    this.log.warn('PG call failed', { err, write, failingForMs: this.now - this.pgDownSince });
  }
}
