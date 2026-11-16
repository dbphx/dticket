// Task 9 fix round 1: stranded reservations self-heal, ambiguous INSERTs are adopted, firstTryAt
// survives a Redis loss, the client IP cannot be spoofed, Redis outages answer 503.
import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { decodeJwt } from 'jose';
import { RedisEventSink } from '../../src/adapters/redis-events.js';
import { WrOpeningJob } from '../../src/controller/opening.js';
import { WrRecoveryJob } from '../../src/controller/recovery.js';
import {
  makeApp, randomUUID, seed, startHttpEnv, stopHttpEnv, ticketFor, token, type App, type HttpEnv,
} from './helpers.js';

let e: HttpEnv;
let a: App | undefined;
beforeAll(async () => { e = await startHttpEnv(); }, 180_000);
afterAll(() => stopHttpEnv(e));
afterEach(async () => {
  vi.restoreAllMocks();
  await a?.app.close();
  a = undefined;
});

const post = (url: string, auth: string, payload: object, headers: Record<string, string> = {}) =>
  a!.app.inject({ method: 'POST', url, headers: { authorization: auth, ...headers }, payload });

/** Joined and called (serving = seq). */
async function called() {
  const t = await token(e);
  const j = (await post('/wr/v1/join', t.auth, { turnstileToken: 'pass' })).json();
  await e.h.setServing(j.seq);
  return { ...t, ticket: j.ticket as string, seq: j.seq as number };
}

const admissionRows = async (cid: string) =>
  (await e.pg.pool.query('SELECT * FROM waiting_room_admission WHERE customer_id = $1', [cid])).rows;

describe('stranded reservation (review 1)', () => {
  it('commit fails 3× → 503 (not 500); the next join and redeem self-heal and return the PG token', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await called();
    const commit = vi.spyOn(e.r.store, 'commitAdmission').mockRejectedValue(new Error('Connection is closed.'));
    let r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(503);
    expect(r.json().error.code).toBe('WR_RECOVERING');
    expect(commit).toHaveBeenCalledTimes(3);
    const rows = await admissionRows(c.cid);
    expect(rows).toHaveLength(1);
    expect((await e.r.store.getEntry(c.cid))).toMatchObject({ status: 'ADMITTED', admJwt: null });
    commit.mockRestore();

    // join hands back the admission from PG instead of WR_BUSY
    r = await post('/wr/v1/join', c.auth, { existingTicket: c.ticket });
    expect(r.statusCode).toBe(200);
    expect(r.json()).toMatchObject({ status: 'ADMITTED', admission: rows[0].token });
    expect((await e.r.store.getEntry(c.cid))?.admJwt).toBe(rows[0].token);
    // redeem returns the same token
    r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(200);
    expect(r.json().admission).toBe(rows[0].token);
  });

  it('redeem self-heals too (no join in between)', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await called();
    vi.spyOn(e.r.store, 'commitAdmission').mockRejectedValue(new Error('boom'));
    expect((await post('/wr/v1/redeem', c.auth, { ticket: c.ticket })).statusCode).toBe(503);
    vi.restoreAllMocks();
    const r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(200);
    expect(r.json().admission).toBe((await admissionRows(c.cid))[0].token);
  });

  it('crash between reserve and INSERT: reservation > 5 s old, no PG row → rolled back and redeemed in the same request', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await called();
    expect((await e.r.store.redeem(c.cid, c.seq, 'dead0000-0000-7000-8000-000000000000')).kind).toBe('RESERVED');
    // a fresh reservation (< 5 s) is treated as in flight
    let r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(429);
    expect(r.json().error.details.retryAfterMs).toBeLessThanOrEqual(1000);
    await e.r.redis.hset(e.h.k.entry(c.cid), 'resAt', String(Date.now() - 6_000));
    r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(200);
    const jti = decodeJwt(r.json().admission).jti!;
    expect(jti).not.toBe('dead0000-0000-7000-8000-000000000000');
    expect(await e.r.redis.zrange(e.h.k.active, 0, -1)).toEqual([jti]);
    expect(await admissionRows(c.cid)).toHaveLength(1);
  });

  it('join after the crash: stale reservation rolled back → the customer keeps their number', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await called();
    await e.r.store.redeem(c.cid, c.seq, 'dead0000-0000-7000-8000-000000000001');
    await e.r.redis.hset(e.h.k.entry(c.cid), 'resAt', String(Date.now() - 6_000));
    const r = await post('/wr/v1/join', c.auth, { existingTicket: c.ticket });
    expect(r.statusCode).toBe(200);
    expect(r.json()).toMatchObject({ status: 'WAITING', seq: c.seq });
    expect(await e.r.redis.zcard(e.h.k.active)).toBe(0);
  });
});

describe('ambiguous INSERT (review 2)', () => {
  it('23505: an earlier attempt committed in PG → adopted, 200 with that token', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    const c = await called();
    const jti = randomUUID();
    const exp = new Date(Date.now() + 800_000);
    await e.repo.insertAdmission({
      jti, sessionId: sid, customerId: c.cid, seq: c.seq, kid: 'wra-1', token: 'earlier-token',
      redeemedAt: new Date(), expiresAt: exp, holdsUsed: 0, releasedAt: null, revokedAt: null,
    });
    const r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(200);
    expect(r.json()).toEqual({ admission: 'earlier-token', expiresAt: exp.toISOString(), serverTime: expect.any(Number) });
    expect(await e.r.redis.zrange(e.h.k.active, 0, -1)).toEqual([jti]);
    expect(await e.r.store.getEntry(c.cid)).toMatchObject({ status: 'ADMITTED', jti, admJwt: 'earlier-token' });
    expect(await admissionRows(c.cid)).toHaveLength(1);
  });

  it('INSERT committed but the client saw an error → adopted in the same request', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await called();
    const real = e.repo.insertAdmission.bind(e.repo);
    vi.spyOn(e.repo, 'insertAdmission').mockImplementationOnce(async (row) => {
      await real(row);
      throw new Error('Connection terminated unexpectedly');
    });
    const r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(200);
    const rows = await admissionRows(c.cid);
    expect(rows).toHaveLength(1);
    expect(r.json().admission).toBe(rows[0].token);
    expect((await e.r.store.getEntry(c.cid))?.admJwt).toBe(rows[0].token);
  });

  it('commit answers 0 because the customer was revoked meanwhile → 403 WR_REVOKED', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await called();
    vi.spyOn(e.r.store, 'commitAdmission').mockImplementationOnce(async (cid) => {
      await e.h.revokeCid(cid);
      await e.r.redis.hset(e.h.k.entry(cid), 'status', 'REVOKED');
      return false;
    });
    const r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(403);
    expect(r.json().error.code).toBe('WR_REVOKED');
  });
});

describe('firstTryAt survives Redis loss (review 3)', () => {
  it('WR_BUSY persists firstTryAt; FLUSHALL + recovery; the customer is not expired', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    const c = await called();
    // called at activeClock 1 000; first try at 101 000 (inside the 600 s window) hits an empty bucket
    await e.h.addPassed(1_000, c.seq);
    await e.h.setActiveClock(101_000);
    await e.r.redis.hset(e.h.k.bucket1, 'tokens', '0', 'ts', String(Date.now() + 60_000));
    const r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(429);
    await a.writer.flush();
    expect(await e.repo.ticket(sid, c.cid)).toMatchObject({ status: 'WAITING', firstTryAtClock: 101_000 });

    // PG knows N reached seq at clock 1 000, and the clock has run to 701 000 (> window after the call)
    await e.repo.appendServingLog({ sessionId: sid, activeClockMs: 1_000, serving: c.seq, issued: c.seq });
    await e.repo.appendServingLog({ sessionId: sid, activeClockMs: 701_000, serving: c.seq, issued: c.seq });
    await e.r.redis.flushall();
    await e.r.store.acquireLeader('L', 60_000);
    const sink = new RedisEventSink();
    const recovery = new WrRecoveryJob({ store: e.r.store, repo: e.repo, opening: new WrOpeningJob({ store: e.r.store, repo: e.repo }), sink });
    await recovery.run('BOOT_MISSING', { leaderId: 'L', signal: new AbortController().signal });
    expect(await e.r.store.getEntry(c.cid)).toMatchObject({ status: 'WAITING', firstTryAt: 101_000 });

    const again = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(again.statusCode).toBe(200);
  });

  it('ADMITTED → USED_UP flip is persisted', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    const t = await token(e);
    await e.h.putEntry(t.cid, { seq: 3, status: 'ADMITTED', jti: randomUUID(), admExp: Date.now() - 60_000, admJwt: 'old' });
    const r = await post('/wr/v1/redeem', t.auth, { ticket: ticketFor(e, t.cid, 3) });
    expect(r.statusCode).toBe(410);
    expect(r.json().error.details).toEqual({ reason: 'USED_UP' });
    await a.writer.flush();
    expect(await e.repo.ticket(sid, t.cid)).toMatchObject({ status: 'USED_UP', seq: 3 });
  });
});

describe('trusted client IP (review 4)', () => {
  it('1 proxy hop: a spoofed X-Forwarded-For yields the proxy-appended address', async () => {
    const sid = await seed(e);
    a = await makeApp(e, { trustProxy: 1 });
    const t = await token(e);
    await post('/wr/v1/join', t.auth, { turnstileToken: 'pass' }, { 'x-forwarded-for': '6.6.6.6, 198.51.100.7' });
    await a.writer.flush();
    expect((await e.repo.ticket(sid, t.cid))?.clientIp).toBe('198.51.100.7');
  });

  it('CloudFront-Viewer-Address only when TRUST_CLOUDFRONT_HEADER', async () => {
    const sid = await seed(e);
    const h = { 'x-forwarded-for': '198.51.100.7', 'cloudfront-viewer-address': '2001:db8::5:51234' };
    a = await makeApp(e, { trustProxy: 1 });
    const t1 = await token(e);
    await post('/wr/v1/join', t1.auth, { turnstileToken: 'pass' }, h);
    await a.app.close();
    a = await makeApp(e, { trustProxy: 1, trustCloudfrontHeader: true });
    const t2 = await token(e);
    await post('/wr/v1/join', t2.auth, { turnstileToken: 'pass' }, h);
    await a.writer.flush();
    expect((await e.repo.ticket(sid, t2.cid))?.clientIp).toBe('2001:db8::5');
    // the first app's writer flushed on close
    expect((await e.repo.ticket(sid, t1.cid))?.clientIp).toBe('198.51.100.7');
  });
});

describe('Redis outage errors (minor)', () => {
  it.each(['Connection is closed.', 'READONLY You can\'t write against a read only replica.', 'LOADING Redis is loading'])(
    '%s → 503 WR_RECOVERING', async (msg) => {
      await seed(e);
      a = await makeApp(e);
      const c = await called();
      vi.spyOn(e.r.store, 'redeem').mockRejectedValueOnce(new Error(msg));
      const r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
      expect(r.statusCode).toBe(503);
      expect(r.json().error.code).toBe('WR_RECOVERING');
      expect(r.headers['retry-after']).toBe('5');
    });

  it('ECONNREFUSED / MaxRetriesPerRequestError → 503', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await called();
    const refused = Object.assign(new Error('connect ECONNREFUSED 127.0.0.1:6379'), { code: 'ECONNREFUSED' });
    const maxRetries = Object.assign(new Error('Reached the max retries per request limit'), { name: 'MaxRetriesPerRequestError' });
    for (const err of [refused, maxRetries]) {
      vi.spyOn(e.r.store, 'redeem').mockRejectedValueOnce(err);
      expect((await post('/wr/v1/redeem', c.auth, { ticket: c.ticket })).statusCode).toBe(503);
    }
  });
});

/** A promise you resolve from outside. */
function gate() {
  let open!: () => void;
  const p = new Promise<void>((r) => (open = r));
  return { p, open };
}
async function until(cond: () => boolean, ms = 5_000) {
  const end = Date.now() + ms;
  while (!cond()) {
    if (Date.now() > end) throw new Error('until: timed out');
    await new Promise((r) => setTimeout(r, 10));
  }
}

describe('fix round 2', () => {
  it('I-1: R1 stalls in INSERT, R2 decides rollback, R1 commits, then R2 rolls back → no-op; one live jti', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await called();
    const realInsert = e.repo.insertAdmission.bind(e.repo);
    const realRollback = e.r.store.rollbackAdmission.bind(e.r.store);
    const insertGate = gate();
    const rollbackGate = gate();
    let inInsert = false;
    let inRollback = false;
    vi.spyOn(e.repo, 'insertAdmission').mockImplementation(async (row) => {
      inInsert = true;
      await insertGate.p;
      return realInsert(row);
    });
    vi.spyOn(e.r.store, 'rollbackAdmission').mockImplementation(async (cid, jti) => {
      inRollback = true;
      await rollbackGate.p;
      return realRollback(cid, jti);
    });

    const r1 = post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    await until(() => inInsert);
    await e.r.redis.hset(e.h.k.entry(c.cid), 'resAt', String(Date.now() - 6_000)); // R1 looks stranded
    const r2 = post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    await until(() => inRollback); // R2 found no PG row and decided to roll back
    insertGate.open();
    const res1 = await r1;
    expect(res1.statusCode).toBe(200);
    // valve 1 is empty now: if the stale rollback reset the committed entry, R2's re-redeem could not
    // repair it (429) and `active` would be one short while the customer holds a valid token
    await e.r.redis.hset(e.h.k.bucket1, 'tokens', '0', 'ts', String(Date.now() + 60_000));
    rollbackGate.open();
    const res2 = await r2;
    expect(res2.statusCode).toBe(200);
    const token1 = res1.json().admission;
    expect(res2.json().admission).toBe(token1);
    const jti1 = decodeJwt(token1).jti!;
    expect(await e.r.redis.zrange(e.h.k.active, 0, -1)).toEqual([jti1]);
    expect(await e.r.store.getEntry(c.cid)).toMatchObject({ status: 'ADMITTED', jti: jti1, admJwt: token1 });
    expect(await admissionRows(c.cid)).toHaveLength(1);
  });

  async function pgAdmission(sid: string, cid: string, seq: number, over: { expiresAt?: Date; releasedAt?: Date; revokedAt?: Date } = {}) {
    const jti = randomUUID();
    await e.repo.insertAdmission({
      jti, sessionId: sid, customerId: cid, seq, kid: 'wra-1', token: `tok-${jti}`, redeemedAt: new Date(),
      expiresAt: over.expiresAt ?? new Date(Date.now() + 600_000), holdsUsed: 0,
      releasedAt: over.releasedAt ?? null, revokedAt: over.revokedAt ?? null,
    });
    return jti;
  }

  it('M-2: a released PG admission is used up: 410 USED_UP, jti not put back into active', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    const c = await called();
    const jti = await pgAdmission(sid, c.cid, c.seq, { releasedAt: new Date() });
    const r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(410);
    expect(r.json().error.details).toEqual({ reason: 'USED_UP' });
    expect(await e.r.redis.zcard(e.h.k.active)).toBe(0);
    expect((await e.r.redis.zrange(e.h.k.active, 0, -1))).not.toContain(jti);
    expect(await e.r.store.getEntry(c.cid)).toMatchObject({ status: 'USED_UP', seq: c.seq });
    await a.writer.flush();
    expect(await e.repo.ticket(sid, c.cid)).toMatchObject({ status: 'USED_UP' });
  });

  it('M-4: a revoked PG admission → 403 and the reservation leaves active', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    const c = await called();
    await pgAdmission(sid, c.cid, c.seq, { revokedAt: new Date() });
    const r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(403);
    expect(r.json().error.code).toBe('WR_REVOKED');
    expect(await e.r.redis.zcard(e.h.k.active)).toBe(0);
  });

  it('M-4: commit answers 0 after a revocation → the reserved jti leaves active', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await called();
    vi.spyOn(e.r.store, 'commitAdmission').mockImplementationOnce(async (cid) => {
      await e.h.revokeCid(cid);
      await e.r.redis.hset(e.h.k.entry(cid), 'status', 'REVOKED');
      return false;
    });
    expect((await post('/wr/v1/redeem', c.auth, { ticket: c.ticket })).statusCode).toBe(403);
    expect(await e.r.redis.zcard(e.h.k.active)).toBe(0);
  });

  it('M-5: join over an expired PG admission → USED_UP, re-queued with a new seq in the same request', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    const c = await called();
    // a stranded reservation for c.seq whose admission in PG has already run out
    await e.r.store.redeem(c.cid, c.seq, randomUUID());
    await pgAdmission(sid, c.cid, c.seq, { expiresAt: new Date(Date.now() - 60_000) });
    const r = await post('/wr/v1/join', c.auth, { existingTicket: c.ticket });
    expect(r.statusCode).toBe(200);
    const b = r.json();
    expect(b.status).toBe('WAITING');
    expect(b.seq).toBeGreaterThan(c.seq);
    expect(await e.r.redis.zcard(e.h.k.active)).toBe(0);
  });

  it('M-3: RESERVED + firstTryAt with a full writer: enqueued once, after commit; the reservation is not stranded', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await called();
    const enq = vi.spyOn(a.writer, 'enqueue').mockImplementation(() => { throw new Error('TicketWriter buffer full'); });
    const r = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(503);
    expect(enq).toHaveBeenCalledTimes(1);
    expect(enq.mock.calls[0]![1]).toMatchObject({ status: 'ADMITTED', firstTryAtClock: expect.any(Number) });
    // committed, not stranded: the retry gets the same admission
    enq.mockRestore();
    const again = await post('/wr/v1/redeem', c.auth, { ticket: c.ticket });
    expect(again.statusCode).toBe(200);
    expect(again.json().admission).toBe((await admissionRows(c.cid))[0].token);
  });
});

