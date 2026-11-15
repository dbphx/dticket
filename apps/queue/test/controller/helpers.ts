// Shared setup for controller int tests: real Redis + PG (testkit), a fake clock and fake jobs.
import { randomUUID } from 'node:crypto';
import type { Pool } from 'pg';
import { WrRepo } from '../../src/pg/repo.js';
import { DevMetrics } from '../../src/adapters/metrics.js';
import { Controller, type ControllerDeps, type Logger } from '../../src/controller/tick.js';
import type { JobCtx, OpeningJob, RecoveryJob } from '../../src/controller/jobs.js';
import { startCtx, stopCtx, helpers, type Ctx as RedisCtx, type Helpers } from '../redis/helpers.js';
import { startPgCtx, stopPgCtx, truncateAll, type PgCtx } from '../pg/helpers.js';

/** 2026-12-01T10:00:00+07:00 */
export const T0 = Date.UTC(2026, 11, 1, 3, 0, 0);
export const MIN = 60_000;

export interface Env {
  r: RedisCtx;
  pg: PgCtx;
  h: Helpers;
  repo: WrRepo;
}

export async function startEnv(): Promise<Env> {
  const [r, pg] = await Promise.all([startCtx(), startPgCtx()]);
  return { r, pg, h: helpers(r.redis), repo: new WrRepo(pg.pool) };
}

export async function stopEnv(e: Env | undefined): Promise<void> {
  if (!e) return;
  await Promise.all([stopCtx(e.r), stopPgCtx(e.pg)]);
}

/** Clean slate: empty Redis (with a boot key, so recovery is not needed) and empty tables. */
export async function reset(e: Env): Promise<void> {
  await e.r.redis.flushdb();
  await e.r.redis.set(e.h.k.boot, 'test-boot');
  await truncateAll(e.pg.pool);
}

export interface SessionOver {
  state?: string; prequeueAt?: number; opensAt?: number; closesAt?: number | null;
  rate?: number; burst?: number | null; maxActive?: number | null; autoBrake?: boolean; hardPause?: boolean;
  messageVi?: string | null; messageEn?: string | null; epoch?: number;
}

export async function insertSession(pool: Pool, o: SessionOver = {}): Promise<string> {
  const id = randomUUID();
  const opensAt = o.opensAt ?? T0;
  await pool.query(
    `INSERT INTO waiting_room_session
       (id, queue_id, epoch, state, prequeue_at, opens_at, closes_at, rate, burst, max_active,
        auto_brake, hard_pause, message_vi, message_en, created_by)
     VALUES ($1,'main',$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
    [id, o.epoch ?? 7, o.state ?? 'ACTIVE', new Date(o.prequeueAt ?? opensAt - 15 * MIN), new Date(opensAt),
      o.closesAt == null ? null : new Date(o.closesAt), o.rate ?? 70, o.burst ?? null, o.maxActive ?? null,
      o.autoBrake ?? true, o.hardPause ?? false, o.messageVi ?? null, o.messageEn ?? null, randomUUID()],
  );
  return id;
}

export class FakeOpening implements OpeningJob {
  calls = 0;
  ctx: JobCtx | null = null;
  private pending: { resolve: () => void; reject: (e: Error) => void } | null = null;
  run(ctx: JobCtx): Promise<void> {
    this.calls++;
    this.ctx = ctx;
    return new Promise((resolve, reject) => (this.pending = { resolve, reject }));
  }
  resolve() { this.pending?.resolve(); this.pending = null; }
  reject(e: Error) { this.pending?.reject(e); this.pending = null; }
}

export class FakeRecovery implements RecoveryJob {
  need = false;
  runs: string[] = [];
  ctx: JobCtx | null = null;
  async needed() { return this.need; }
  async run(reason: 'BOOT_MISSING' | 'ISSUED_REGRESSED' | 'FAILOVER_EVENT', ctx: JobCtx) {
    this.runs.push(reason);
    this.ctx = ctx;
  }
}

export class FakeClock {
  constructor(public t: number) {}
  now = () => this.t;
  set(t: number) { this.t = t; }
  add(ms: number) { this.t += ms; }
}

export function captureLogger(): Logger & { lines: { level: string; msg: string; meta?: unknown }[] } {
  const lines: { level: string; msg: string; meta?: unknown }[] = [];
  const at = (level: string) => (msg: string, meta?: unknown) => { lines.push({ level, msg, meta }); };
  return { lines, info: at('info'), warn: at('warn'), error: at('error') };
}

export interface Harness {
  c: Controller;
  clock: FakeClock;
  opening: FakeOpening;
  recovery: FakeRecovery;
  metrics: DevMetrics;
  logger: ReturnType<typeof captureLogger>;
}

export function makeController(e: Env, over: Partial<ControllerDeps> & { t?: number } = {}): Harness {
  const clock = new FakeClock(over.t ?? T0);
  const opening = new FakeOpening();
  const recovery = new FakeRecovery();
  const metrics = new DevMetrics();
  const logger = captureLogger();
  const c = new Controller({
    store: e.r.store, repo: e.repo, metrics, opening, recovery, clock: clock.now, id: 'ctl-A', logger, ...over,
  });
  return { c, clock, opening, recovery, metrics, logger };
}

/** One tick per simulated second. */
export async function ticks(hn: Harness, n: number, stepMs = 1_000) {
  let last;
  for (let i = 0; i < n; i++) {
    hn.clock.add(stepMs);
    last = await hn.c.tickOnce();
  }
  return last!;
}
