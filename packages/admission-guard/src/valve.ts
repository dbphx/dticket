import { readFileSync } from 'node:fs';
import type { Redis } from 'ioredis';
import { WrError, wrKeys, type WrKeys } from '@dticket/wr-core';
import { DEFAULT_HOLD_BUDGET, DEFAULT_HOLD_RATE } from './state.js';
import { Lru, RedisBreaker, redisDown, silentLogger, withTimeout, type Clock, type GuardLogger } from './util.js';

// Read at runtime from the Go guard (backend/internal/guard/lua, which embeds it; runs from source). A dist build
// would have to copy lua/ alongside.
const HOLD_BUDGET_LUA = readFileSync(new URL('../../../backend/internal/guard/lua/hold_budget.lua', import.meta.url), 'utf8');
const CMD = 'wrGuardHoldBudget2';

export interface HoldLimits { holdBudget: number; holdRate: number }

export interface HoldValveOpts {
  redis: Redis;
  qid?: string;
  clock?: Clock;
  /** Number of api tasks: the in-process global limiter gets holdRate / apiTaskCount (§7.9 step 6). */
  apiTaskCount: number;
  /** Limits when check() gets none (defaults holdBudget 6, holdRate 150). */
  limits?: () => HoldLimits;
  /** Minimum spacing between two holds of one admission (default 3000 ms). */
  spacingMs?: number;
  redisTimeoutMs?: number;
  /** Bound on the in-process per-jti budget LRU (default 100 000). */
  localMaxEntries?: number;
  /** Shared with the other guard parts (createAdmissionGuard); default: one of its own. */
  breaker?: RedisBreaker;
  logger?: GuardLogger;
}

type Reply = [string, string?];

export interface HoldCheckOpts {
  /** From the guard's resolved state (cfg, or the PG session while cfg is missing). */
  limits?: HoldLimits;
  /**
   * The room is RECOVERING: an entry holding another jti may be a half-restored one (§9.1), so the
   * mismatch is answered with a transient 503 instead of ADMISSION_INVALID.
   */
  recovering?: boolean;
}

/** Valve 2 (§7.9 steps 5–6): per admission (hold_budget.lua on e:{sub}) then global (bucket2). */
export class HoldValve {
  private readonly r: Redis & Record<typeof CMD, (...a: (string | number)[]) => Promise<unknown>>;
  private readonly k: WrKeys;
  private readonly clock: Clock;
  private readonly spacing: number;
  private readonly timeoutMs: number;
  private readonly log: GuardLogger;
  /** In-process per-admission budget, keyed by jti (Redis down, or e:{sub} missing). */
  private readonly local: Lru<string, { used: number; lastAt: number }>;
  /** In-process global bucket (Redis down). */
  private bucket: { tokens: number; ts: number } | null = null;
  private readonly breaker: RedisBreaker;

  constructor(private readonly o: HoldValveOpts) {
    const r = o.redis as HoldValve['r'];
    if (typeof r[CMD] !== 'function') r.defineCommand(CMD, { numberOfKeys: 2, lua: HOLD_BUDGET_LUA });
    this.r = r;
    this.k = wrKeys(o.qid ?? 'main');
    this.clock = o.clock ?? Date.now;
    this.spacing = o.spacingMs ?? 3_000;
    this.timeoutMs = o.redisTimeoutMs ?? 250;
    this.local = new Lru(o.localMaxEntries ?? 100_000);
    this.log = o.logger ?? silentLogger;
    this.breaker = o.breaker ?? new RedisBreaker({ clock: this.clock });
  }

  /**
   * Resolves when one hold is granted. Throws WrError HOLD_BUDGET_EXCEEDED {retryAfterMs} (null = budget used
   * up), INVENTORY_BUSY (global bucket empty, or a jti mismatch while recovering), or ADMISSION_INVALID
   * (e:{sub} holds another, non-empty jti).
   */
  async check(sub: string, jti: string, o: HoldCheckOpts = {}): Promise<void> {
    const lim = o.limits ?? this.o.limits?.() ?? { holdBudget: DEFAULT_HOLD_BUDGET, holdRate: DEFAULT_HOLD_RATE };
    const local = () => this.checkLocal(jti, lim, () => this.takeLocalToken(lim));
    // breaker open: Redis counts as down, do not wait on it per request
    if (this.breaker.isOpen()) return local();
    let reply: Reply;
    try {
      reply = await this.lua(sub, jti, false, lim);
    } catch (err) {
      if (!this.down(err)) {
        // M2: alive but slow. The abandoned Lua may still commit, so also taking an in-process token would
        // let holds through on top of bucket2: fail closed instead
        this.log.warn('admission guard: Redis slow, valve 2 answers INVENTORY_BUSY', { err: String(err) });
        throw busy();
      }
      this.log.warn('admission guard: Redis unreachable, valve 2 in process', { err: String(err) });
      return local();
    }
    switch (reply[0]) {
      case 'OK': return;
      case 'BUDGET': {
        const ms = Number(reply[1]);
        throw new WrError('HOLD_BUDGET_EXCEEDED', { retryAfterMs: ms >= 0 ? ms : null });
      }
      case 'BUSY': throw busy();
      case 'JTI_MISMATCH':
        if (o.recovering) throw busy();
        throw new WrError('ADMISSION_INVALID');
      case 'NO_ENTRY':
        // Redis lost the entry, or holds it without its jti yet (recovery restores it): the budget runs in
        // process, the bucket stays global
        return this.checkLocal(jti, lim, async () => {
          try {
            return (await this.lua(sub, jti, true, lim))[0] === 'OK';
          } catch (err) {
            // slow (not down): no in-process token on top of a Lua that may still commit → 503
            return this.down(err) ? this.takeLocalToken(lim) : false;
          }
        });
      default: throw new Error(`hold_budget.lua: unexpected reply ${String(reply[0])}`);
    }
  }

  /** Records the failure in the breaker; true = Redis is down (in-process fallback allowed). */
  private down(err: unknown): boolean {
    this.breaker.failure();
    return redisDown(this.r, err, this.breaker);
  }

  /**
   * NB: withTimeout only stops waiting. A Lua call that times out is not cancelled and may still commit
   * in Redis. So a timeout on a ready connection answers 503 (M2); only a connection that is down (or an
   * open breaker) moves to the in-process valve, where an abandoned call can still double-count a hold
   * (accepted, §7.9 step 5).
   */
  private async lua(sub: string, jti: string, skipEntry: boolean, lim: HoldLimits): Promise<Reply> {
    const k = this.k;
    const reply = (await withTimeout(
      this.r[CMD](k.entry(sub), k.bucket2, jti, k.prefix, skipEntry ? '1' : '0', this.spacing, lim.holdBudget, lim.holdRate),
      this.timeoutMs, 'hold_budget.lua',
    )) as Reply;
    this.breaker.success();
    return reply;
  }

  /** Same rules as the Lua: budget check, then the global token, then commit (no burn on a 503). */
  private async checkLocal(jti: string, lim: HoldLimits, takeToken: () => boolean | Promise<boolean>): Promise<void> {
    const now = this.clock();
    const cur = this.local.get(jti) ?? { used: 0, lastAt: Number.NEGATIVE_INFINITY };
    if (cur.used >= lim.holdBudget) throw new WrError('HOLD_BUDGET_EXCEEDED', { retryAfterMs: null });
    if (now - cur.lastAt < this.spacing) {
      throw new WrError('HOLD_BUDGET_EXCEEDED', { retryAfterMs: this.spacing - (now - cur.lastAt) });
    }
    // reserve before the (possibly async) token take so concurrent calls of one jti see it; refund on a 503
    this.local.set(jti, { used: cur.used + 1, lastAt: now });
    let ok = false;
    try {
      ok = await takeToken();
    } finally {
      if (!ok) this.local.set(jti, cur);
    }
    if (!ok) throw busy();
  }

  /** In-process bucket: refill and capacity holdRate / apiTaskCount. */
  private takeLocalToken(lim: HoldLimits): boolean {
    const now = this.clock();
    const rate = lim.holdRate / Math.max(1, this.o.apiTaskCount);
    const b = this.bucket ?? { tokens: rate, ts: now };
    b.tokens = Math.min(rate, b.tokens + Math.max(0, now - b.ts) * rate / 1000);
    b.ts = now;
    this.bucket = b;
    if (b.tokens < 1) return false;
    b.tokens -= 1;
    return true;
  }
}

const busy = () => new WrError('INVENTORY_BUSY', { retryAfterS: 1 });
