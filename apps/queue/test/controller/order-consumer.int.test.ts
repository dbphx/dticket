// Spec 06 §7.6: order.paid frees the checkout slot (ZREM active jti + released_at); expired/cancelled do not.
import { randomUUID } from 'node:crypto';
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { OrderConsumer } from '../../src/controller/order-consumer.js';
import { PgOutboxSource, insertOrderEvent } from '../../src/adapters/order-events.js';
import { createController } from '../../src/controller/controller.module.js';
import { DevMetrics } from '../../src/adapters/metrics.js';
import { FakeOpening, FakeRecovery, captureLogger, insertSession, reset, startEnv, stopEnv, type Env } from './helpers.js';

let e: Env;
let consumer: OrderConsumer | null = null;
beforeAll(async () => { e = await startEnv(); }, 180_000);
afterAll(() => stopEnv(e));
beforeEach(async () => {
  vi.restoreAllMocks();
  await reset(e);
});
afterEach(async () => {
  await consumer?.stop();
  consumer = null;
});

async function admitted(sid: string) {
  const cid = randomUUID();
  const jti = randomUUID();
  const exp = Date.now() + 600_000;
  await e.repo.insertAdmission({
    jti, sessionId: sid, customerId: cid, seq: 1, kid: 'k', token: 'jwt', redeemedAt: new Date(Date.now() - 120_000),
    expiresAt: new Date(exp), holdsUsed: 0, releasedAt: null, revokedAt: null,
  });
  await e.h.putEntry(cid, { seq: 1, status: 'ADMITTED', jti, admExp: exp, admJwt: 'jwt' });
  await e.r.redis.zadd(e.h.k.active, exp, jti);
  return { cid, jti };
}
const released = async (jti: string) =>
  (await e.pg.pool.query('SELECT released_at FROM waiting_room_admission WHERE jti = $1', [jti])).rows[0].released_at;
const inActive = async (jti: string) => (await e.r.redis.zscore(e.h.k.active, jti)) !== null;
const cursor = async () =>
  (await e.pg.pool.query(`SELECT * FROM waiting_room_outbox_cursor WHERE consumer = 'waiting-room'`)).rows[0];

async function waitFor(cond: () => Promise<boolean>, ms: number): Promise<number> {
  const t0 = Date.now();
  while (Date.now() - t0 < ms) {
    if (await cond()) return Date.now() - t0;
    await new Promise((r) => setTimeout(r, 50));
  }
  throw new Error(`condition not met within ${ms} ms`);
}

function makeConsumer(leader: () => boolean = () => true) {
  consumer = new OrderConsumer({ store: e.r.store, repo: e.repo, source: new PgOutboxSource(e.pg.pool), isLeader: leader });
  return consumer;
}

describe('OrderConsumer (§7.6)', () => {
  it('order.paid outbox row → active slot released within 2s; order.expired does NOT release', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const paid = await admitted(sid);
    const other = await admitted(sid);
    makeConsumer().start();
    await insertOrderEvent(e.pg.pool, 'order.expired', { customerId: other.cid, orderId: randomUUID() });
    await insertOrderEvent(e.pg.pool, 'order.cancelled', { customerId: other.cid, orderId: randomUUID() });
    await insertOrderEvent(e.pg.pool, 'order.paid', { customerId: paid.cid, orderId: randomUUID() });
    const took = await waitFor(async () => !(await inActive(paid.jti)) && (await released(paid.jti)) !== null, 2_000);
    expect(took).toBeLessThan(2_000);
    expect(await inActive(other.jti)).toBe(true);
    expect(await released(other.jti)).toBeNull();
    // entry keeps its admission (the token stays valid until exp; only the slot is freed)
    expect((await e.r.store.getEntry(paid.cid))?.status).toBe('ADMITTED');
    const c = await cursor();
    expect(c.last_id).not.toBeNull();
  });

  it('processes each event once: the cursor advances with markReleased; a restart does not reprocess', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const x = await admitted(sid);
    const c1 = makeConsumer();
    await insertOrderEvent(e.pg.pool, 'order.paid', { customerId: x.cid });
    await e.pg.pool.query(`UPDATE outbox SET created_at = now() - interval '5 seconds'`);
    expect(await c1.pollOnce()).toBe(1);
    expect(await c1.pollOnce()).toBe(0);
    const first = await released(x.jti);
    expect(first).not.toBeNull();
    const spy = vi.spyOn(e.repo, 'markReleasedAndAdvance');
    const c2 = new OrderConsumer({ store: e.r.store, repo: e.repo, source: new PgOutboxSource(e.pg.pool), isLeader: () => true });
    expect(await c2.pollOnce()).toBe(0);
    expect(spy).not.toHaveBeenCalled();
    expect((await released(x.jti)).getTime()).toBe(first.getTime());
  });

  it('a failed PG transaction keeps the cursor (retried later; ZREM is idempotent)', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const x = await admitted(sid);
    const c = makeConsumer();
    await insertOrderEvent(e.pg.pool, 'order.paid', { customerId: x.cid });
    await e.pg.pool.query(`UPDATE outbox SET created_at = now() - interval '5 seconds'`);
    vi.spyOn(e.repo, 'markReleasedAndAdvance').mockRejectedValueOnce(new Error('pg down'));
    await expect(c.pollOnce()).rejects.toThrow('pg down');
    expect(await cursor()).toBeUndefined();
    expect(await c.pollOnce()).toBe(1);
    expect(await released(x.jti)).not.toBeNull();
  });

  it('a row committed late, with created_at older than the cursor, is still released (30 s overlap re-read)', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const x = await admitted(sid);
    const y = await admitted(sid);
    const c = makeConsumer();
    await insertOrderEvent(e.pg.pool, 'order.paid', { customerId: x.cid });
    await e.pg.pool.query(`UPDATE outbox SET created_at = now() - interval '5 seconds'`);
    expect(await c.pollOnce()).toBe(1);
    // y's order transaction began before x's (created_at = its start) but commits only now
    const late = await insertOrderEvent(e.pg.pool, 'order.paid', { customerId: y.cid });
    await e.pg.pool.query(`UPDATE outbox SET created_at = now() - interval '20 seconds' WHERE id = $1`, [late]);
    await c.pollOnce();
    expect(await inActive(y.jti)).toBe(false);
    expect(await released(y.jti)).not.toBeNull();
    // beyond the 30 s overlap it is out of reach (documented limit)
    const z = await admitted(sid);
    const lost = await insertOrderEvent(e.pg.pool, 'order.paid', { customerId: z.cid });
    await e.pg.pool.query(`UPDATE outbox SET created_at = now() - interval '60 seconds' WHERE id = $1`, [lost]);
    await c.pollOnce();
    expect(await released(z.jti)).toBeNull();
  });

  it('the overlap never releases an admission redeemed after the payment (the customer re-joined)', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const x = await admitted(sid);
    const c = makeConsumer();
    await insertOrderEvent(e.pg.pool, 'order.paid', { customerId: x.cid });
    await e.pg.pool.query(`UPDATE outbox SET created_at = now() - interval '5 seconds'`);
    expect(await c.pollOnce()).toBe(1);
    // a second admission after the paid order: the next polls re-read that order, but must not free this one
    await e.pg.pool.query(`UPDATE waiting_room_admission SET seq = 0 WHERE jti = $1`, [x.jti]);
    const jti2 = randomUUID();
    const exp = Date.now() + 600_000;
    await e.repo.insertAdmission({
      jti: jti2, sessionId: sid, customerId: x.cid, seq: 1, kid: 'k', token: 'jwt2', redeemedAt: new Date(),
      expiresAt: new Date(exp), holdsUsed: 0, releasedAt: null, revokedAt: null,
    });
    await e.h.putEntry(x.cid, { seq: 1, status: 'ADMITTED', jti: jti2, admExp: exp, admJwt: 'jwt2' });
    await e.r.redis.zadd(e.h.k.active, exp, jti2);
    expect(await c.pollOnce()).toBe(0);
    expect(await inActive(jti2)).toBe(true);
    expect(await released(jti2)).toBeNull();
  });

  it('ZREM only when e:{cid}.jti matches; unknown customers just advance the cursor', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const x = await admitted(sid);
    await e.r.redis.hset(e.h.k.entry(x.cid), 'jti', randomUUID()); // entry moved on to another admission
    const c = makeConsumer();
    await insertOrderEvent(e.pg.pool, 'order.paid', { customerId: x.cid });
    await insertOrderEvent(e.pg.pool, 'order.paid', { customerId: randomUUID() });
    await insertOrderEvent(e.pg.pool, 'order.paid', { nonsense: true });
    await e.pg.pool.query(`UPDATE outbox SET created_at = now() - interval '5 seconds'`);
    expect(await c.pollOnce()).toBe(3);
    expect(await inActive(x.jti)).toBe(true);
    expect(await released(x.jti)).not.toBeNull();
  });

  it('only polls while leader', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const x = await admitted(sid);
    let leader = false;
    makeConsumer(() => leader).start();
    await insertOrderEvent(e.pg.pool, 'order.paid', { customerId: x.cid });
    await new Promise((r) => setTimeout(r, 1_500));
    expect(await inActive(x.jti)).toBe(true);
    leader = true;
    await waitFor(async () => !(await inActive(x.jti)), 2_000);
  });

  it('createController runs it in the controller lifecycle: consumes once the controller leads, stops with it', async () => {
    const sid = await insertSession(e.pg.pool, { state: 'ACTIVE' });
    const x = await admitted(sid);
    await e.r.redis.set(e.h.k.leader, 'someone-else', 'PX', 1_500); // another leader for a moment
    const ctl = createController({
      redis: e.r.redis, pool: e.pg.pool, metrics: new DevMetrics(), id: 'ctl-orders',
      opening: new FakeOpening(), recovery: new FakeRecovery(), logger: captureLogger(),
    });
    ctl.start();
    try {
      await insertOrderEvent(e.pg.pool, 'order.paid', { customerId: x.cid });
      await new Promise((r) => setTimeout(r, 1_000));
      expect(ctl.isLeader).toBe(false);
      expect(await inActive(x.jti)).toBe(true);
      await waitFor(async () => ctl.isLeader && !(await inActive(x.jti)), 4_000);
    } finally {
      await ctl.stop();
    }
  });
});
