// Wiring for the `controller` role (WR_ROLE=controller). Task 9's main.ts calls createController();
// Task 8 supplies the real OpeningJob / RecoveryJob.
import type { Redis } from 'ioredis';
import type { Pool } from 'pg';
import type { EventAvailabilitySource } from '../adapters/event-availability.js';
import type { MetricsProvider } from '../adapters/metrics.js';
import { WrRepo } from '../pg/repo.js';
import { WrStore } from '../redis/store.js';
import type { OpeningJob, RecoveryJob } from './jobs.js';
import { Controller, type Logger } from './tick.js';

export * from './jobs.js';
export * from './leader.js';
export * from './status-builder.js';
export * from './tick.js';

export interface ControllerRoleOptions {
  redis: Redis;
  pool: Pool;
  metrics: MetricsProvider;
  opening: OpeningJob;
  recovery: RecoveryJob;
  events?: EventAvailabilitySource;
  qid?: string;
  logger?: Logger;
  /** Leader id; defaults to `${hostname}-${pid}-${random}`. */
  id?: string;
}

export function createController(o: ControllerRoleOptions): Controller {
  const qid = o.qid ?? 'main';
  return new Controller({
    store: new WrStore(o.redis, qid), repo: new WrRepo(o.pool), metrics: o.metrics,
    opening: o.opening, recovery: o.recovery, events: o.events, qid, logger: o.logger, id: o.id,
  });
}
