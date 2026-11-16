// Spec 06 §9.1: recovery after Redis lost data or failed over. PG is the durable truth; Redis is
// rebuilt from it in three steps, in order. RECOVERING exists only in Redis: PG keeps the state the
// queue was in, and that is the state we return to.
import { toWrState, type EntryStatus, type SessionState, type WrState } from '@dticket/wr-core';
import type { RedisEventSink } from '../adapters/redis-events.js';
import type { WrRepo } from '../pg/repo.js';
import type { SessionRow } from '../pg/types.js';
import { NotLeaderError, type Entry, type RestoreRevocation, type WrStore } from '../redis/store.js';
import type { JobCtx, OpeningJob, RecoveryJob, RecoveryReason } from './jobs.js';
import { cfgFromSession } from './session-cfg.js';
import { buildStatus } from './status-builder.js';
import { SYSTEM_ACTOR, type Logger } from './tick.js';

export interface RecoveryDeps {
  store: WrStore;
  repo: WrRepo;
  /** Re-run inline when PG says OPENING (§9.1 step 3). */
  opening: OpeningJob;
  sink: RedisEventSink;
  qid?: string;
  logger?: Logger;
  clock?: () => number;
}

const LOT = 5_000;
const PASSED_WINDOW_MS = 2 * 3_600_000; // `passed` keeps 2 h (§5.3)
const RVC_TTL_MS = 86_400_000;
const CEILING_BLOCK = 50_000; // §5.5

const silent: Logger = { info: () => {}, warn: () => {}, error: () => {} };

function chunks<T>(xs: T[], n = LOT): T[][] {
  const out: T[][] = [];
  for (let i = 0; i < xs.length; i += n) out.push(xs.slice(i, i + n));
  return out;
}

/** The ticket writer may hold ADMITTED for a number whose admission is gone: that number is used up. */
const ticketStatus = (s: EntryStatus): EntryStatus => (s === 'ADMITTED' ? 'USED_UP' : s);

/** PG state → the Redis state recovery returns to. */
function targetState(s: SessionState, log: Logger): WrState {
  if (s === 'RECOVERING') {
    // PG never holds RECOVERING (ruling: Redis only); if a legacy row does, do not call numbers blindly
    log.error('recovery: PG session state is RECOVERING; returning to PAUSED');
    return 'PAUSED';
  }
  return toWrState(s);
}

export class WrRecoveryJob implements RecoveryJob {
  private readonly store: WrStore;
  private readonly repo: WrRepo;
  private readonly opening: OpeningJob;
  private readonly sink: RedisEventSink;
  private readonly qid: string;
  private readonly log: Logger;
  private readonly clock: () => number;

  constructor(d: RecoveryDeps) {
    this.store = d.store;
    this.repo = d.repo;
    this.opening = d.opening;
    this.sink = d.sink;
    this.qid = d.qid ?? 'main';
    this.log = d.logger ?? silent;
    this.clock = d.clock ?? Date.now;
  }

  /**
   * §9.1 detection, only while a session is live: `boot` missing, a failover/reboot event not handled
   * yet, Redis `issued` below the latest serving log row, or Redis left in RECOVERING (a run that was
   * aborted, possibly on another instance).
   */
  async needed(given?: SessionRow | null): Promise<boolean> {
    let session = given;
    if (session === undefined) {
      try {
        session = await this.repo.liveSession(this.qid);
      } catch (err) {
        this.log.warn('recovery.needed: PG unreachable; cannot recover now', { err });
        return false;
      }
    }
    if (!session) return false;
    // failover/reboot reported to queue-http (POST /internal/redis-events) reaches us through Redis
    const ev = await this.store.takeFailoverEvent();
    if (ev) this.sink.onEvent(ev);
    if (!(await this.store.bootExists())) return true;
    if (this.sink.pending()) return true;
    if ((await this.store.readCfg())?.state === 'RECOVERING') return true;
    let last;
    try {
      last = await this.repo.latestServing(session.id);
    } catch (err) {
      this.log.warn('recovery.needed: serving log unreadable', { err });
      return false;
    }
    return last !== null && (await this.store.counters()).issued < last.issued;
  }

  async run(reason: RecoveryReason, ctx: JobCtx): Promise<void> {
    try {
      await this.recover(reason, ctx);
    } catch (err) {
      if (err instanceof NotLeaderError) {
        this.log.warn('recovery: lost leadership, stopping', { err: err.message });
        return;
      }
      throw err;
    }
  }

  private async recover(reason: RecoveryReason, ctx: JobCtx): Promise<void> {
    const t0 = this.clock();
    const id = ctx.leaderId;
    const aborted = () => ctx.signal.aborted;
    const mark = this.sink.mark();
    const session = await this.repo.liveSession(this.qid);
    if (!session || aborted()) return;
    const sid = session.id;
    this.log.warn('recovery started', { reason, sessionId: sid, pgState: session.state });

    // 1. RECOVERING (+gen). cfg lost → seed it whole from the session, with a gen clients have never
    // seen (seconds since epoch). cfg of another session → its keys go first (they carry no epoch).
    const cfg = await this.store.readCfg();
    if (cfg && cfg.sessionId === sid) {
      await this.store.forceState(id, 'RECOVERING');
    } else {
      const seed = cfgFromSession(session, { state: 'RECOVERING', gen: Math.floor(this.clock() / 1000), brakeFactor: 1 });
      const ok = cfg ? await this.store.resetForSession(id, seed) : await this.store.writeCfg(seed, id);
      if (!ok) throw new NotLeaderError('seed cfg');
    }
    if (aborted()) return;

    // 2a. serving, activeClock, passed (last 2 h) from waiting_room_serving_log
    const last = await this.repo.latestServing(sid);
    if (last) {
      const rows = await this.repo.servingLog(sid, last.activeClockMs - PASSED_WINDOW_MS);
      for (const lot of chunks(rows)) {
        if (aborted()) return;
        await this.store.restorePassed(id, lot);
      }
    }

    // 2b. issued := max(issued, issued_ceiling) (§5.5), ceiling raised (PG first), gap recorded
    const before = await this.store.counters();
    const issued = Math.max(before.issued, session.issuedCeiling);
    const ceiling = issued + CEILING_BLOCK;
    await this.repo.raiseCeiling(sid, ceiling);
    // highest number anybody may hold: serving log, tickets/admissions in PG, and the whole latest
    // opening block (a resumed opening hands its free numbers out after this step; they must not be
    // inside the gap, or N would jump over those customers)
    const batch = await this.repo.openBatch(sid);
    const knownIssued = Math.max(
      last?.issued ?? 0, await this.repo.maxIssuedSeq(sid), batch ? batch.baseSeq + batch.size - 1 : 0);
    await this.store.restoreCounters(id, {
      serving: last?.serving ?? 0, activeClock: last?.activeClockMs ?? 0, ceilingFloor: session.issuedCeiling, knownIssued,
    });
    await this.store.setCeiling(id, ceiling);
    if (aborted()) return;

    // 2c. e:{cid} and `pre` from waiting_room_ticket (PG wins only if newer or Redis has none)
    let restoredEntries = 0;
    let entriesWritten = 0;
    for await (const lot of this.repo.ticketsForRestore(sid)) {
      if (aborted()) return;
      entriesWritten += await this.store.restoreEntries(id, lot.map((t) => ({
        cid: t.customerId, updatedAtMs: t.updatedAt.getTime(), seq: t.seq, status: ticketStatus(t.status),
        firstTryAt: t.firstTryAtClock,
      })));
      restoredEntries += lot.length;
    }

    // 2d. live admissions (written to PG before the JWT left, so nobody is admitted twice)
    const now = new Date(this.clock());
    const admissions = await this.repo.activeAdmissions(sid, now);
    for (const lot of chunks(admissions)) {
      if (aborted()) return;
      await this.store.restoreAdmissions(id, lot.map((a) => ({
        cid: a.customerId, jti: a.jti, seq: a.seq, admExp: a.expiresAt.getTime(), admJwt: a.token, holdsUsed: a.holdsUsed,
      })));
    }

    // 2e. revocations: waiting_room_revocation and admission.revoked_at
    const revoked: RestoreRevocation[] = [...(await this.repo.revokedCustomers(sid))]
      .map((cid) => ({ kind: 'cid' as const, id: cid, ttlMs: RVC_TTL_MS }));
    for (const a of await this.repo.revokedAdmissions(sid, now)) {
      revoked.push({ kind: 'jti', id: a.jti, ttlMs: a.expiresAt.getTime() - now.getTime() });
      revoked.push({ kind: 'cid', id: a.customerId, ttlMs: RVC_TTL_MS });
    }
    for (const lot of chunks(revoked)) {
      if (aborted()) return;
      await this.store.restoreRevocations(id, lot);
    }

    // 3. new boot; OPENING → re-run the opening job (same result as before); back to the PG state (+gen)
    if (!(await this.store.setBoot(id))) throw new NotLeaderError('setBoot');
    let pgState = session.state;
    if (pgState === 'OPENING') {
      await this.store.forceState(id, 'OPENING');
      await this.opening.run(ctx);
      if (aborted()) return;
      pgState = (await this.repo.liveSession(this.qid))?.state ?? pgState;
    }
    const target = targetState(pgState, this.log);
    await this.store.forceState(id, target);
    this.sink.clear(mark);

    const cfgNow = await this.store.readCfg();
    const c = await this.store.counters();
    if (cfgNow) {
      await this.store.writeStatus(id, JSON.stringify(
        buildStatus(cfgNow, { serving: c.serving, issued: c.issued, advancePerSec: 0 }, [], this.clock(), this.qid)));
    }
    const details = {
      reason, durationMs: this.clock() - t0, restoredEntries, restoredAdmissions: admissions.length,
      entriesWritten, revocations: revoked.length, state: target, issuedBefore: before.issued, issued: c.issued,
      gaps: await this.store.readGaps(),
    };
    await this.repo.audit(SYSTEM_ACTOR, 'WR_RECOVERY', sid, details);
    // P1 alert: no alert sink yet (spec §10); the error-level log line is the hook.
    this.log.error('recovery done (P1)', details);
  }
}

/**
 * Join branch 4 and `GET /me` (Task 9): `e:{cid}` is missing but the customer holds a ticket.
 * Restores the record from waiting_room_ticket only when the ticket's seq matches the row of the
 * *current* session; a ticket from an older session finds no row and the caller treats the customer
 * as new (Review#2).
 */
export class EntryRestorer {
  constructor(private readonly store: WrStore, private readonly repo: WrRepo, private readonly clock: () => number = Date.now) {}

  async restoreEntryFromPg(sessionId: string, cid: string, ticketSeq: number | null): Promise<Entry | null> {
    const row = await this.repo.ticket(sessionId, cid);
    if (!row) return null;
    if (ticketSeq != null && row.seq !== ticketSeq) return null;
    const entry: Entry = {
      seq: row.seq, status: ticketStatus(row.status), firstTryAt: row.firstTryAtClock,
      jti: null, admExp: null, admJwt: null, holdsUsed: 0,
    };
    if (await this.repo.isRevoked(sessionId, cid)) return { ...entry, status: 'REVOKED' };
    // a live admission comes back as such: the customer must not be handed a second one
    const adm = await this.repo.activeAdmissionFor(sessionId, cid, new Date(this.clock()));
    if (adm) {
      Object.assign(entry, {
        seq: adm.seq, status: 'ADMITTED', jti: adm.jti, admExp: adm.expiresAt.getTime(), admJwt: adm.token, holdsUsed: adm.holdsUsed,
      });
    }
    await this.store.restoreEntry(cid, entry);
    return (await this.store.getEntry(cid)) ?? entry;
  }
}
