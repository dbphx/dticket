// Internal routes (dev health, Redis failover events) and the http → controller failover bridge.
import { afterAll, afterEach, beforeAll, describe, expect, it } from 'vitest';
import { RedisEventSink } from '../../src/adapters/redis-events.js';
import { RedisHealthMetrics } from '../../src/adapters/metrics.js';
import { WrOpeningJob } from '../../src/controller/opening.js';
import { WrRecoveryJob } from '../../src/controller/recovery.js';
import { makeApp, seed, startHttpEnv, stopHttpEnv, type App, type HttpEnv } from './helpers.js';

let e: HttpEnv;
let a: App | undefined;
beforeAll(async () => { e = await startHttpEnv(); }, 180_000);
afterAll(() => stopHttpEnv(e));
afterEach(async () => {
  await a?.app.close();
  a = undefined;
});

const snsFailover = {
  Type: 'Notification',
  Message: JSON.stringify({ 'ElastiCache:FailoverComplete': 'dticket-core-001' }),
};

describe('POST /internal/dev/health', () => {
  it('sets DevMetrics (ts = now) and the Redis health hash the controller reads', async () => {
    await seed(e);
    a = await makeApp(e);
    const before = Date.now();
    const r = await a.app.inject({ method: 'POST', url: '/internal/dev/health', payload: { holdP95Ms: 900, pgCpu: 40, api5xxPct: 0.5 } });
    expect(r.statusCode).toBe(204);
    const h = await a.metrics.read();
    expect(h).toMatchObject({ holdP95Ms: 900, pgCpu: 40, api5xxPct: 0.5 });
    expect(h!.ts).toBeGreaterThanOrEqual(before);
    const fromRedis = await new RedisHealthMetrics(e.r.redis).read();
    expect(fromRedis).toEqual(h);
  });

  it('rejects a bad body with 400', async () => {
    await seed(e);
    a = await makeApp(e);
    const r = await a.app.inject({ method: 'POST', url: '/internal/dev/health', payload: { holdP95Ms: 'x' } });
    expect(r.statusCode).toBe(400);
    expect(r.json().error.code).toBe('BAD_REQUEST');
  });

  it('is not registered in production', async () => {
    await seed(e);
    a = await makeApp(e, { nodeEnv: 'production' });
    const r = await a.app.inject({ method: 'POST', url: '/internal/dev/health', payload: { holdP95Ms: 1, pgCpu: 1, api5xxPct: 0 } });
    expect(r.statusCode).toBe(404);
  });
});

describe('POST /internal/redis-events → controller (bridge)', () => {
  it('requires X-Internal-Token', async () => {
    await seed(e);
    a = await makeApp(e);
    for (const headers of [{}, { 'x-internal-token': 'nope' }]) {
      const r = await a.app.inject({ method: 'POST', url: '/internal/redis-events', headers, payload: { type: 'FAILOVER' } });
      expect(r.statusCode).toBe(401);
    }
    expect(await e.r.redis.exists('wr:main:failoverEvent')).toBe(0);
  });

  it('401 when INTERNAL_TOKEN is unset, even with an empty header', async () => {
    await seed(e);
    a = await makeApp(e, { internalToken: undefined });
    const r = await a.app.inject({ method: 'POST', url: '/internal/redis-events', headers: { 'x-internal-token': '' }, payload: { type: 'FAILOVER' } });
    expect(r.statusCode).toBe(401);
  });

  it('SNS failover → key in Redis → recovery.needed() picks it up, clears it with a compare', async () => {
    await seed(e);
    await e.r.redis.set(e.h.k.boot, 'b');
    a = await makeApp(e);
    const r = await a.app.inject({ method: 'POST', url: '/internal/redis-events', headers: { 'x-internal-token': 'itok' }, payload: snsFailover });
    expect(r.statusCode).toBe(202);
    expect(await e.r.redis.exists('wr:main:failoverEvent')).toBe(1);

    const sink = new RedisEventSink();
    const recovery = new WrRecoveryJob({ store: e.r.store, repo: e.repo, opening: new WrOpeningJob({ store: e.r.store, repo: e.repo }), sink });
    expect(await recovery.needed()).toBe(true);
    expect(sink.pending()).toBe(true);
    expect(sink.last?.type).toBe('FAILOVER');
    expect(await e.r.redis.exists('wr:main:failoverEvent')).toBe(0);
    sink.clear();
    expect(await recovery.needed()).toBe(false);
  });

  it('accepts {type} directly (REBOOT) and ignores unrelated SNS messages', async () => {
    await seed(e);
    a = await makeApp(e);
    let r = await a.app.inject({ method: 'POST', url: '/internal/redis-events', headers: { 'x-internal-token': 'itok' }, payload: { type: 'REBOOT' } });
    expect(r.statusCode).toBe(202);
    expect(JSON.parse((await e.r.redis.get('wr:main:failoverEvent'))!)).toMatchObject({ type: 'REBOOT' });
    await e.r.redis.del('wr:main:failoverEvent');
    r = await a.app.inject({
      method: 'POST', url: '/internal/redis-events', headers: { 'x-internal-token': 'itok' },
      payload: { Type: 'Notification', Message: JSON.stringify({ 'ElastiCache:SnapshotComplete': 'x' }) },
    });
    expect(r.statusCode).toBe(200);
    expect(await e.r.redis.exists('wr:main:failoverEvent')).toBe(0);
  });

  it('take() never deletes an event written after it was read', async () => {
    await seed(e);
    await e.r.store.publishFailoverEvent({ type: 'FAILOVER', at: 1 });
    const raw = await e.r.redis.get('wr:main:failoverEvent');
    await e.r.store.publishFailoverEvent({ type: 'REBOOT', at: 2 });
    // compare-delete with the stale value is a no-op
    expect(await e.r.store.clearFailoverEvent(raw!)).toBe(false);
    expect(await e.r.store.takeFailoverEvent()).toMatchObject({ type: 'REBOOT', at: 2 });
    expect(await e.r.store.takeFailoverEvent()).toBeNull();
  });
});
