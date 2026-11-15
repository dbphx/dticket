// Wiring for the `controller` role (WR_ROLE=controller). Task 9's main.ts calls createController();
// the real OpeningJob / RecoveryJob (Task 8) are the defaults.
import type { Redis } from 'ioredis';
import type { Pool } from 'pg';
import type { EventAvailabilitySource } from '../adapters/event-availability.js';
import type { MetricsProvider } from '../adapters/metrics.js';
import { RedisEventSink } from '../adapters/redis-events.js';
import { WrRepo } from '../pg/repo.js';
import { WrStore } from '../redis/store.js';
import type { OpeningJob, RecoveryJob } from './jobs.js';
import { WrOpeningJob } from './opening.js';
import { WrRecoveryJob } from './recovery.js';
import { Controller, type Logger } from './tick.js';

export * from './jobs.js';
export * from './leader.js';
export * from './opening.js';
export * from './recovery.js';
export * from './session-cfg.js';
export * from './status-builder.js';
export * from './tick.js';

export interface ControllerRoleOptions {
  redis: Redis;
  pool: Pool;
  metrics: MetricsProvider;
  /** Defaults to WrOpeningJob / WrRecoveryJob. */
  opening?: OpeningJob;
  recovery?: RecoveryJob;
  /** Failover/reboot events (§9.1); `POST /internal/redis-events` (Task 9) feeds the same instance. */
  redisEvents?: RedisEventSink;
  events?: EventAvailabilitySource;
  qid?: string;
  logger?: Logger;
  /** Leader id; defaults to `${hostname}-${pid}-${random}`. */
  id?: string;
}

export function createController(o: ControllerRoleOptions): Controller {
  const qid = o.qid ?? 'main';
  const store = new WrStore(o.redis, qid);
  const repo = new WrRepo(o.pool);
  const opening = o.opening ?? new WrOpeningJob({ store, repo, qid, logger: o.logger });
  const recovery = o.recovery ?? new WrRecoveryJob({
    store, repo, opening, sink: o.redisEvents ?? new RedisEventSink(), qid, logger: o.logger,
  });
  return new Controller({
    store, repo, metrics: o.metrics, opening, recovery, events: o.events, qid, logger: o.logger, id: o.id,
  });
}
