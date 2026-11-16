import type { Redis } from 'ioredis';
import type { Pool } from 'pg';
import { wrKeys, type WrKeys } from '@dticket/wr-core';
import { RedisBreaker, redisDown, silentLogger, withTimeout, type Clock, type GuardLogger } from './util.js';

interface PgSet { at: number; sessionId: string; cids: Set<string>; jtis: Set<string> }

/** Neither Redis nor PG could say whether the admission is revoked. The guard fails closed (503). */
export class RevocationUnknownError extends Error {
  constructor() { super('revocation state unknown'); this.name = 'RevocationUnknownError'; }
}

export interface RevocationOpts {
  redis: Redis;
  pg: Pool;
  qid?: string;
  clock?: Clock;
  /** Per-value cache of rv:{jti} / rvc:{cid} (default 1000 ms). */
  cacheMs?: number;
  /** Refresh period of the PG fallback set (default 30 000 ms). */
  pgRefreshMs?: number;
  redisTimeoutMs?: number;
  /** Bound on the per-value cache; it is cleared when it grows past this. */
  maxCached?: number;
  /** Shared with the other guard parts (createAdmissionGuard); default: one of its own. */
  breaker?: RedisBreaker;
  logger?: GuardLogger;
}

/** M2: Redis slow (not down): the PG list stands in only while it is this fresh. */
const SLOW_PG_MAX_AGE_MS = 5_000;

/** §7.9 step 4: rv:{jti}, rvc:{sub}; Redis down → in-memory set loaded from PG every 30 s. */
export class RevocationChecker {
  private readonly k: WrKeys;
  private readonly clock: Clock;
  private readonly cacheMs: number;
  private readonly pgRefreshMs: number;
  private readonly timeoutMs: number;
  private readonly maxCached: number;
  private readonly log: GuardLogger;
  private readonly cache = new Map<string, { at: number; revoked: boolean }>();
  private pgSet: PgSet | null = null;
  private pgLoading: { sessionId: string; p: Promise<PgSet> } | null = null;
  private readonly breaker: RedisBreaker;

  constructor(private readonly o: RevocationOpts) {
    this.k = wrKeys(o.qid ?? 'main');
    this.clock = o.clock ?? Date.now;
    this.cacheMs = o.cacheMs ?? 1_000;
    this.pgRefreshMs = o.pgRefreshMs ?? 30_000;
    this.timeoutMs = o.redisTimeoutMs ?? 250;
    this.maxCached = o.maxCached ?? 100_000;
    this.log = o.logger ?? silentLogger;
    this.breaker = o.breaker ?? new RedisBreaker({ clock: this.clock });
  }

  /**
   * `sessionId` is the live session, used for the PG list. `pgAuthoritative`: Redis may be up but its
   * rv:/rvc: keys cannot be trusted to be complete (state not read from Redis, RECOVERING, or boot missing
   * after a data loss: recovery restores revocations last). Then the PG list is checked as well, and a
   * revocation found in either place counts.
   */
  async isRevoked(jti: string, cid: string, sessionId: string | null, o: { pgAuthoritative?: boolean } = {}): Promise<boolean> {
    const now = this.clock();
    const inPg = async () => {
      const s = await this.fromPg(sessionId, now);
      return s.jtis.has(jti.toLowerCase()) || s.cids.has(cid.toLowerCase());
    };
    const cj = this.fresh(`j:${jti}`, now);
    const cc = this.fresh(`c:${cid}`, now);
    if (cj === true || cc === true) return true;
    if (cj === false && cc === false) return o.pgAuthoritative ? inPg() : false;
    if (this.breaker.isOpen()) return inPg();
    let v: (string | null)[];
    try {
      v = await withTimeout(this.o.redis.mget(this.k.rvJti(jti), this.k.rvCid(cid)), this.timeoutMs, 'revocation read');
      this.breaker.success();
    } catch (err) {
      this.breaker.failure();
      if (redisDown(this.o.redis, err, this.breaker)) {
        this.log.warn('admission guard: Redis unreachable, revocation from PG list', { err: String(err) });
        return inPg();
      }
      // M2: alive but slow. A list up to 30 s old would miss a fresh revoke: only a recent one will do
      const cur = this.pgSet;
      if (cur && cur.sessionId === sessionId && now - cur.at < SLOW_PG_MAX_AGE_MS) {
        return cur.jtis.has(jti.toLowerCase()) || cur.cids.has(cid.toLowerCase());
      }
      this.log.warn('admission guard: Redis slow and no fresh PG revocation list: fail closed', { err: String(err) });
      throw new RevocationUnknownError();
    }
    if (this.cache.size > this.maxCached) this.cache.clear();
    this.cache.set(`j:${jti}`, { at: now, revoked: v[0] !== null });
    this.cache.set(`c:${cid}`, { at: now, revoked: v[1] !== null });
    if (v[0] !== null || v[1] !== null) return true;
    return o.pgAuthoritative ? inPg() : false;
  }

  private fresh(key: string, now: number): boolean | undefined {
    const c = this.cache.get(key);
    return c && now - c.at < this.cacheMs ? c.revoked : undefined;
  }

  private async fromPg(sessionId: string | null, now: number): Promise<PgSet> {
    const cur = this.pgSet;
    if (cur && cur.sessionId === sessionId && now - cur.at < this.pgRefreshMs) return cur;
    // single flight per session: one PG load serves every request waiting on it
    if (sessionId && this.pgLoading?.sessionId === sessionId) return this.pgLoading.p;
    const p = this.loadPg(sessionId, now, cur);
    if (!sessionId) return p;
    const entry = { sessionId, p: p.finally(() => { if (this.pgLoading === entry) this.pgLoading = null; }) };
    this.pgLoading = entry;
    return entry.p;
  }

  private async loadPg(sessionId: string | null, now: number, cur: PgSet | null): Promise<PgSet> {
    try {
      if (!sessionId) throw new Error('no live session id');
      const [rc, ra] = await Promise.all([
        this.o.pg.query(`SELECT customer_id::text AS id FROM waiting_room_revocation WHERE session_id = $1`, [sessionId]),
        this.o.pg.query(
          `SELECT jti::text AS id FROM waiting_room_admission WHERE session_id = $1 AND revoked_at IS NOT NULL`, [sessionId]),
      ]);
      const next = {
        at: now, sessionId,
        cids: new Set(rc.rows.map((r: { id: string }) => r.id.toLowerCase())),
        jtis: new Set(ra.rows.map((r: { id: string }) => r.id.toLowerCase())),
      };
      this.pgSet = next;
      return next;
    } catch (err) {
      // a stale list of the same session beats nothing; with none we cannot tell → fail closed
      if (cur && cur.sessionId === sessionId) return cur;
      this.log.error('admission guard: revocation list unavailable', { err: String(err) });
      throw new RevocationUnknownError();
    }
  }
}
