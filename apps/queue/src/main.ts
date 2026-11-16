// Process entry: WR_ROLE=http (queue-http, Fastify) or WR_ROLE=controller (tick loop). Spec 06 §3.
import 'reflect-metadata';
import { hostname } from 'node:os';
import { DEV_EVENTS_PATH, DevMetrics, FileEventAvailability, RedisEventSink, RedisHealthMetrics } from './adapters/index.js';
import { loadConfigOrExit, type AppConfig } from './config.js';
import { createController } from './controller/controller.module.js';
import { EntryRestorer } from './controller/recovery.js';
import { createHttpApp } from './http/http.module.js';
import { createPool } from './pg/pool.js';
import { WrRepo } from './pg/repo.js';
import { TicketWriter } from './pg/ticket-writer.js';
import { createRedis } from './redis/client.js';
import { WrStore } from './redis/store.js';

const SHUTDOWN_TIMEOUT_MS = 15_000;

function onSignals(stop: () => Promise<void>): void {
  let stopping = false;
  const handler = (sig: NodeJS.Signals) => {
    if (stopping) return;
    stopping = true;
    console.info(`[queue] ${sig}: shutting down`);
    setTimeout(() => {
      console.error('[queue] shutdown timed out');
      process.exit(1);
    }, SHUTDOWN_TIMEOUT_MS).unref();
    stop().then(
      () => process.exit(0),
      (err) => { console.error('[queue] shutdown failed', err); process.exit(1); },
    );
  };
  process.once('SIGTERM', handler);
  process.once('SIGINT', handler);
}

// http: a PG call must fail fast rather than wait silently (redeem INSERTs synchronously, and a
// reservation older than 5 s without a PG row is treated as stranded by the next request).
// (connect timeout and pool size: PG_CONNECT_TIMEOUT_MS / PG_POOL_MAX, config.ts)
const HTTP_PG_QUERY_TIMEOUT_MS = 3_000;

async function runHttp(cfg: AppConfig): Promise<void> {
  const redis = createRedis(cfg.redisUrl);
  const pool = createPool(cfg.databaseUrl, {
    max: cfg.pgPoolMax, connectionTimeoutMillis: cfg.pgConnectTimeoutMs, queryTimeoutMillis: HTTP_PG_QUERY_TIMEOUT_MS,
  });
  const store = new WrStore(redis, cfg.qid);
  const repo = new WrRepo(pool);
  const app = await createHttpApp({
    redis, store, repo, ring: cfg.ring!, signer: cfg.signer!, adapters: cfg.adapters,
    writer: new TicketWriter(repo), restorer: new EntryRestorer(store, repo),
    internalToken: cfg.internalToken, nodeEnv: cfg.nodeEnv,
    trustProxy: cfg.trustProxy, trustCloudfrontHeader: cfg.trustCloudfrontHeader, adminEnabled: cfg.adminEnabled, instanceId: `${hostname()}-${process.pid}`, qid: cfg.qid,
  }, { nestLogs: true });
  onSignals(async () => {
    await app.close(); // stops accepting, then the TicketWriter's final flush
    await redis.quit();
    await pool.end();
  });
  await app.listen({ port: cfg.port, host: cfg.host });
  console.info(`[queue] http listening on ${cfg.host}:${cfg.port}`);
}

async function runController(cfg: AppConfig): Promise<void> {
  const redis = createRedis(cfg.redisUrl);
  const pool = createPool(cfg.databaseUrl, { max: cfg.pgPoolMax, connectionTimeoutMillis: cfg.pgConnectTimeoutMs });
  // mock metrics: /internal/dev/health (in queue-http) writes wr:{qid}:health, read here
  const metrics = cfg.adapters.metrics instanceof DevMetrics ? new RedisHealthMetrics(redis, cfg.qid) : cfg.adapters.metrics;
  const ctl = createController({
    redis, pool, metrics, qid: cfg.qid, redisEvents: new RedisEventSink(),
    // TODO(spec 01): real availability source; the dev file until then
    events: cfg.nodeEnv === 'production' ? undefined : new FileEventAvailability(DEV_EVENTS_PATH),
  });
  onSignals(async () => {
    await ctl.stop();
    await redis.quit();
    await pool.end();
  });
  ctl.start();
  console.info(`[queue] controller ${ctl.id} started`);
}

const cfg = loadConfigOrExit();
(cfg.role === 'http' ? runHttp(cfg) : runController(cfg)).catch((err) => {
  console.error(`[queue] ${cfg.role} failed to start`, err);
  process.exit(1);
});
