import type { Redis } from 'ioredis';
import { wrKeys, type Health } from '@dticket/wr-core';

export interface MetricsProvider {
  read(): Promise<Health | null>;
}

/** In-memory health; the /internal/dev/health route (Task 9) calls set(). */
export class DevMetrics implements MetricsProvider {
  private value: Health | null = null;
  set(h: Health): void { this.value = h; }
  async read(): Promise<Health | null> { return this.value; }
}

/**
 * Dev/mock health shared across processes: `/internal/dev/health` runs in queue-http, the brake in the
 * controller, so the route also writes `wr:{qid}:health` (spec 06 §5.3) and the controller reads it here.
 */
export class RedisHealthMetrics implements MetricsProvider {
  private readonly key: string;
  constructor(private readonly redis: Redis, qid = 'main') {
    this.key = wrKeys(qid).health;
  }

  async write(h: Health): Promise<void> {
    await this.redis.hset(this.key, {
      holdP95Ms: String(h.holdP95Ms), pgCpu: String(h.pgCpu), api5xxPct: String(h.api5xxPct), ts: String(h.ts),
    });
  }

  async read(): Promise<Health | null> {
    const h = await this.redis.hgetall(this.key);
    if (h.ts === undefined) return null;
    const out = { holdP95Ms: Number(h.holdP95Ms), pgCpu: Number(h.pgCpu), api5xxPct: Number(h.api5xxPct), ts: Number(h.ts) };
    return Object.values(out).every(Number.isFinite) ? out : null;
  }
}

export class RealMetrics implements MetricsProvider {
  async read(): Promise<never> {
    // TODO(spec 05 §7): read health from CloudWatch.
    throw new Error('not implemented: CloudWatch metrics (spec 05 §7)');
  }
}
