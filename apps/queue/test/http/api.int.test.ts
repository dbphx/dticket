// Spec 06 §7.1–7.5, §7.8 through Fastify inject against real Redis + PG and an in-process mock-identity.
import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from 'vitest';
import { createLocalJWKSet, decodeJwt, jwtVerify, type JWK } from 'jose';
import { verifyTicket } from '@dticket/wr-core';
import {
  cookieOf, makeApp, randomUUID, seed, startHttpEnv, stopHttpEnv, ticketFor, token, type App, type HttpEnv,
} from './helpers.js';

let e: HttpEnv;
let a: App;
beforeAll(async () => { e = await startHttpEnv(); }, 180_000);
afterAll(() => stopHttpEnv(e));
afterEach(async () => {
  vi.restoreAllMocks();
  await a?.app.close();
});

const CACHE = 'public, s-maxage=1, stale-while-revalidate=2, stale-if-error=300';

async function join(auth: string, body: object = { turnstileToken: 'pass' }, headers: Record<string, string> = {}) {
  return a.app.inject({ method: 'POST', url: '/wr/v1/join', headers: { authorization: auth, ...headers }, payload: body });
}
async function redeem(auth: string, body: object) {
  return a.app.inject({ method: 'POST', url: '/wr/v1/redeem', headers: { authorization: auth }, payload: body });
}
/** Joins and makes the customer callable (serving = seq). */
async function joinCalled(): Promise<{ cid: string; auth: string; ticket: string; seq: number }> {
  const t = await token(e);
  const r = await join(t.auth);
  expect(r.statusCode).toBe(200);
  const b = r.json();
  await e.h.setServing(b.seq);
  return { ...t, ticket: b.ticket, seq: b.seq };
}

describe('cfg gate (§7 preamble)', () => {
  it('any route returns 503 WR_RECOVERING when cfg is missing (never WR_OFF)', async () => {
    await seed(e);
    await e.r.redis.del(e.h.k.cfg);
    a = await makeApp(e);
    const { auth, cid } = await token(e);
    const reqs = [
      { method: 'POST' as const, url: '/wr/v1/join', payload: { turnstileToken: 'pass' } },
      { method: 'POST' as const, url: '/wr/v1/redeem', payload: { ticket: ticketFor(e, cid, 1) } },
      { method: 'GET' as const, url: '/wr/v1/me' },
      { method: 'DELETE' as const, url: '/wr/v1/me' },
      { method: 'GET' as const, url: '/wr/v1/status' }, // session live, cfg/status missing → 503 (CDN serves stale)
    ];
    for (const q of reqs) {
      const r = await a.app.inject({ ...q, headers: { authorization: auth } });
      expect(r.statusCode, q.url).toBe(503);
      expect(r.json().error.code, q.url).toBe('WR_RECOVERING');
      expect(r.headers['retry-after'], q.url).toBe('5');
    }
  });

  it('503 WR_RECOVERING when Redis throws on the cfg read', async () => {
    await seed(e);
    a = await makeApp(e);
    vi.spyOn(e.r.store, 'readCfg').mockRejectedValueOnce(new Error('redis down'));
    const r = await join((await token(e)).auth);
    expect(r.statusCode).toBe(503);
    expect(r.json().error.code).toBe('WR_RECOVERING');
  });

  it('every route except status and jwks needs a bearer token', async () => {
    await seed(e);
    await e.r.redis.set(e.h.k.status, '{"state":"ACTIVE"}');
    a = await makeApp(e);
    for (const [method, url] of [['POST', '/wr/v1/join'], ['POST', '/wr/v1/redeem'], ['GET', '/wr/v1/me'], ['DELETE', '/wr/v1/me']] as const) {
      const r = await a.app.inject({ method, url, payload: method === 'POST' ? {} : undefined });
      expect(r.statusCode, url).toBe(401);
      expect(r.json()).toEqual({ error: { code: 'UNAUTHENTICATED', message: expect.any(String) }, serverTime: expect.any(Number) });
    }
    expect((await a.app.inject({ method: 'GET', url: '/wr/v1/status' })).statusCode).toBe(200);
    expect((await a.app.inject({ method: 'GET', url: '/wr/v1/.well-known/jwks.json' })).statusCode).toBe(200);
  });
});

describe('POST /wr/v1/join (§7.2)', () => {
  it('join requires turnstile unless valid existingTicket; PHONE_NOT_VERIFIED; ACCOUNT_BLOCKED; 5/min/account RATE_LIMITED', async () => {
    await seed(e);
    a = await makeApp(e);
    const t = await token(e);
    // no turnstile → BOT_CHECK_FAILED
    let r = await join(t.auth, {});
    expect(r.statusCode).toBe(403);
    expect(r.json().error.code).toBe('BOT_CHECK_FAILED');
    r = await join(t.auth, { turnstileToken: 'fail' });
    expect(r.json().error.code).toBe('BOT_CHECK_FAILED');
    // turnstile ok
    r = await join(t.auth);
    expect(r.statusCode).toBe(200);
    const first = r.json();
    // valid existing ticket: no turnstile needed, same record back
    r = await join(t.auth, { existingTicket: first.ticket });
    expect(r.statusCode).toBe(200);
    expect(r.json().seq).toBe(first.seq);
    // invalid existing tickets are ignored (treated as absent → turnstile required); fresh account so the
    // 5/min limit is not hit by these
    const b = await token(e);
    for (const bad of [
      'garbage',
      ticketFor(e, b.cid, first.seq, { kid: 'wrt-old' }), // compromised kid
      ticketFor(e, t.cid, first.seq), // other customer
      ticketFor(e, b.cid, first.seq, { ep: 6 }), // other epoch
      ticketFor(e, b.cid, first.seq, { qid: 'other' }),
    ]) {
      r = await join(b.auth, { existingTicket: bad });
      expect(r.statusCode, bad).toBe(403);
      expect(r.json().error.code).toBe('BOT_CHECK_FAILED');
    }
    // 5/min/account: the 6th call → RATE_LIMITED; another account is unaffected (no per-IP limit)
    r = await join(b.auth);
    expect(r.statusCode).toBe(429);
    expect(r.json().error.code).toBe('RATE_LIMITED');
    expect(Number(r.headers['retry-after'])).toBeGreaterThan(0);
    expect((await join((await token(e)).auth)).statusCode).toBe(200);

    const unverified = await token(e, { phoneVerified: false });
    r = await join(unverified.auth);
    expect(r.statusCode).toBe(403);
    expect(r.json().error.code).toBe('PHONE_NOT_VERIFIED');
    const blocked = await token(e, { blocked: true });
    r = await join(blocked.auth);
    expect(r.statusCode).toBe(403);
    expect(r.json().error.code).toBe('ACCOUNT_BLOCKED');
  });

  it('rate limit counts exactly 5 per minute', async () => {
    await seed(e);
    a = await makeApp(e);
    const t = await token(e);
    for (let i = 0; i < 5; i++) expect((await join(t.auth)).statusCode).toBe(200);
    expect((await join(t.auth)).statusCode).toBe(429);
  });

  it('join in ACTIVE returns signed ticket whose seq equals entry.seq', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    const t = await token(e);
    const r = await join(t.auth, { turnstileToken: 'pass' }, { 'x-forwarded-for': '203.0.113.9, 10.0.0.1', 'x-device-hash': 'dh-1' });
    expect(r.statusCode).toBe(200);
    const b = r.json();
    const entry = (await e.r.store.getEntry(t.cid))!;
    expect(b).toEqual({ ticket: expect.any(String), status: 'WAITING', seq: entry.seq, admission: null, pollAfterMs: 3000, serverTime: expect.any(Number) });
    const p = verifyTicket(b.ticket, e.ring);
    expect(p).toMatchObject({ v: 1, kid: 'wrt-1', qid: 'main', ep: 7, cid: t.cid, seq: entry.seq });
    expect(cookieOf(r, 'dt_wrt')).toBe(`dt_wrt=${b.ticket}; Secure; SameSite=Lax; Path=/wr`);
    // the NEW entry is queued for waiting_room_ticket with IP + device hash
    await a.writer.flush();
    expect(await e.repo.ticket(sid, t.cid)).toMatchObject({ seq: entry.seq, status: 'WAITING', clientIp: '10.0.0.1', deviceHash: 'dh-1' });
  });

  it('join in PREQUEUE returns PRE with seq null', async () => {
    const sid = await seed(e, { state: 'PREQUEUE' }, 'PREQUEUE');
    a = await makeApp(e);
    const t = await token(e);
    const b = (await join(t.auth)).json();
    expect(b).toMatchObject({ status: 'PRE', seq: null, admission: null });
    expect(verifyTicket(b.ticket, e.ring).seq).toBeNull();
    await a.writer.flush();
    expect(await e.repo.ticket(sid, t.cid)).toMatchObject({ seq: null, status: 'PRE' });
  });

  it('state gate: OFF → 409 WR_OFF, DRAINING → 409 WR_CLOSED, RECOVERING → 503', async () => {
    for (const [state, status, code] of [['OFF', 409, 'WR_OFF'], ['DRAINING', 409, 'WR_CLOSED'], ['RECOVERING', 503, 'WR_RECOVERING']] as const) {
      await seed(e, { state });
      a = await makeApp(e);
      const r = await join((await token(e)).auth);
      expect(r.statusCode, state).toBe(status);
      expect(r.json().error.code, state).toBe(code);
      await a.app.close();
    }
  });

  it('revoked → 403 WR_REVOKED; ceiling reached → 503 WR_RECOVERING', async () => {
    await seed(e);
    a = await makeApp(e);
    const t = await token(e);
    await e.h.revokeCid(t.cid);
    let r = await join(t.auth);
    expect(r.statusCode).toBe(403);
    expect(r.json().error.code).toBe('WR_REVOKED');
    await e.h.setCeiling(0);
    r = await join((await token(e)).auth);
    expect(r.statusCode).toBe(503);
    expect(r.json().error.code).toBe('WR_RECOVERING');
  });

  it('ADMITTED but JWT not committed yet → 429 WR_BUSY with retryAfterMs 500–1000 (never a null token), while the reservation is in flight', async () => {
    await seed(e);
    a = await makeApp(e);
    const t = await token(e);
    await e.h.putEntry(t.cid, { seq: 3, status: 'ADMITTED', jti: randomUUID(), admExp: Date.now() + 600_000, admJwt: null });
    await e.r.redis.hset(e.h.k.entry(t.cid), 'resAt', String(Date.now())); // reserved just now, no PG row yet
    const r = await join(t.auth);
    expect(r.statusCode).toBe(429);
    const err = r.json().error;
    expect(err.code).toBe('WR_BUSY');
    expect(err.details.retryAfterMs).toBeGreaterThanOrEqual(500);
    expect(err.details.retryAfterMs).toBeLessThanOrEqual(1000);
  });

  it('NEED_PG_RESTORE: restores from PG when e:{cid} is gone; unknown ticket → new customer', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    const t = await token(e);
    const now = new Date();
    await e.repo.upsertTicketsSync(sid, [{ customerId: t.cid, seq: 42, status: 'WAITING', firstTryAtClock: null, joinedAt: now, updatedAt: now, clientIp: null, deviceHash: null }]);
    let r = await join(t.auth, { existingTicket: ticketFor(e, t.cid, 42) });
    expect(r.statusCode).toBe(200);
    expect(r.json()).toMatchObject({ status: 'WAITING', seq: 42 });
    expect((await e.r.store.getEntry(t.cid))?.seq).toBe(42);

    // a valid ticket whose seq PG does not know → treated as new
    const u = await token(e);
    r = await join(u.auth, { existingTicket: ticketFor(e, u.cid, 99) });
    expect(r.statusCode).toBe(200);
    expect(r.json().seq).not.toBe(99);

    // revoked in PG → 403
    const v = await token(e);
    await e.repo.upsertTicketsSync(sid, [{ customerId: v.cid, seq: 43, status: 'WAITING', firstTryAtClock: null, joinedAt: now, updatedAt: now, clientIp: null, deviceHash: null }]);
    await e.repo.revoke(sid, [v.cid], 'bot', randomUUID());
    r = await join(v.auth, { existingTicket: ticketFor(e, v.cid, 43) });
    expect(r.statusCode).toBe(403);
    expect(r.json().error.code).toBe('WR_REVOKED');
  });

  it('503 WR_RECOVERING when the ticket writer buffer is full', async () => {
    await seed(e);
    a = await makeApp(e);
    vi.spyOn(a.writer, 'enqueue').mockImplementation(() => { throw new Error('TicketWriter buffer full (1)'); });
    const r = await join((await token(e)).auth);
    expect(r.statusCode).toBe(503);
    expect(r.json().error.code).toBe('WR_RECOVERING');
  });
});

describe('POST /wr/v1/redeem (§7.3)', () => {
  it('redeem success inserts admission row synchronously before responding; on PG failure → 503 and Redis rolled back', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    const c = await joinCalled();

    // PG failure first
    vi.spyOn(e.repo, 'insertAdmission').mockRejectedValueOnce(new Error('pg down'));
    let r = await redeem(c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(503);
    let entry = (await e.r.store.getEntry(c.cid))!;
    expect(entry.status).toBe('WAITING');
    expect(entry.jti).toBeNull();
    expect(await e.r.redis.zcard(e.h.k.active)).toBe(0);

    // success
    r = await redeem(c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(200);
    const b = r.json();
    expect(b).toEqual({ admission: expect.any(String), expiresAt: expect.any(String), serverTime: expect.any(Number) });
    const claims = decodeJwt(b.admission);
    const rows = await e.pg.pool.query('SELECT * FROM waiting_room_admission WHERE customer_id = $1', [c.cid]);
    expect(rows.rows).toHaveLength(1);
    expect(rows.rows[0]).toMatchObject({ jti: claims.jti, session_id: sid, kid: 'wra-1', token: b.admission });
    expect(Number(rows.rows[0].seq)).toBe(c.seq);
    entry = (await e.r.store.getEntry(c.cid))!;
    expect(entry).toMatchObject({ status: 'ADMITTED', jti: claims.jti, admJwt: b.admission });
    // §5.2 claims
    const { payload } = await jwtVerify(b.admission, createLocalJWKSet(e.signer.jwks() as { keys: JWK[] }), { issuer: 'dticket-wr', audience: 'dticket-api' });
    expect(payload).toMatchObject({ sub: c.cid, qid: 'main', ep: 7, seq: c.seq });
    expect(payload.exp).toBe(Math.floor(entry.admExp! / 1000));
    expect(new Date(b.expiresAt).getTime()).toBe(entry.admExp);
    // ADMITTED queued for waiting_room_ticket
    await a.writer.flush();
    expect(await e.repo.ticket(sid, c.cid)).toMatchObject({ status: 'ADMITTED', seq: c.seq });
  });

  it('signing failure → 503 and Redis rolled back', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await joinCalled();
    vi.spyOn(e.signer, 'sign').mockRejectedValueOnce(new Error('kms'));
    const r = await redeem(c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(503);
    expect((await e.r.store.getEntry(c.cid))!.status).toBe('WAITING');
  });

  it('redeem twice → same token; cookie dt_wr Path=/v1 httpOnly', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await joinCalled();
    const r1 = await redeem(c.auth, { ticket: c.ticket });
    const r2 = await redeem(c.auth, { ticket: c.ticket });
    expect(r1.statusCode).toBe(200);
    expect(r2.statusCode).toBe(200);
    expect(r2.json().admission).toBe(r1.json().admission);
    expect(r2.json().expiresAt).toBe(r1.json().expiresAt);
    const ck = cookieOf(r1, 'dt_wr')!;
    expect(ck).toMatch(new RegExp(`^dt_wr=${r1.json().admission}; HttpOnly; Secure; SameSite=Lax; Path=/v1; Max-Age=(\\d+)$`));
    const maxAge = Number(/Max-Age=(\d+)/.exec(ck)![1]);
    expect(maxAge).toBeGreaterThan(890);
    expect(maxAge).toBeLessThanOrEqual(900);
    expect(cookieOf(r2, 'dt_wr')).toBeDefined();
    expect((await e.pg.pool.query('SELECT 1 FROM waiting_room_admission WHERE customer_id = $1', [c.cid])).rows).toHaveLength(1);
  });

  it('invalid tickets → 400 WR_TICKET_INVALID', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await joinCalled();
    for (const bad of [undefined, 'x.y', ticketFor(e, randomUUID(), c.seq), ticketFor(e, c.cid, c.seq, { ep: 8 }), ticketFor(e, c.cid, c.seq, { kid: 'wrt-old' })]) {
      const r = await redeem(c.auth, { ticket: bad });
      expect(r.statusCode).toBe(400);
      expect(r.json().error.code).toBe('WR_TICKET_INVALID');
    }
  });

  it('turnstileMode=strict requires turnstile', async () => {
    await seed(e, { turnstileMode: 'strict' });
    a = await makeApp(e);
    const c = await joinCalled();
    let r = await redeem(c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(403);
    expect(r.json().error.code).toBe('BOT_CHECK_FAILED');
    r = await redeem(c.auth, { ticket: c.ticket, turnstileToken: 'pass' });
    expect(r.statusCode).toBe(200);
  });

  it('errors follow {error:{code,message,details}} with §7.8 status codes', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    // WR_NOT_YET 409 with details.serving
    const t = await token(e);
    const j = (await join(t.auth)).json();
    let r = await redeem(t.auth, { ticket: j.ticket });
    expect(r.statusCode).toBe(409);
    expect(r.json()).toEqual({ error: { code: 'WR_NOT_YET', message: expect.any(String), details: { serving: 0 } }, serverTime: expect.any(Number) });

    // WR_TICKET_STALE 409: details.ticket is a signed ticket for the current seq, cookie refreshed
    await e.h.setServing(j.seq);
    r = await redeem(t.auth, { ticket: ticketFor(e, t.cid, j.seq + 1000) });
    expect(r.statusCode).toBe(409);
    const stale = r.json().error;
    expect(stale.code).toBe('WR_TICKET_STALE');
    expect(verifyTicket(stale.details.ticket, e.ring)).toMatchObject({ cid: t.cid, seq: j.seq, ep: 7 });
    expect(cookieOf(r, 'dt_wrt')).toBe(`dt_wrt=${stale.details.ticket}; Secure; SameSite=Lax; Path=/wr`);

    // WR_PAUSED 503
    await e.h.patchCfg({ hardPause: true });
    r = await redeem(t.auth, { ticket: j.ticket });
    expect(r.statusCode).toBe(503);
    expect(r.json().error.code).toBe('WR_PAUSED');
    await e.h.patchCfg({ hardPause: false });

    // WR_BUSY 429 with retryAfterMs (bucket empty)
    await e.r.redis.hset(e.h.k.bucket1, 'tokens', '0', 'ts', String(Date.now() + 60_000));
    r = await redeem(t.auth, { ticket: j.ticket });
    expect(r.statusCode).toBe(429);
    const busy = r.json().error;
    expect(busy.code).toBe('WR_BUSY');
    expect(busy.details.retryAfterMs).toBeGreaterThanOrEqual(350);
    expect(busy.details.retryAfterMs).toBeLessThanOrEqual(6500);
    expect(Number(r.headers['retry-after'])).toBeGreaterThanOrEqual(1);
    await e.r.redis.del(e.h.k.bucket1);

    // WR_TICKET_EXPIRED 410 with reason (redeem window passed) → EXPIRED row queued
    await e.h.putEntry(t.cid, { seq: j.seq, status: 'WAITING', firstTryAt: 700_000 });
    await e.h.addPassed(0, j.seq);
    r = await redeem(t.auth, { ticket: j.ticket });
    expect(r.statusCode).toBe(410);
    expect(r.json().error).toMatchObject({ code: 'WR_TICKET_EXPIRED', details: { reason: 'EXPIRED' } });
    await a.writer.flush();
    expect(await e.repo.ticket(sid, t.cid)).toMatchObject({ status: 'EXPIRED' });

    // WR_REVOKED 403
    await e.h.revokeCid(t.cid);
    r = await redeem(t.auth, { ticket: j.ticket });
    expect(r.statusCode).toBe(403);
    expect(r.json().error.code).toBe('WR_REVOKED');

    // no entry → 410 reason NO_ENTRY
    const u = await token(e);
    r = await redeem(u.auth, { ticket: ticketFor(e, u.cid, 1) });
    expect(r.statusCode).toBe(410);
    expect(r.json().error.details).toEqual({ reason: 'NO_ENTRY' });
  });

  it('unexpected errors → 500 INTERNAL', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await joinCalled();
    vi.spyOn(e.r.store, 'redeem').mockRejectedValueOnce(new Error('boom'));
    const r = await redeem(c.auth, { ticket: c.ticket });
    expect(r.statusCode).toBe(500);
    expect(r.json()).toEqual({ error: { code: 'INTERNAL', message: expect.any(String) }, serverTime: expect.any(Number) });
    expect(a.logs.lines.some((l) => l.level === 'error' && l.msg === 'unhandled error')).toBe(true);
  });
});

describe('GET/DELETE /wr/v1/me (§7.4, §7.5)', () => {
  it('me returns the current record with a fresh ticket', async () => {
    await seed(e);
    a = await makeApp(e);
    const t = await token(e);
    const j = (await join(t.auth)).json();
    const r = await a.app.inject({ method: 'GET', url: '/wr/v1/me', headers: { authorization: t.auth } });
    expect(r.statusCode).toBe(200);
    const b = r.json();
    expect(b).toMatchObject({ status: 'WAITING', seq: j.seq, admission: null });
    expect(verifyTicket(b.ticket, e.ring)).toMatchObject({ cid: t.cid, seq: j.seq });
    expect(cookieOf(r, 'dt_wrt')).toBeDefined();
  });

  it('me restores from PG when e:{cid} missing', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    const t = await token(e);
    const now = new Date();
    await e.repo.upsertTicketsSync(sid, [{ customerId: t.cid, seq: 77, status: 'WAITING', firstTryAtClock: null, joinedAt: now, updatedAt: now, clientIp: null, deviceHash: null }]);
    // no ticket at all → restored (ticketSeq = null)
    let r = await a.app.inject({ method: 'GET', url: '/wr/v1/me', headers: { authorization: t.auth } });
    expect(r.statusCode).toBe(200);
    expect(r.json()).toMatchObject({ status: 'WAITING', seq: 77 });
    expect((await e.r.store.getEntry(t.cid))?.seq).toBe(77);

    // ticket from the dt_wrt cookie with a mismatching seq → not restored → 404 NO_ENTRY
    await e.r.redis.del(e.h.k.entry(t.cid));
    r = await a.app.inject({ method: 'GET', url: '/wr/v1/me', headers: { authorization: t.auth, cookie: `a=b; dt_wrt=${ticketFor(e, t.cid, 5)}` } });
    expect(r.statusCode).toBe(404);
    expect(r.json().error).toMatchObject({ code: 'WR_TICKET_EXPIRED', details: { reason: 'NO_ENTRY' } });
    // matching seq via X-Queue-Ticket → restored
    r = await a.app.inject({ method: 'GET', url: '/wr/v1/me', headers: { authorization: t.auth, 'x-queue-ticket': ticketFor(e, t.cid, 77) } });
    expect(r.statusCode).toBe(200);
    expect(r.json().seq).toBe(77);

    // nobody anywhere → 404
    r = await a.app.inject({ method: 'GET', url: '/wr/v1/me', headers: { authorization: (await token(e)).auth } });
    expect(r.statusCode).toBe(404);
  });

  it('me returns the admission when ADMITTED', async () => {
    await seed(e);
    a = await makeApp(e);
    const c = await joinCalled();
    const adm = (await redeem(c.auth, { ticket: c.ticket })).json().admission;
    const r = await a.app.inject({ method: 'GET', url: '/wr/v1/me', headers: { authorization: c.auth } });
    expect(r.json()).toMatchObject({ status: 'ADMITTED', seq: c.seq, admission: adm });
  });

  it('DELETE me → 204, ABANDONED, row queued', async () => {
    const sid = await seed(e);
    a = await makeApp(e);
    const t = await token(e);
    const j = (await join(t.auth)).json();
    const r = await a.app.inject({ method: 'DELETE', url: '/wr/v1/me', headers: { authorization: t.auth } });
    expect(r.statusCode).toBe(204);
    expect(r.body).toBe('');
    expect(await e.r.store.getEntry(t.cid)).toMatchObject({ status: 'ABANDONED', seq: j.seq });
    await a.writer.flush();
    expect(await e.repo.ticket(sid, t.cid)).toMatchObject({ status: 'ABANDONED', seq: j.seq });
  });
});

describe('GET /wr/v1/status (§7.1) and jwks', () => {
  it('status has Cache-Control: public, s-maxage=1, stale-while-revalidate=2, stale-if-error=300', async () => {
    await seed(e);
    const json = JSON.stringify({ qid: 'main', ep: 7, gen: 1, state: 'ACTIVE', serving: 5 });
    await e.r.redis.set(e.h.k.status, json);
    a = await makeApp(e);
    const r = await a.app.inject({ method: 'GET', url: '/wr/v1/status' });
    expect(r.statusCode).toBe(200);
    expect(r.headers['cache-control']).toBe(CACHE);
    expect(r.headers['content-type']).toMatch(/^application\/json/);
    expect(r.json()).toEqual(JSON.parse(json));
    // every origin hit is counted
    const sec = Math.floor(Date.now() / 1000);
    let n = 0;
    let counted: number | null = null; // the second that holds the count (the hit may land in sec − 1)
    for (const s of [sec - 1, sec]) {
      const v = Number((await e.r.redis.hget(e.h.k.stats(s), 'statusOrigin')) ?? 0);
      n += v;
      if (v > 0) counted = s;
    }
    expect(n).toBe(1);
    expect(await e.r.redis.ttl(e.h.k.stats(counted!))).toBeGreaterThan(3000);
  });

  it('no live session → OFF status (with cache header); session but no status key → 503', async () => {
    await seed(e);
    await e.pg.pool.query(`UPDATE waiting_room_session SET state = 'ENDED'`);
    a = await makeApp(e);
    let r = await a.app.inject({ method: 'GET', url: '/wr/v1/status' });
    expect(r.statusCode).toBe(200);
    expect(r.headers['cache-control']).toBe(CACHE);
    expect(r.json()).toMatchObject({ state: 'OFF', ep: null });
    await a.app.close();

    await seed(e);
    a = await makeApp(e);
    r = await a.app.inject({ method: 'GET', url: '/wr/v1/status' });
    expect(r.statusCode).toBe(503);
    expect(r.headers['cache-control']).not.toBe(CACHE);
  });

  it('jwks is public with Cache-Control max-age=600', async () => {
    await seed(e);
    a = await makeApp(e);
    const r = await a.app.inject({ method: 'GET', url: '/wr/v1/.well-known/jwks.json' });
    expect(r.statusCode).toBe(200);
    expect(r.headers['cache-control']).toBe('public, max-age=600');
    expect(r.json()).toEqual(e.signer.jwks());
  });
});

describe('serverTime (Task 12 fix: client clock from origin responses, never from cached /status)', () => {
  const near = (v: unknown, t0: number, t1: number) => typeof v === 'number' && v >= t0 && v <= t1;

  it('join, me, redeem and error bodies carry serverTime (ms); /status does not', async () => {
    await seed(e);
    await e.r.redis.set(e.h.k.status, '{"state":"ACTIVE"}');
    a = await makeApp(e);
    const t0 = Date.now();
    const c = await joinCalled();
    const j = await join(c.auth);
    const me = await a.app.inject({ method: 'GET', url: '/wr/v1/me', headers: { authorization: c.auth } });
    const rd = await redeem(c.auth, { ticket: c.ticket });
    const err = await a.app.inject({ method: 'GET', url: '/wr/v1/me' }); // 401
    const st = await a.app.inject({ method: 'GET', url: '/wr/v1/status' });
    const t1 = Date.now();
    for (const [name, r] of [['join', j], ['me', me], ['redeem', rd], ['401', err]] as const) {
      expect(near(r.json().serverTime, t0, t1), `${name}: ${r.body}`).toBe(true);
    }
    expect(rd.statusCode).toBe(200);
    expect(err.statusCode).toBe(401);
    expect(st.json().serverTime).toBeUndefined();
  });
});

describe('ticket writer lifecycle', () => {
  it('flushes on shutdown and publishes writer lag to Redis', async () => {
    const sid = await seed(e);
    a = await makeApp(e, { writerLagIntervalMs: 50 });
    const t = await token(e);
    expect((await join(t.auth)).statusCode).toBe(200);
    await new Promise((res) => setTimeout(res, 150));
    const [lag, at] = (await e.r.redis.hget('wr:main:writerLag', 'http-test'))!.split(':').map(Number);
    expect(lag).toBeGreaterThanOrEqual(0);
    expect(Math.abs(Date.now() - at!)).toBeLessThan(5_000);
    const ttl = await e.r.redis.ttl('wr:main:writerLag');
    expect(ttl).toBeGreaterThan(0);
    expect(ttl).toBeLessThanOrEqual(30);
    await a.app.close();
    a = undefined!;
    expect(await e.repo.ticket(sid, t.cid)).toMatchObject({ status: 'WAITING' });
  });
});
