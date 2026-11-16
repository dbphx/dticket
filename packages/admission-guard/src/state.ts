import type { Redis } from 'ioredis';
import type { Pool } from 'pg';
import { wrKeys, type WrState } from '@dticket/wr-core';
import { silentLogger, withTimeout, type Clock, type GuardLogger } from './util.js';

export const DEFAULT_HOLD_BUDGET = 6;
export const DEFAULT_HOLD_RATE = 150;

/** The live session as PG sees it: not ENDED and already past prequeue_at (§7.9 step 1). */
export interface LiveSession { id: string; epoch: number; holdBudget: number; holdRate: number }

/** Reads the live session from PG, cached in process (5 s by default). Throws when PG fails. */
export class LiveSessionReader {
  private cache: { at: number; value: LiveSession | null } | null = null;
  private inflight: Promise<LiveSession | null> | null = null;

  constructor(private readonly o: { pg: Pool; qid: string; clock: Clock; cacheMs: number }) {}

  async get(): Promise<LiveSession | null> {
    const now = this.o.clock();
    if (this.cache && now - this.cache.at < this.o.cacheMs) return this.cache.value;
    // single flight: a burst of requests on a cold cache makes one PG query, not one each
    this.inflight ??= this.load(now).finally(() => { this.inflight = null; });
    return this.inflight;
  }

  private async load(now: number): Promise<LiveSession | null> {
    const r = await this.o.pg.query(
      `SELECT id, epoch, hold_budget, hold_rate FROM waiting_room_session
        WHERE queue_id = $1 AND state <> 'ENDED' AND prequeue_at <= now()
        ORDER BY prequeue_at DESC LIMIT 1`,
      [this.o.qid],
    );
    const row = r.rows[0] as { id: string; epoch: number; hold_budget: number; hold_rate: number } | undefined;
    const value = row ? { id: row.id, epoch: row.epoch, holdBudget: row.hold_budget, holdRate: row.hold_rate } : null;
    this.cache = { at: now, value };
    return value;
  }
}

/**
 * What the guard knows about the room. `source`:
 * - `redis`: read from cfg just now (within the 1 s cache);
 * - `last`: Redis is unreachable, this is the last gated state read from it (epoch from PG when PG has it);
 * - `pg`: decided from PG (Redis unreachable before any read, cfg missing, or last read said OFF);
 * - `unknown`: neither Redis nor PG answered; always gated, epoch only if a previous read had one.
 */
export interface StateSnapshot {
  state: WrState;
  epoch: number | null;
  sessionId: string | null;
  holdBudget: number;
  holdRate: number;
  source: 'redis' | 'last' | 'pg' | 'unknown';
  /**
   * `wr:{qid}:boot` was absent in the same read (source 'redis' only): Redis lost its data and recovery
   * has not finished, so rv:/rvc:/e:{cid} may be missing or partial.
   */
  bootMissing: boolean;
}

export interface StateResolverOpts {
  redis: Redis;
  pg: Pool;
  qid?: string;
  clock?: Clock;
  /** In-process cache of the resolved state (default 1000 ms). */
  cacheMs?: number;
  /** PG live-session cache (default 5000 ms). Ignored when `sessions` is given. */
  pgCacheMs?: number;
  redisTimeoutMs?: number;
  sessions?: LiveSessionReader;
  logger?: GuardLogger;
}

const num = (v: string | null | undefined, d: number) => {
  const n = v === null || v === undefined || v === '' ? NaN : Number(v);
  return Number.isFinite(n) ? n : d;
};

/** §7.9 step 1. Never answers OFF unless Redis cfg says OFF or PG has no live session. */
export class StateResolver {
  private readonly cfgKey: string;
  private readonly clock: Clock;
  private readonly cacheMs: number;
  private readonly timeoutMs: number;
  private readonly sessions: LiveSessionReader;
  private readonly log: GuardLogger;
  private readonly bootKey: string;
  private cached: { at: number; snap: StateSnapshot } | null = null;
  private inflight: Promise<StateSnapshot> | null = null;
  private lastGood: StateSnapshot | null = null;

  constructor(private readonly o: StateResolverOpts) {
    const k = wrKeys(o.qid ?? 'main');
    this.cfgKey = k.cfg;
    this.bootKey = k.boot;
    this.clock = o.clock ?? Date.now;
    this.cacheMs = o.cacheMs ?? 1_000;
    this.timeoutMs = o.redisTimeoutMs ?? 250;
    this.sessions = o.sessions
      ?? new LiveSessionReader({ pg: o.pg, qid: o.qid ?? 'main', clock: this.clock, cacheMs: o.pgCacheMs ?? 5_000 });
    this.log = o.logger ?? silentLogger;
  }

  async state(): Promise<WrState> {
    return (await this.snapshot()).state;
  }

  async snapshot(): Promise<StateSnapshot> {
    const now = this.clock();
    if (this.cached && now - this.cached.at < this.cacheMs) return this.cached.snap;
    this.inflight ??= this.resolve()
      .then((snap) => { this.cached = { at: now, snap }; return snap; })
      .finally(() => { this.inflight = null; });
    return this.inflight;
  }

  private async resolve(): Promise<StateSnapshot> {
    let v: (string | null)[];
    let boot: number;
    try {
      const res = await withTimeout(
        this.o.redis.pipeline()
          .hmget(this.cfgKey, 'state', 'epoch', 'sessionId', 'holdBudget', 'holdRate')
          .exists(this.bootKey)
          .exec(),
        this.timeoutMs, 'cfg read');
      if (!res) throw new Error('cfg read: empty pipeline reply');
      for (const [e] of res) if (e) throw e;
      v = res[0]![1] as (string | null)[];
      boot = res[1]![1] as number;
    } catch (err) {
      this.log.warn('admission guard: Redis unreachable, state from fallback', { err: String(err) });
      const last = this.lastGood;
      if (last && last.state !== 'OFF') {
        // gated a moment ago: stay gated; the epoch follows PG (§7.9 step 3 with Redis down)
        const live = await this.sessions.get().catch(() => null);
        return {
          ...last, epoch: live ? live.epoch : last.epoch, sessionId: live ? live.id : last.sessionId, source: 'last',
        };
      }
      return this.fromPg(last);
    }
    const [state, epoch, sessionId, holdBudget, holdRate] = v;
    if (!state) return this.fromPg(this.lastGood); // cfg missing: gated iff PG has a live session
    const snap: StateSnapshot = {
      state: state as WrState, epoch: epoch ? num(epoch, NaN) : null, sessionId: sessionId || null,
      holdBudget: num(holdBudget, DEFAULT_HOLD_BUDGET), holdRate: num(holdRate, DEFAULT_HOLD_RATE), source: 'redis',
      bootMissing: boot === 0,
    };
    if (snap.epoch !== null && !Number.isFinite(snap.epoch)) snap.epoch = null;
    this.lastGood = snap;
    return snap;
  }

  private async fromPg(last: StateSnapshot | null): Promise<StateSnapshot> {
    try {
      const live = await this.sessions.get();
      if (!live) {
        return {
          state: 'OFF', epoch: null, sessionId: null, holdBudget: DEFAULT_HOLD_BUDGET, holdRate: DEFAULT_HOLD_RATE,
          source: 'pg', bootMissing: false,
        };
      }
      return {
        state: 'ACTIVE', epoch: live.epoch, sessionId: live.id, holdBudget: live.holdBudget, holdRate: live.holdRate,
        source: 'pg', bootMissing: false,
      };
    } catch (err) {
      this.log.error('admission guard: PG unreachable too, gating with no known session', { err: String(err) });
      return {
        state: 'ACTIVE', epoch: last?.epoch ?? null, sessionId: last?.sessionId ?? null,
        holdBudget: last?.holdBudget ?? DEFAULT_HOLD_BUDGET, holdRate: last?.holdRate ?? DEFAULT_HOLD_RATE, source: 'unknown',
        bootMissing: false,
      };
    }
  }

  /** The PG reader, shared with the revocation fallback. */
  get liveSessions(): LiveSessionReader { return this.sessions; }
}
