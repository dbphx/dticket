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

  constructor(private readonly o: { pg: Pool; qid: string; clock: Clock; cacheMs: number }) {}

  async get(): Promise<LiveSession | null> {
    const now = this.o.clock();
    if (this.cache && now - this.cache.at < this.o.cacheMs) return this.cache.value;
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
  private cached: { at: number; snap: StateSnapshot } | null = null;
  private lastGood: StateSnapshot | null = null;

  constructor(private readonly o: StateResolverOpts) {
    this.cfgKey = wrKeys(o.qid ?? 'main').cfg;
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
    const snap = await this.resolve();
    this.cached = { at: now, snap };
    return snap;
  }

  private async resolve(): Promise<StateSnapshot> {
    let v: (string | null)[];
    try {
      v = await withTimeout(
        this.o.redis.hmget(this.cfgKey, 'state', 'epoch', 'sessionId', 'holdBudget', 'holdRate'), this.timeoutMs, 'cfg read');
    } catch (err) {
      this.log.warn('admission guard: Redis unreachable, state from fallback', { err: String(err) });
      const last = this.lastGood;
      if (last && last.state !== 'OFF') {
        // gated a moment ago: stay gated; the epoch follows PG (§7.9 step 3 with Redis down)
        const live = await this.sessions.get().catch(() => null);
        return { ...last, epoch: live?.epoch ?? last.epoch, source: 'last' };
      }
      return this.fromPg(last);
    }
    const [state, epoch, sessionId, holdBudget, holdRate] = v;
    if (!state) return this.fromPg(this.lastGood); // cfg missing: gated iff PG has a live session
    const snap: StateSnapshot = {
      state: state as WrState, epoch: epoch ? num(epoch, NaN) : null, sessionId: sessionId || null,
      holdBudget: num(holdBudget, DEFAULT_HOLD_BUDGET), holdRate: num(holdRate, DEFAULT_HOLD_RATE), source: 'redis',
    };
    if (snap.epoch !== null && !Number.isFinite(snap.epoch)) snap.epoch = null;
    this.lastGood = snap;
    return snap;
  }

  private async fromPg(last: StateSnapshot | null): Promise<StateSnapshot> {
    try {
      const live = await this.sessions.get();
      if (!live) {
        return { state: 'OFF', epoch: null, sessionId: null, holdBudget: DEFAULT_HOLD_BUDGET, holdRate: DEFAULT_HOLD_RATE, source: 'pg' };
      }
      return { state: 'ACTIVE', epoch: live.epoch, sessionId: live.id, holdBudget: live.holdBudget, holdRate: live.holdRate, source: 'pg' };
    } catch (err) {
      this.log.error('admission guard: PG unreachable too, gating with no known session', { err: String(err) });
      return {
        state: 'ACTIVE', epoch: last?.epoch ?? null, sessionId: last?.sessionId ?? null,
        holdBudget: last?.holdBudget ?? DEFAULT_HOLD_BUDGET, holdRate: last?.holdRate ?? DEFAULT_HOLD_RATE, source: 'unknown',
      };
    }
  }

  /** The PG reader, shared with the revocation fallback. */
  get liveSessions(): LiveSessionReader { return this.sessions; }
}
