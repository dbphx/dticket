import type { Health } from '@dticket/wr-core';

export interface MetricsProvider {
  read(): Promise<Health | null>;
}

/** In-memory health; Task 9's /internal/dev/health route calls set(). */
export class DevMetrics implements MetricsProvider {
  private value: Health | null = null;
  set(h: Health): void { this.value = h; }
  async read(): Promise<Health | null> { return this.value; }
}

export class RealMetrics implements MetricsProvider {
  async read(): Promise<never> {
    // TODO(spec 05 §7): read health from CloudWatch.
    throw new Error('not implemented: CloudWatch metrics (spec 05 §7)');
  }
}
