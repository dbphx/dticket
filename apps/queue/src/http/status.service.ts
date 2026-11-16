import { wrKeys } from '@dticket/wr-core';
import type { Logger } from '../controller/tick.js';
import { buildOffStatus } from '../controller/status-builder.js';
import type { SessionRow } from '../pg/types.js';
import { recovering } from './api-error.js';
import { consoleLog, type HttpDeps } from './deps.js';

const SESSION_CACHE_MS = 1_000;
const STATS_TTL_S = 3_600;

/** Spec 06 §7.1. Serves the controller's prebuilt JSON; OFF only when PG says there is no live session. */
export class StatusService {
  private readonly log: Logger;
  private readonly k;
  /** undefined value = PG unreachable (unknown). */
  private session: { at: number; value: SessionRow | null | undefined } | null = null;

  constructor(private readonly d: HttpDeps, private readonly clock: () => number = Date.now) {
    this.log = d.log ?? consoleLog;
    this.k = wrKeys(d.qid);
  }

  /** The JSON body to send, or throws 503 WR_RECOVERING (the CDN then serves stale). */
  async body(): Promise<string> {
    const now = this.clock();
    await this.countOrigin(now);
    const session = await this.liveSession(now);
    if (session === null) return JSON.stringify(buildOffStatus(now, this.d.qid));
    let raw: string | null;
    let cfgSession: string | undefined;
    try {
      const [s, cfg] = await Promise.all([this.d.store.readStatus(), this.d.store.readCfg()]);
      raw = s;
      cfgSession = cfg?.sessionId;
    } catch (err) {
      this.log.warn('status: Redis read failed', { err });
      throw recovering();
    }
    // a live session but no status/cfg (Redis lost data, controller not seeded yet), or the cfg of
    // another session: not sure → 503
    if (!raw || !cfgSession || (session && cfgSession !== session.id)) throw recovering();
    return raw;
  }

  private async liveSession(now: number): Promise<SessionRow | null | undefined> {
    if (this.session && now - this.session.at < SESSION_CACHE_MS) return this.session.value;
    let value: SessionRow | null | undefined;
    try {
      value = await this.d.repo.liveSession(this.d.qid);
    } catch (err) {
      this.log.warn('status: PG session lookup failed', { err });
      value = undefined;
    }
    this.session = { at: now, value };
    return value;
  }

  /** `statusOrigin` per second (Task 10 exposes it as wr_status_origin_rps). Best effort. */
  private async countOrigin(now: number): Promise<void> {
    const key = this.k.stats(Math.floor(now / 1000));
    try {
      await this.d.redis.multi().hincrby(key, 'statusOrigin', 1).expire(key, STATS_TTL_S).exec();
    } catch (err) {
      this.log.warn('status: origin counter failed', { err });
    }
  }
}
