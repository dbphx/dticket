// Spec 06 §6.2: the opening job. Seals the pre-queue, shuffles it fairly with a stored seed, writes the
// numbers to PG (synchronously) and then Redis, and moves the queue to ACTIVE. Every step can be re-run.
import { randomBytes } from 'node:crypto';
import { seededShuffle } from '@dticket/wr-core';
import type { WrRepo } from '../pg/repo.js';
import type { OpenBatchRow, SessionRow } from '../pg/types.js';
import { NotLeaderError, type WrStore } from '../redis/store.js';
import type { JobCtx, OpeningJob } from './jobs.js';
import { SYSTEM_ACTOR, type Logger } from './tick.js';

/** Test seams: a hook that throws simulates a crash at that point (W7). */
export interface OpeningHooks {
  /** Right after the seal Lua (or reading `openSeal` on a rerun). */
  afterSeal?(): void | Promise<void>;
  /** After lot `lot` (0-based) is in PG and Redis. */
  afterLot?(lot: number): void | Promise<void>;
  /** After cleanup (pre:snap, openSeal gone), before OPENING → ACTIVE. */
  beforeActive?(): void | Promise<void>;
}

export interface OpeningDeps {
  store: WrStore;
  repo: WrRepo;
  qid?: string;
  logger?: Logger;
  hooks?: OpeningHooks;
  /** 32-byte seed source for a new batch (default: crypto random). A stored batch's seed always wins. */
  seed?: () => Buffer;
  clock?: () => number;
  lockTtlMs?: number;
  lockRenewMs?: number;
}

const LOT = 5_000;
const LOCK_TTL_MS = 10_000;
const LOCK_RENEW_MS = 2_000;
const CEILING_BLOCK = 50_000; // §5.5

const silent: Logger = { info: () => {}, warn: () => {}, error: () => {} };

const bytewise = (a: string, b: string) => Buffer.compare(Buffer.from(a, 'utf8'), Buffer.from(b, 'utf8'));

export class WrOpeningJob implements OpeningJob {
  private readonly store: WrStore;
  private readonly repo: WrRepo;
  private readonly qid: string;
  private readonly log: Logger;
  private readonly hooks: OpeningHooks;
  private readonly seed: () => Buffer;
  private readonly clock: () => number;
  private readonly lockTtlMs: number;
  private readonly lockRenewMs: number;

  constructor(d: OpeningDeps) {
    this.store = d.store;
    this.repo = d.repo;
    this.qid = d.qid ?? 'main';
    this.log = d.logger ?? silent;
    this.hooks = d.hooks ?? {};
    this.seed = d.seed ?? (() => randomBytes(32));
    this.clock = d.clock ?? Date.now;
    this.lockTtlMs = d.lockTtlMs ?? LOCK_TTL_MS;
    this.lockRenewMs = d.lockRenewMs ?? LOCK_RENEW_MS;
  }

  /**
   * Holds `openLock` (PX 10 s, renewed every 2 s) for the whole run; returns at once if another holder
   * has it. Stops quietly (no throw) on abort, on losing the lock and on losing leadership; the job is
   * re-run by whichever instance leads next. Any other error propagates to the controller.
   */
  async run(ctx: JobCtx): Promise<void> {
    if (ctx.signal.aborted) return;
    const id = ctx.leaderId;
    if (!(await this.store.acquireOpenLock(id, this.lockTtlMs))) {
      this.log.info('opening: openLock held by another instance');
      return;
    }
    let lockLost = false;
    const timer = setInterval(() => {
      this.store.renewOpenLock(id, this.lockTtlMs)
        .then((ok) => { if (!ok) lockLost = true; })
        .catch((err) => this.log.warn('opening: openLock renew failed', { err }));
    }, this.lockRenewMs);
    timer.unref?.();
    const stopped = () => ctx.signal.aborted || lockLost;
    try {
      await this.open(id, stopped);
    } catch (err) {
      if (err instanceof NotLeaderError) {
        this.log.warn('opening: lost leadership, stopping', { err: err.message });
        return;
      }
      throw err;
    } finally {
      clearInterval(timer);
      await this.store.releaseOpenLock(id).catch(() => {});
    }
  }

  private async open(id: string, stopped: () => boolean): Promise<void> {
    const t0 = this.clock();
    const session = await this.repo.liveSession(this.qid);
    if (!session) return;
    const cfg = await this.store.readCfg();
    // the controller seeds cfg for the live session before it triggers us
    if (!cfg || cfg.sessionId !== session.id) return;
    if (cfg.state !== 'PREQUEUE' && cfg.state !== 'OPENING') return;
    const sid = session.id;

    // 1. seal (state OPENING, block reserved, pre → pre:snap, openSeal) — or, on a rerun, read openSeal
    const seal = (await this.store.sealPrequeue(id)) ?? (await this.store.readOpenSeal());
    if (!seal) throw new Error('opening: OPENING without openSeal after seal');
    await this.hooks.afterSeal?.();
    if (stopped()) return;

    // 2. reserve the batch; the stored row (base, size, seed) wins over what this run would pick
    const { batch, superseded } = await this.reserve(sid, seal);
    if (session.state !== 'OPENING') await this.repo.updateSessionState(sid, 'OPENING');
    await this.ensureCeiling(id, session);

    // 3 + 4. shuffle and persist (PG first, then Redis), lot by lot
    let assigned = 0;
    let dropped = 0;
    if (batch && batch.status === 'RESERVED') {
      const r = await this.assign(id, sid, batch, stopped);
      if (!r) return; // aborted between lots
      ({ assigned, dropped } = r);
      await this.repo.markOpenBatchAssigned(sid, batch.batchNo);
    }
    if (superseded) await this.repo.markOpenBatchAssigned(sid, superseded.batchNo);

    // 5. cleanup, then OPENING → ACTIVE (+gen)
    const k = this.store.k;
    await this.store.unlinkKeys(id, [k.preSnap, k.openSeal]);
    await this.hooks.beforeActive?.();
    if (stopped()) return;
    if (!(await this.store.finishOpening(id))) {
      this.log.warn('opening: state is no longer OPENING; not moving to ACTIVE');
      return;
    }
    await this.repo.updateSessionState(sid, 'ACTIVE');
    const details = {
      seed: batch ? batch.seed.toString('hex') : null, size: batch?.size ?? 0,
      baseSeq: batch?.baseSeq ?? null, batchNo: batch?.batchNo ?? null,
      assigned, dropped, durationMs: this.clock() - t0,
    };
    await this.repo.audit(SYSTEM_ACTOR, 'WR_OPENING', sid, details);
    this.log.info('opening done', details);
  }

  /**
   * The batch for this seal. Normally batch 1 (first run) or the stored row with the same base (rerun).
   * A seal with a different base means the old `pre:snap` is gone: either the job already finished
   * its batch (then size is 0) or Redis lost data and recovery put the still-unnumbered customers back
   * into `pre`. Reusing the old block for a different set would hand out its numbers twice, so they
   * get a new batch on the fresh block; the old one is closed (its unused numbers stay a gap).
   */
  private async reserve(
    sid: string, seal: { base: number; size: number },
  ): Promise<{ batch: OpenBatchRow | null; superseded: OpenBatchRow | null }> {
    const latest = await this.repo.openBatch(sid);
    if (latest && latest.baseSeq === seal.base + 1) return { batch: latest, superseded: null };
    const superseded = latest && latest.status === 'RESERVED' ? latest : null;
    if (latest && seal.size === 0) return { batch: null, superseded };
    const batch = await this.repo.reserveOpenBatch({
      sessionId: sid, batchNo: latest ? latest.batchNo + 1 : 1, baseSeq: seal.base + 1, size: seal.size,
      seed: this.seed(), status: 'RESERVED',
    });
    if (latest) this.log.warn('opening: re-sealed after data loss, new batch', { batchNo: batch.batchNo, size: seal.size });
    return { batch, superseded };
  }

  /** §5.5: ceiling ≥ issued + 50 000, PG first. The seal moves issued without looking at the ceiling. */
  private async ensureCeiling(id: string, session: SessionRow): Promise<void> {
    const c = await this.store.counters();
    const want = Math.max(c.issued + CEILING_BLOCK, session.issuedCeiling);
    if (session.issuedCeiling < want) await this.repo.raiseCeiling(session.id, want);
    if (c.ceiling < want) await this.store.setCeiling(id, want);
  }

  /** Returns null when stopped between lots. */
  private async assign(
    id: string, sid: string, batch: OpenBatchRow, stopped: () => boolean,
  ): Promise<{ assigned: number; dropped: number } | null> {
    const cids = [...new Set(await this.store.scanPreSnap())].sort(bytewise);
    if (cids.length !== batch.size) {
      this.log.error('opening: pre:snap does not match the batch size', { snap: cids.length, size: batch.size });
    }
    // the permutation depends only on the sealed set and the seed, never on who left since: a rerun
    // assigns the same numbers. Customers who are no longer PRE keep their number unused (a gap).
    const order = seededShuffle(cids, batch.seed);
    const end = batch.baseSeq + batch.size; // exclusive
    let assigned = 0;
    let dropped = 0;
    for (let i = 0, lot = 0; i < order.length; i += LOT, lot++) {
      if (stopped()) return null;
      const slice = order.slice(i, i + LOT).map((cid, j) => ({ cid, seq: batch.baseSeq + i + j }));
      const st = await this.store.entryStatuses(slice.map((x) => x.cid));
      const todo: { cid: string; seq: number }[] = [];
      slice.forEach((x, j) => {
        const s = st[j];
        if (x.seq >= end) dropped++; // never spill into numbers handed out during OPENING
        else if (s?.status === 'PRE') todo.push(x);
        else if (s && s.seq === x.seq) assigned++; // done by an earlier run
        else dropped++; // left after the seal, revoked, or entry gone
      });
      await this.repo.assignOpenSeqs(sid, todo, new Date(this.clock()));
      const n = await this.store.assignOpen(id, todo);
      assigned += n;
      dropped += todo.length - n;
      await this.hooks.afterLot?.(lot);
    }
    return { assigned, dropped };
  }
}
