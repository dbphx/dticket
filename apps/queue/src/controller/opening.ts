// Spec 06 §6.2: the opening job. Seals the pre-queue, shuffles it fairly with a stored seed, writes the
// numbers to PG (synchronously) and then Redis, and moves the queue to ACTIVE. Every step can be re-run.
import { randomBytes, randomUUID } from 'node:crypto';
import { seededShuffle } from '@dticket/wr-core';
import type { WrRepo } from '../pg/repo.js';
import type { OpenBatchRow, SessionRow } from '../pg/types.js';
import { NotLeaderError, type OpenSeal, type WrStore } from '../redis/store.js';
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
  /** After Redis went ACTIVE (finishOpening), before the PG OPENING → ACTIVE write. */
  afterFinish?(): void | Promise<void>;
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
   * Holds `openLock` (PX 10 s, renewed every 2 s) for the whole run, under a per-run token, so a
   * concurrent run's cleanup can never release this run's lock. Returns at once if anyone holds it. Stops quietly (no throw) on abort, on losing the lock and on losing leadership; the job is
   * re-run by whichever instance leads next. Any other error propagates to the controller.
   */
  async run(ctx: JobCtx): Promise<void> {
    if (ctx.signal.aborted) return;
    const id = ctx.leaderId;
    const token = `${id}:${randomUUID()}`;
    if (!(await this.store.acquireOpenLock(token, this.lockTtlMs))) {
      this.log.info('opening: openLock held by another instance');
      return;
    }
    let lockLost = false;
    const timer = setInterval(() => {
      this.store.renewOpenLock(token, this.lockTtlMs)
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
      await this.store.releaseOpenLock(token).catch(() => {});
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

    // 1. seal (state OPENING, block reserved, pre → pre:snap, openSeal) — or, on a rerun, read openSeal.
    // OPENING + no openSeal + a RESERVED batch in PG = Redis lost the snapshot: resume that batch
    // (its free numbers) instead of sealing a fresh block above everyone who joined during OPENING.
    if (cfg.state === 'OPENING' && !(await this.store.readOpenSeal())) {
      const latest = await this.repo.openBatch(sid);
      if (latest?.status === 'RESERVED' && (await this.store.resumeSeal(id, latest.baseSeq - 1, latest.size))) {
        this.log.warn('opening: resuming a reserved batch after Redis data loss', { batchNo: latest.batchNo });
      }
    }
    // S3: the seal moves issued by SCARD(pre) at once, so raise the ceiling first (PG, then Redis): joins
    // right after the seal must not hit the ceiling (503 WR_RECOVERING) before ensureCeiling below runs
    if (cfg.state === 'PREQUEUE') await this.ceilingBeforeSeal(id, session);
    await this.store.sealPrequeue(id); // null (NOOP) when openSeal exists
    const seal = await this.store.readOpenSeal();
    if (!seal) throw new Error('opening: OPENING without openSeal after seal');
    await this.hooks.afterSeal?.();
    if (stopped()) return;

    // 2. reserve the batch; the stored row (base, size, seed) wins over what this run would pick
    const { batch, superseded } = await this.reserve(sid, seal);
    // CAS: an admin `end` meanwhile wins; the controller then brings Redis to OFF (endIfPgEnded)
    if (!(await this.repo.updateSessionState(sid, 'OPENING', ['PREQUEUE', 'OPENING']))) {
      this.log.warn('opening: PG state changed by someone else; stopping', { sessionId: sid });
      return;
    }
    await this.ensureCeiling(id, session);

    // 3 + 4. shuffle and persist (PG first, then Redis), lot by lot
    let assigned = 0;
    let dropped = 0;
    let overflow = 0;
    if (batch && batch.status === 'RESERVED') {
      const r = await this.assign(id, session, batch, seal, stopped);
      if (!r) return; // aborted between lots
      ({ assigned, dropped, overflow } = r);
      if (stopped()) return;
      await this.repo.markOpenBatchAssigned(sid, batch.batchNo);
    }
    if (superseded) await this.repo.markOpenBatchAssigned(sid, superseded.batchNo);

    // 5. cleanup, then OPENING → ACTIVE (+gen)
    const k = this.store.k;
    if (stopped()) return;
    await this.store.unlinkKeys(id, [k.preSnap, k.openSeal]);
    await this.hooks.beforeActive?.();
    if (stopped()) return;
    // narrow the window: do not flip Redis to ACTIVE for a session an admin already ended
    if ((await this.repo.sessionById(sid))?.state !== 'OPENING') {
      this.log.warn('opening: PG state is no longer OPENING; not moving to ACTIVE', { sessionId: sid });
      return;
    }
    if (!(await this.store.finishOpening(id))) {
      this.log.warn('opening: state is no longer OPENING; not moving to ACTIVE');
      return;
    }
    await this.hooks.afterFinish?.();
    // a crash here leaves Redis ACTIVE / PG OPENING: the controller's reconcilePgState catches PG up
    if (!(await this.repo.updateSessionState(sid, 'ACTIVE', ['OPENING']))) {
      // the controller may have caught PG up already (reconcile): the opening still succeeded, audit it
      if ((await this.repo.sessionById(sid))?.state !== 'ACTIVE') {
        // Redis already says ACTIVE; PG (the admin's ENDED) wins and the next tick converges Redis to it
        this.log.warn('opening: PG state changed during finish; Redis converges on the next tick', { sessionId: sid });
        return;
      }
    }
    const details = {
      seed: batch ? batch.seed.toString('hex') : null, size: batch?.size ?? 0,
      baseSeq: batch?.baseSeq ?? null, batchNo: batch?.batchNo ?? null,
      assigned, dropped, resumed: seal.resume, overflow, durationMs: this.clock() - t0,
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

  /** §5.5 before the seal: ceiling ≥ issued + SCARD(pre) + 50 000, PG first. Joins racing the SCARD fit in the block. */
  private async ceilingBeforeSeal(id: string, session: SessionRow): Promise<void> {
    const [c, pre] = await Promise.all([this.store.counters(), this.store.preCount()]);
    const want = Math.max(c.issued + pre + CEILING_BLOCK, session.issuedCeiling);
    if (session.issuedCeiling < want) await this.repo.raiseCeiling(session.id, want);
    if (c.ceiling < want) await this.store.setCeiling(id, want);
  }

  /**
   * Target number of each shuffled customer, in shuffle order (undefined = no number, dropped).
   * Normal: baseSeq + i, never past the block. Resume: the block's free numbers (block minus seqs PG
   * holds for customers outside the snapshot, so a rerun computes the same list), in order; only what
   * does not fit goes to an overflow block above issued (reserved once, stored in openSeal).
   */
  private async targets(
    id: string, session: SessionRow, batch: OpenBatchRow, seal: OpenSeal, snap: string[],
  ): Promise<{ seqs: number[]; overflow: number }> {
    if (!seal.resume) {
      return { seqs: snap.slice(0, batch.size).map((_, i) => batch.baseSeq + i), overflow: 0 };
    }
    const inSnap = new Set(snap);
    const last = batch.baseSeq + batch.size - 1;
    const taken = new Set((await this.repo.seqsInRange(session.id, batch.baseSeq, last))
      .filter((r) => !inSnap.has(r.customerId)).map((r) => r.seq));
    const seqs: number[] = [];
    for (let s = batch.baseSeq; s <= last && seqs.length < snap.length; s++) if (!taken.has(s)) seqs.push(s);
    const overflow = snap.length - seqs.length;
    if (overflow > 0) {
      const ob = seal.ovBase ?? (await this.store.reserveOverflow(id, overflow));
      for (let j = 0; j < overflow; j++) seqs.push(ob + 1 + j);
      await this.ensureCeiling(id, session);
      this.log.warn('opening: resumed set larger than the free numbers; overflow block', { overflow, base: ob });
    }
    return { seqs, overflow };
  }

  /** Returns null when stopped between lots. */
  private async assign(
    id: string, session: SessionRow, batch: OpenBatchRow, seal: OpenSeal, stopped: () => boolean,
  ): Promise<{ assigned: number; dropped: number; overflow: number } | null> {
    const sid = session.id;
    const cids = [...new Set(await this.store.scanPreSnap())].sort(bytewise);
    if (!seal.resume && cids.length !== batch.size) {
      this.log.error('opening: pre:snap does not match the batch size', { snap: cids.length, size: batch.size });
    }
    // the permutation depends only on the sealed set and the seed, never on who left since: a rerun
    // assigns the same numbers. Customers who are no longer PRE keep their number unused (a gap).
    const order = seededShuffle(cids, batch.seed);
    const { seqs, overflow } = await this.targets(id, session, batch, seal, order);
    let assigned = 0;
    let dropped = 0;
    for (let i = 0, lot = 0; i < order.length; i += LOT, lot++) {
      if (stopped()) return null;
      const slice = order.slice(i, i + LOT).map((cid, j) => ({ cid, seq: seqs[i + j] }));
      const st = await this.store.entryStatuses(slice.map((x) => x.cid));
      const todo: { cid: string; seq: number }[] = [];
      slice.forEach((x, j) => {
        const s = st[j];
        if (x.seq === undefined) dropped++; // never spill into numbers handed out during OPENING
        else if (s?.status === 'PRE') todo.push({ cid: x.cid, seq: x.seq });
        else if (s && s.seq === x.seq) assigned++; // done by an earlier run
        else dropped++; // left after the seal, revoked, or entry gone
      });
      // PG first; only the rows PG accepted go to Redis (a newer non-PRE PG row means the customer left)
      const written = await this.repo.assignOpenSeqs(sid, todo, new Date(this.clock()));
      const toRedis = todo.filter((x) => written.has(x.cid));
      dropped += todo.length - toRedis.length;
      const r = await this.store.assignOpen(id, toRedis);
      assigned += r.assigned;
      dropped += r.skipped.length;
      if (r.skipped.length > 0) {
        // left between the status read and the Lua: PG says WAITING, Redis ABANDONED → give PG Redis's view
        const now = await this.store.entryStatuses(r.skipped);
        await this.repo.revertTickets(sid, r.skipped.map((cid, j) => ({
          cid, status: now[j]?.status ?? 'ABANDONED', seq: now[j]?.seq ?? null,
        })), new Date(this.clock()));
      }
      await this.hooks.afterLot?.(lot);
    }
    return { assigned, dropped, overflow };
  }
}
