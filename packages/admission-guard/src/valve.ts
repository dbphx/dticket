import { readFileSync } from 'node:fs';
import type { Redis } from 'ioredis';
import { WrError, wrKeys, type WrKeys } from '@dticket/wr-core';
import { DEFAULT_HOLD_BUDGET, DEFAULT_HOLD_RATE } from './state.js';
import { Lru, silentLogger, withTimeout, type Clock, type GuardLogger } from './util.js';

// Read at runtime next to the package (runs from source like the rest of the monorepo). A dist build
// would have to copy lua/ alongside.
const HOLD_BUDGET_LUA = readFileSync(new URL('../lua/hold_budget.lua', import.meta.url), 'utf8');
const CMD = 'wrGuardHoldBudget';

export interface HoldLimits { holdBudget: number; holdRate: number }

export interface HoldValveOpts {
  redis: Redis;
  qid?: string;
  clock?: Clock;
  /** Number of api tasks: the in-process global limiter gets holdRate / apiTaskCount (§7.9 step 6). */
  apiTaskCount: number;
  /** Limits for the in-process fallback when check() gets none (the Redis path reads cfg itself). */
  limits?: () => HoldLimits;
  /** Minimum spacing between two holds of one admission (default 3000 ms). */
  spacingMs?: number;
  redisTimeoutMs?: number;
  /** Bound on the in-process per-jti budget LRU (default 100 000). */
  localMaxEntries?: number;
  logger?: GuardLogger;
}

type Reply = [string, string?];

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

  constructor(private readonly o: HoldValveOpts) {
    const r = o.redis as HoldValve['r'];
    if (typeof r[CMD] !== 'function') r.defineCommand(CMD, { numberOfKeys: 3, lua: HOLD_BUDGET_LUA });
    this.r = r;
    this.k = wrKeys(o.qid ?? 'main');
    this.clock = o.clock ?? Date.now;
    this.spacing = o.spacingMs ?? 3_000;
    this.timeoutMs = o.redisTimeoutMs ?? 250;
    this.local = new Lru(o.localMaxEntries ?? 100_000);
    this.log = o.logger ?? silentLogger;
  }

  /**
   * Resolves when one hold is granted. Throws WrError HOLD_BUDGET_EXCEEDED {retryAfterMs} (null = budget used
   * up), INVENTORY_BUSY (global bucket empty), or ADMISSION_INVALID (e:{sub} holds another jti).
   */
  async check(sub: string, jti: string, limits?: HoldLimits): Promise<void> {
    const lim = limits ?? this.o.limits?.() ?? { holdBudget: DEFAULT_HOLD_BUDGET, holdRate: DEFAULT_HOLD_RATE };
    let reply: Reply;
    try {
      reply = await this.lua(sub, jti, false);
    } catch (err) {
      this.log.warn('admission guard: Redis unreachable, valve 2 in process', { err: String(err) });
      return this.checkLocal(jti, lim, () => this.takeLocalToken(lim));
    }
    switch (reply[0]) {
      case 'OK': return;
      case 'BUDGET': {
        const ms = Number(reply[1]);
        throw new WrError('HOLD_BUDGET_EXCEEDED', { retryAfterMs: ms >= 0 ? ms : null });
      }
      case 'BUSY': throw busy();
      case 'JTI_MISMATCH': throw new WrError('ADMISSION_INVALID');
      case 'NO_ENTRY':
        // Redis lost the entry (recovery restores it): the budget runs in process, the bucket stays global
        return this.checkLocal(jti, lim, async () => {
          try {
            return (await this.lua(sub, jti, true))[0] === 'OK';
          } catch {
            return this.takeLocalToken(lim);
          }
        });
      default: throw new Error(`hold_budget.lua: unexpected reply ${String(reply[0])}`);
    }
  }

  private async lua(sub: string, jti: string, skipEntry: boolean): Promise<Reply> {
    const k = this.k;
    return (await withTimeout(
      this.r[CMD](k.cfg, k.entry(sub), k.bucket2, jti, k.prefix, skipEntry ? '1' : '0', this.spacing),
      this.timeoutMs, 'hold_budget.lua',
    )) as Reply;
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
