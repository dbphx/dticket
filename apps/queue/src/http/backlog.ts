import { computeBacklog, computeRedeemRatio } from '@dticket/wr-core';
import type { WrCfg, WrStore } from '../redis/store.js';

const CACHE_MS = 1_000;

/**
 * Spec 06 §6.3 backlog, approximated from `stats:{sec}` for the WR_BUSY retry hint (§7.3). Precision is
 * not critical, so one estimate is shared by every 429 of the same second.
 */
export class BacklogEstimator {
  private cache: { at: number; key: string; v: { backlog: number; effRate: number } } | null = null;

  constructor(private readonly store: WrStore, private readonly clock: () => number = Date.now) {}

  async estimate(cfg: WrCfg): Promise<{ backlog: number; effRate: number }> {
    const now = this.clock();
    const effRate = cfg.rate * cfg.brakeFactor;
    const key = `${cfg.sessionId}:${effRate}`;
    if (this.cache && this.cache.key === key && now - this.cache.at < CACHE_MS) return this.cache.v;
    const sec = Math.floor(now / 1000);
    const [last60, ratioWin] = await Promise.all([
      this.store.statsWindow(sec - 59, sec),
      this.store.statsWindow(sec - 120, sec - 20),
    ]);
    const ratio = computeRedeemRatio(ratioWin.redeems, ratioWin.called, (now - cfg.opensAt) / 1000);
    const v = { backlog: computeBacklog(last60.called, last60.redeems, ratio), effRate };
    this.cache = { at: now, key, v };
    return v;
  }
}
