// Spec 06 §7.7 admin API (served by queue-http under /admin/v1/waiting-room, see admin.service.ts),
// §8.2 flags and the revocation flow, through Fastify inject against real Redis + PG.
import { afterAll, afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { reset } from '../controller/helpers.js';
import { makeApp, randomUUID, startHttpEnv, stopHttpEnv, ticketFor, token, type App, type HttpEnv } from '../http/helpers.js';
import { FlagRecorder } from '../../src/http/flag-recorder.js';

let e: HttpEnv;
let a: App;
beforeAll(async () => { e = await startHttpEnv(); }, 180_000);
afterAll(() => stopHttpEnv(e));
beforeEach(async () => { await reset(e); a = await makeApp(e); });
afterEach(async () => {
  vi.restoreAllMocks();
  await a?.app.close();
});

const STAFF = randomUUID();
const BASE = '/admin/v1/waiting-room/sessions';
const H = { 'x-dev-staff': STAFF };
const MIN = 60_000;

const api = (method: 'GET' | 'POST' | 'PATCH', url: string, payload?: object, headers: Record<string, string> = H) =>
  a.app.inject({ method, url, headers, ...(payload ? { payload } : {}) });
const pgSession = async (id: string) =>
  (await e.pg.pool.query('SELECT * FROM waiting_room_session WHERE id = $1', [id])).rows[0];
const audits = async (action?: string) =>
  (await e.pg.pool.query(`SELECT * FROM audit_log ${action ? 'WHERE action = $1' : ''} ORDER BY created_at`, action ? [action] : [])).rows;

async function create(over: object = {}) {
  const opensAt = new Date(Date.now() + 60 * MIN).toISOString();
  const r = await api('POST', BASE, { opensAt, rate: 70, ...over });
  expect(r.statusCode, r.body).toBe(201);
  return r.json() as { id: string; state: string; epoch: number; prequeueAt: string; opensAt: string };
}
const setState = (id: string, state: string) =>
  e.pg.pool.query(`UPDATE waiting_room_session SET state = $2 WHERE id = $1`, [id, state]);
const action = (id: string, name: string, body: object = {}) => api('POST', `${BASE}/${id}/actions/${name}`, body);

describe('auth', () => {
  it('missing or invalid X-Dev-Staff → 401 on every route', async () => {
    for (const [m, u] of [['GET', BASE], ['POST', BASE], ['GET', `${BASE}/${randomUUID()}/live`]] as const) {
      expect((await api(m, u, m === 'POST' ? {} : undefined, {})).statusCode).toBe(401);
      expect((await api(m, u, m === 'POST' ? {} : undefined, { 'x-dev-staff': 'nope' })).statusCode).toBe(401);
    }
  });
});

describe('gating (M4)', () => {
  it('ADMIN_ENABLED=false, or production without it, does not register the admin routes', async () => {
    await a.app.close();
    a = await makeApp(e, { adminEnabled: false });
    expect((await api('GET', BASE)).statusCode).toBe(404);
    await a.app.close();
    a = await makeApp(e, { nodeEnv: 'production' });
    expect((await api('GET', BASE)).statusCode).toBe(404);
    await a.app.close();
    a = await makeApp(e, { nodeEnv: 'production', adminEnabled: true });
    expect((await api('GET', BASE)).statusCode).toBe(200);
  });
});

describe('sessions', () => {
  it('create: prequeueAt defaults to opensAt − 15 min, epoch = max+1, burst/maxActive NULL, audited', async () => {
    const s = await create();
    expect(s.state).toBe('SCHEDULED');
    expect(new Date(s.opensAt).getTime() - new Date(s.prequeueAt).getTime()).toBe(15 * MIN);
    const row = await pgSession(s.id);
    expect(row).toMatchObject({ burst: null, max_active: null, rate: 70, created_by: STAFF });
    await setState(s.id, 'ENDED');
    const s2 = await create({ burst: 10, maxActive: 99 });
    expect(s2.epoch).toBe(s.epoch + 1);
    expect(await pgSession(s2.id)).toMatchObject({ burst: 10, max_active: 99 });
    const rows = await audits('WR_SESSION_CREATE');
    expect(rows).toHaveLength(2);
    expect(rows[0]).toMatchObject({ actor: STAFF, target: s.id });
  });

  it('create: 409 while a live session exists; 400 when rate is outside 1..2000', async () => {
    await create();
    const r = await api('POST', BASE, { opensAt: new Date(Date.now() + 3_600_000).toISOString() });
    expect(r.statusCode).toBe(409);
    expect(r.json().error.code).toBe('CONFLICT');
    for (const rate of [0, 2001, 1.5]) {
      await reset(e);
      expect((await api('POST', BASE, { opensAt: new Date(Date.now() + 3_600_000).toISOString(), rate })).statusCode).toBe(400);
    }
  });

  it('list and get', async () => {
    const s = await create();
    const l = await api('GET', BASE);
    expect(l.statusCode).toBe(200);
    expect(l.json().sessions.map((x: { id: string }) => x.id)).toEqual([s.id]);
    expect((await api('GET', `${BASE}/${s.id}`)).json().id).toBe(s.id);
    expect((await api('GET', `${BASE}/${randomUUID()}`)).statusCode).toBe(404);
  });

  it('Review#3: editing opensAt/prequeueAt after PREQUEUE → 409', async () => {
    const s = await create();
    const later = new Date(Date.now() + 120 * MIN).toISOString();
    expect((await api('PATCH', `${BASE}/${s.id}`, { opensAt: later })).statusCode).toBe(200);
    await setState(s.id, 'PREQUEUE');
    let r = await api('PATCH', `${BASE}/${s.id}`, { opensAt: later });
    expect(r.statusCode).toBe(409);
    r = await api('PATCH', `${BASE}/${s.id}`, { prequeueAt: later });
    expect(r.statusCode).toBe(409);
    // other fields are still editable
    expect((await api('PATCH', `${BASE}/${s.id}`, { messageVi: 'Sắp mở' })).statusCode).toBe(200);
  });

  it('rate change > ±50% requires confirm=true', async () => {
    const s = await create({ rate: 100 });
    let r = await api('PATCH', `${BASE}/${s.id}`, { rate: 151 });
    expect(r.statusCode).toBe(409);
    expect(r.json().error.details).toMatchObject({ requiresConfirm: true });
    r = await api('PATCH', `${BASE}/${s.id}`, { rate: 49 });
    expect(r.statusCode).toBe(409);
    expect((await api('PATCH', `${BASE}/${s.id}`, { rate: 150 })).statusCode).toBe(200);
    expect((await api('PATCH', `${BASE}/${s.id}`, { rate: 300, confirm: true })).statusCode).toBe(200);
    expect((await pgSession(s.id)).rate).toBe(300);
  });

  it('patch: allowed fields only, bumps updated_at, burst/maxActive stay derived (NULL)', async () => {
    const s = await create();
    const before = (await pgSession(s.id)).updated_at.getTime();
    await new Promise((r) => setTimeout(r, 5));
    const r = await api('PATCH', `${BASE}/${s.id}`, {
      rate: 80, holdRate: 120, holdBudget: 4, autoBrake: false, turnstileMode: 'strict',
      messageVi: 'vi', messageEn: 'en', closesAt: new Date(Date.now() + 300 * MIN).toISOString(),
    });
    expect(r.statusCode, r.body).toBe(200);
    const row = await pgSession(s.id);
    expect(row).toMatchObject({
      rate: 80, hold_rate: 120, hold_budget: 4, auto_brake: false, turnstile_mode: 'strict',
      message_vi: 'vi', message_en: 'en', burst: null, max_active: null,
    });
    expect(row.updated_at.getTime()).toBeGreaterThan(before);
    expect((await api('PATCH', `${BASE}/${s.id}`, { state: 'ACTIVE' })).statusCode).toBe(400);
    expect((await api('PATCH', `${BASE}/${s.id}`, { epoch: 9 })).statusCode).toBe(400);
    expect((await audits('WR_SESSION_PATCH'))).toHaveLength(1);
  });
});

describe('actions', () => {
  it('state actions write PG only (CAS on the from-state) and are audited', async () => {
    const s = await create();
    const cfgBefore = await e.r.redis.hgetall(e.h.k.cfg);
    expect((await action(s.id, 'pause')).statusCode).toBe(409); // SCHEDULED cannot pause
    let r = await action(s.id, 'open-prequeue');
    expect(r.statusCode, r.body).toBe(200);
    expect(r.json().state).toBe('PREQUEUE');
    r = await action(s.id, 'open');
    expect(r.json().state).toBe('OPENING');
    await setState(s.id, 'ACTIVE');
    expect((await action(s.id, 'pause')).json().state).toBe('PAUSED');
    expect((await action(s.id, 'resume')).json().state).toBe('ACTIVE');
    r = await action(s.id, 'hard-pause');
    expect(r.json()).toMatchObject({ state: 'PAUSED', hardPause: true });
    r = await action(s.id, 'resume');
    expect(r.json()).toMatchObject({ state: 'ACTIVE', hardPause: false });
    expect((await pgSession(s.id)).hard_pause_cleared_at).toBeInstanceOf(Date);
    expect((await action(s.id, 'drain')).json().state).toBe('DRAINING');
    expect((await action(s.id, 'bogus')).statusCode).toBe(400);
    // Redis untouched: the controller applies PG on its next tick
    expect(await e.r.redis.hgetall(e.h.k.cfg)).toEqual(cfgBefore);
    const acts = (await audits()).map((x) => x.action);
    expect(acts).toEqual([
      'WR_SESSION_CREATE', 'WR_OPEN_PREQUEUE', 'WR_OPEN', 'WR_PAUSE', 'WR_RESUME', 'WR_HARD_PAUSE', 'WR_RESUME', 'WR_DRAIN',
    ]);
    expect((await audits()).every((x) => x.actor === STAFF)).toBe(true);
  });

  it('M3: resume reports writerLagMs and refuses (409 CAUSE_PERSISTS) while it is still > 30 s, unless force', async () => {
    const s = await create();
    await setState(s.id, 'ACTIVE');
    await action(s.id, 'hard-pause');
    await e.r.redis.hset(e.h.k.writerLag, 'h1', `45000:${Date.now()}`);
    let r = await action(s.id, 'resume');
    expect(r.statusCode).toBe(409);
    expect(r.json().error.details).toMatchObject({ reason: 'CAUSE_PERSISTS', writerLagMs: 45000 });
    expect((await pgSession(s.id)).hard_pause).toBe(true);
    r = await action(s.id, 'resume', { force: true });
    expect(r.statusCode).toBe(200);
    expect(r.json()).toMatchObject({ state: 'ACTIVE', hardPause: false, writerLagMs: 45000 });
    // M2: the resume stamp is Redis TIME (the clock autoHardPausedAt uses)
    const cleared = (await pgSession(s.id)).hard_pause_cleared_at.getTime();
    const [sec, us] = await e.r.redis.time();
    expect(Math.abs(Number(sec) * 1000 + Math.floor(Number(us) / 1000) - cleared)).toBeLessThan(2_000);
    await e.r.redis.del(e.h.k.writerLag);
    await action(s.id, 'hard-pause');
    r = await action(s.id, 'resume');
    expect(r.statusCode).toBe(200);
    expect(r.json().writerLagMs).toBe(0);
  });

  it('open-prequeue / open pull prequeueAt / opensAt forward to now', async () => {
    // the stamps are Redis TIME (AdminService.redisNow): compare on that clock, not this host's
    const redisNow = async () => {
      const [sec, us] = await e.r.redis.time();
      return Number(sec) * 1000 + Math.floor(Number(us) / 1000);
    };
    const s = await create();
    const t0 = await redisNow();
    await action(s.id, 'open-prequeue');
    expect((await pgSession(s.id)).prequeue_at.getTime()).toBeLessThanOrEqual(await redisNow());
    await action(s.id, 'open');
    const row = await pgSession(s.id);
    expect(row.opens_at.getTime()).toBeGreaterThanOrEqual(t0);
    expect(row.opens_at.getTime()).toBeLessThanOrEqual(await redisNow());
  });

  it('end with queued users requires force and reason', async () => {
    const s = await create();
    await setState(s.id, 'ACTIVE');
    await e.h.setCfg({ sessionId: s.id, state: 'ACTIVE' });
    await e.h.setIssued(10);
    await e.h.setServing(4);
    let r = await action(s.id, 'end');
    expect(r.statusCode).toBe(409);
    expect(r.json().error.details).toMatchObject({ waiting: 6, requiresForce: true });
    expect((await action(s.id, 'end', { force: true })).statusCode).toBe(409); // reason required
    r = await action(s.id, 'end', { force: true, reason: 'sold out' });
    expect(r.statusCode).toBe(200);
    expect(r.json().state).toBe('ENDED');
    const [row] = await audits('WR_END');
    expect(row.details).toMatchObject({ force: true, reason: 'sold out', waiting: 6, pre: 0 });
  });

  it('end with a non-empty pre-queue also requires force; an empty queue ends directly', async () => {
    const s = await create();
    await setState(s.id, 'PREQUEUE');
    await e.h.setCfg({ sessionId: s.id, state: 'PREQUEUE' });
    await e.r.redis.sadd(e.h.k.pre, 'c1');
    expect((await action(s.id, 'end')).statusCode).toBe(409);
    await e.r.redis.del(e.h.k.pre);
    expect((await action(s.id, 'end')).statusCode).toBe(200);
  });
});

describe('revoke (§7.7)', () => {
  async function liveAdmitted(sid: string) {
    const t = await token(e);
    const jti = randomUUID();
    const exp = Date.now() + 600_000;
    await e.repo.insertAdmission({
      jti, sessionId: sid, customerId: t.cid, seq: 3, kid: 'wra-1', token: 'jwt', redeemedAt: new Date(),
      expiresAt: new Date(exp), holdsUsed: 0, releasedAt: null, revokedAt: null,
    });
    await e.h.putEntry(t.cid, { seq: 3, status: 'ADMITTED', jti, admExp: exp, admJwt: 'jwt' });
    await e.r.redis.zadd(e.h.k.active, exp, jti);
    return { ...t, jti };
  }

  it('revoke: writes PG synchronously, sets rvc/rv, entry REVOKED, ZREM active; guard rejects token', async () => {
    const s = await create();
    await setState(s.id, 'ACTIVE');
    await e.h.setCfg({ sessionId: s.id, state: 'ACTIVE' });
    const x = await liveAdmitted(s.id);
    await e.pg.pool.query(
      `INSERT INTO waiting_room_flag (id, session_id, customer_id, rule, score, details) VALUES ($1,$2,$3,'DEVICE_FANOUT',50,'{}')`,
      [randomUUID(), s.id, x.cid]);

    const r = await api('POST', `${BASE}/${s.id}/revoke`, { customerIds: [x.cid], reason: 'bot ring' });
    expect(r.statusCode, r.body).toBe(200);
    expect(r.json()).toMatchObject({ revoked: 1 });

    const rev = (await e.pg.pool.query('SELECT * FROM waiting_room_revocation WHERE session_id = $1', [s.id])).rows;
    expect(rev).toMatchObject([{ customer_id: x.cid, reason: 'bot ring', by_staff: STAFF }]);
    const adm = (await e.pg.pool.query('SELECT revoked_at FROM waiting_room_admission WHERE jti = $1', [x.jti])).rows[0];
    expect(adm.revoked_at).toBeInstanceOf(Date);
    const flag = (await e.pg.pool.query('SELECT status FROM waiting_room_flag WHERE customer_id = $1', [x.cid])).rows[0];
    expect(flag.status).toBe('REVOKED');

    const rvcTtl = await e.r.redis.pttl(e.h.k.rvCid(x.cid));
    expect(rvcTtl).toBeGreaterThan(86_000_000);
    expect(rvcTtl).toBeLessThanOrEqual(86_400_000);
    const rvTtl = await e.r.redis.pttl(e.h.k.rvJti(x.jti));
    expect(rvTtl).toBeGreaterThan(590_000);
    expect(rvTtl).toBeLessThanOrEqual(600_000);
    expect((await e.r.store.getEntry(x.cid))?.status).toBe('REVOKED');
    expect(await e.r.redis.zscore(e.h.k.active, x.jti)).toBeNull();
    const [aud] = await audits('WR_REVOKE');
    expect(aud).toMatchObject({ actor: STAFF, target: s.id });
    expect(aud.details).toMatchObject({ customerIds: [x.cid], reason: 'bot ring' });

    // the guard (spec §7.9 step 4) checks rv:{jti} / rvc:{sub}: both are set
    expect(await e.r.redis.exists(e.h.k.rvJti(x.jti), e.h.k.rvCid(x.cid))).toBe(2);
  });

  it('a revoked customer gets 403 WR_REVOKED on join, redeem and me', async () => {
    const s = await create();
    await setState(s.id, 'ACTIVE');
    await e.h.setCfg({ sessionId: s.id, state: 'ACTIVE', epoch: s.epoch });
    const x = await liveAdmitted(s.id);
    // a customer who never joined (no entry) is revoked too
    const y = await token(e);
    expect((await api('POST', `${BASE}/${s.id}/revoke`, { customerIds: [x.cid, y.cid], reason: 'r' })).statusCode).toBe(200);
    for (const who of [x, y]) {
      const ticket = ticketFor(e, who.cid, 3, { ep: s.epoch });
      const j = await a.app.inject({ method: 'POST', url: '/wr/v1/join', headers: { authorization: who.auth }, payload: { turnstileToken: 'pass', existingTicket: ticket } });
      expect(j.statusCode).toBe(403);
      expect(j.json().error.code).toBe('WR_REVOKED');
      const rd = await a.app.inject({ method: 'POST', url: '/wr/v1/redeem', headers: { authorization: who.auth }, payload: { ticket } });
      expect(rd.statusCode).toBe(403);
      expect(rd.json().error.code).toBe('WR_REVOKED');
      const me = await a.app.inject({ method: 'GET', url: '/wr/v1/me', headers: { authorization: who.auth, 'x-queue-ticket': ticket } });
      expect(me.statusCode).toBe(403);
      expect(me.json().error.code).toBe('WR_REVOKED');
    }
  });

  it('revoke validates the body and the session', async () => {
    const s = await create();
    expect((await api('POST', `${BASE}/${s.id}/revoke`, { customerIds: [], reason: 'x' })).statusCode).toBe(400);
    expect((await api('POST', `${BASE}/${s.id}/revoke`, { customerIds: ['nope'], reason: 'x' })).statusCode).toBe(400);
    expect((await api('POST', `${BASE}/${s.id}/revoke`, { customerIds: [randomUUID()] })).statusCode).toBe(400);
    expect((await api('POST', `${BASE}/${randomUUID()}/revoke`, { customerIds: [randomUUID()], reason: 'x' })).statusCode).toBe(404);
  });
});

describe('flags (§8.2)', () => {
  it('flags: DEVICE_FANOUT fires at 4th account on same device_hash; no auto-revoke', async () => {
    const s = await create();
    await setState(s.id, 'ACTIVE');
    await e.h.setCfg({ sessionId: s.id, state: 'ACTIVE', epoch: s.epoch });
    const cids: string[] = [];
    for (let i = 0; i < 4; i++) {
      const t = await token(e);
      cids.push(t.cid);
      const r = await a.app.inject({
        method: 'POST', url: '/wr/v1/join', headers: { authorization: t.auth, 'x-device-hash': 'dev-1' }, payload: { turnstileToken: 'pass' },
      });
      expect(r.statusCode).toBe(200);
    }
    const rec = a.app.get(FlagRecorder);
    await rec.settle();
    await rec.flush();
    const r = await api('GET', `${BASE}/${s.id}/flags`);
    expect(r.statusCode).toBe(200);
    const flags = r.json().flags as { customerId: string; rule: string; score: number; status: string; id: string }[];
    expect(flags).toHaveLength(1);
    expect(flags[0]).toMatchObject({ customerId: cids[3], rule: 'DEVICE_FANOUT', score: 50, status: 'OPEN' });
    // never auto-revoked
    expect(await e.r.redis.exists(e.h.k.rvCid(cids[3]!))).toBe(0);
    expect((await e.r.store.getEntry(cids[3]!))?.status).toBe('WAITING');
    expect((await e.pg.pool.query('SELECT count(*)::int n FROM waiting_room_revocation')).rows[0].n).toBe(0);

    // filter + dismiss (audited)
    expect((await api('GET', `${BASE}/${s.id}/flags?rule=IP_FANOUT`)).json().flags).toHaveLength(0);
    const d = await api('POST', `${BASE}/${s.id}/flags/${flags[0]!.id}/dismiss`);
    expect(d.statusCode).toBe(204);
    expect((await api('GET', `${BASE}/${s.id}/flags`)).json().flags[0].status).toBe('DISMISSED');
    expect(await audits('WR_FLAG_DISMISS')).toHaveLength(1);
    expect((await api('POST', `${BASE}/${s.id}/flags/${randomUUID()}/dismiss`)).statusCode).toBe(404);
  });

  it('flag evaluation never blocks join: a Redis index failure still answers 200', async () => {
    const s = await create();
    await setState(s.id, 'ACTIVE');
    await e.h.setCfg({ sessionId: s.id, state: 'ACTIVE', epoch: s.epoch });
    const rec = a.app.get(FlagRecorder);
    vi.spyOn(rec, 'onJoin').mockImplementation(() => { throw new Error('boom'); });
    const t = await token(e);
    const r = await a.app.inject({ method: 'POST', url: '/wr/v1/join', headers: { authorization: t.auth }, payload: { turnstileToken: 'pass' } });
    expect(r.statusCode).toBe(200);
  });

  it('NEW_ACCOUNT_BURST uses the account_created_at claim from the access token', async () => {
    const s = await create();
    await e.pg.pool.query(`UPDATE waiting_room_session SET state = 'PREQUEUE', prequeue_at = now() - interval '30 seconds' WHERE id = $1`, [s.id]);
    await e.h.setCfg({ sessionId: s.id, state: 'PREQUEUE', epoch: s.epoch, prequeueAt: Date.now() - 30_000 });
    const rec = a.app.get(FlagRecorder);
    let last = '';
    for (let i = 0; i < 22; i++) {
      const t = await token(e, { accountCreatedAt: Math.floor(Date.now() / 1000) - 3600 });
      last = t.cid;
      // same /24 via the trusted proxy hop
      const r = await a.app.inject({
        method: 'POST', url: '/wr/v1/join', remoteAddress: `203.0.113.${i + 1}`,
        headers: { authorization: t.auth }, payload: { turnstileToken: 'pass' },
      });
      expect(r.statusCode).toBe(200);
      await rec.settle();
    }
    await rec.flush();
    const flags = (await api('GET', `${BASE}/${s.id}/flags?rule=NEW_ACCOUNT_BURST`)).json().flags;
    expect(flags.map((f: { customerId: string }) => f.customerId)).toEqual([last]);
  });
});

describe('live and report', () => {
  it('live: §10.1 metrics from Redis', async () => {
    const s = await create({ rate: 100 });
    await setState(s.id, 'ACTIVE');
    await e.h.setCfg({ sessionId: s.id, state: 'ACTIVE', rate: 100, brakeFactor: 0.5, maxActive: 30_000, gen: 3 }, 60_000);
    await e.h.setIssued(500);
    await e.h.setServing(200);
    await e.r.redis.sadd(e.h.k.pre, 'p1', 'p2');
    await e.r.redis.zadd(e.h.k.active, Date.now() + 60_000, 'j1', Date.now() + 60_000, 'j2');
    const sec = Math.floor(Date.now() / 1000);
    await e.r.redis.hset(e.h.k.stats(sec - 1), 'joins', 30, 'called', 50, 'redeems', 20, 'statusOrigin', 40,
      'holds', 70, 'hold429', 10, 'hold503', 25); // valve 2 counters written by packages/admission-guard
    await e.r.redis.hset(e.h.k.writerLag, 'h1', `1200:${Date.now()}`, 'h2', `800:${Date.now()}`, 'gone', `99999:${Date.now() - 60_000}`);
    const r = await api('GET', `${BASE}/${s.id}/live`);
    expect(r.statusCode, r.body).toBe(200);
    const m = r.json();
    expect(m).toMatchObject({
      live: true, state: 'ACTIVE', gen: 3, issued: 500, serving: 200, waiting: 300, preCount: 2,
      activeAdmissions: 2, maxActive: 30_000, brakeFactor: 0.5, effectiveRate: 50, ceilingHeadroom: 59_500,
      writerLagMs: 1200, hardPause: false, flagsOpen: 0,
    });
    expect(m.joinsPerSec).toBeCloseTo(3);
    expect(m.calledPerSec).toBeCloseTo(5);
    expect(m.redeemsPerSec).toBeCloseTo(2);
    expect(m.statusOriginRps).toBeCloseTo(4);
    expect(m.holdsPerSec).toBeCloseTo(7);
    expect(m.holdBudget429PerSec).toBeCloseTo(1);
    expect(m.holdGlobal503PerSec).toBeCloseTo(2.5);
    expect(typeof m.redeemRatio).toBe('number');
    expect(typeof m.backlog).toBe('number');
    expect(m.etaLastSeconds).toBe(6);
  });

  it('live for a session that is not in Redis answers from PG with live=false', async () => {
    const s = await create();
    const r = await api('GET', `${BASE}/${s.id}/live`);
    expect(r.statusCode).toBe(200);
    expect(r.json()).toMatchObject({ live: false, state: 'SCHEDULED' });
  });

  it('S4: live reads Redis first; a PG pool timeout blanks pgState, and with no Redis cfg answers 503 (not 500)', async () => {
    const s = await create({ rate: 100 });
    await e.h.setCfg({ sessionId: s.id, state: 'ACTIVE', rate: 100 }, 60_000);
    const pgDown = () => vi.spyOn(e.repo.pool, 'query').mockRejectedValue(new Error('timeout exceeded when trying to connect'));
    pgDown();
    const r = await api('GET', `${BASE}/${s.id}/live`);
    expect(r.statusCode, r.body).toBe(200);
    expect(r.json()).toMatchObject({ live: true, state: 'ACTIVE', pgState: null, flagsOpen: null });
    vi.restoreAllMocks();
    await e.r.redis.del(e.h.k.cfg);
    pgDown();
    const r2 = await api('GET', `${BASE}/${s.id}/live`);
    expect(r2.statusCode, r2.body).toBe(503);
    expect(r2.headers['retry-after']).toBeDefined();
  });

  it('report: §11.3 from PG', async () => {
    const s = await create();
    const sid = s.id;
    const opens = new Date((await pgSession(sid)).opens_at);
    const at = (ms: number) => new Date(opens.getTime() + ms);
    const t = (cid: string, joinedMs: number) => ({
      customerId: cid, seq: 1, status: 'WAITING' as const, firstTryAtClock: null, joinedAt: at(joinedMs), updatedAt: at(joinedMs), clientIp: null, deviceHash: null,
    });
    const cids = Array.from({ length: 4 }, () => randomUUID());
    await e.repo.upsertTicketsSync(sid, [t(cids[0]!, -60_000), t(cids[1]!, -30_000), t(cids[2]!, 10_000), t(cids[3]!, 20_000)]);
    const adm = async (cid: string, redeemMs: number, released: boolean) => e.repo.insertAdmission({
      jti: randomUUID(), sessionId: sid, customerId: cid, seq: 1, kid: 'k', token: 't', redeemedAt: at(redeemMs),
      expiresAt: at(redeemMs + 900_000), holdsUsed: 0, releasedAt: released ? at(redeemMs + 1000) : null, revokedAt: null,
    });
    await adm(cids[0]!, 40_000, true);   // waited 100 s
    await adm(cids[1]!, 70_000, false);  // waited 100 s
    await adm(cids[2]!, 310_000, true);  // waited 300 s
    await e.repo.appendServingLog({ sessionId: sid, activeClockMs: 1000, serving: 2, issued: 4 });
    await e.repo.appendServingLog({ sessionId: sid, activeClockMs: 2000, serving: 4, issued: 4 });
    await e.pg.pool.query(
      `INSERT INTO waiting_room_flag (id, session_id, customer_id, rule, score, details, status) VALUES
       ($1,$3,$4,'IP_FANOUT',30,'{}','OPEN'), ($2,$3,$5,'DEVICE_FANOUT',50,'{}','REVOKED')`,
      [randomUUID(), randomUUID(), sid, cids[0], cids[1]]);
    await e.repo.audit(randomUUID(), 'WR_OPENING', sid, { seed: 'abcd', size: 2 });
    await e.repo.audit(randomUUID(), 'WR_BRAKE', sid, { from: 1, to: 0.5 });
    await e.repo.audit(randomUUID(), 'WR_PAUSE', sid, {});
    await e.repo.audit(randomUUID(), 'WR_RECOVERY', sid, {});

    const r = await api('GET', `${BASE}/${sid}/report`);
    expect(r.statusCode, r.body).toBe(200);
    const rep = r.json();
    expect(rep).toMatchObject({
      sessionId: sid, joins: { total: 4, pre: 2, post: 2 }, called: 4, redeems: 3, redeemRatio: 0.75,
      orders: 2, flags: { total: 2, open: 1, revoked: 1, dismissed: 0 }, shuffleSeed: 'abcd',
    });
    expect(rep.waitSeconds.p50).toBeCloseTo(100);
    expect(rep.waitSeconds.p99).toBeGreaterThan(290);
    expect(rep.events.map((x: { action: string }) => x.action)).toEqual(['WR_OPENING', 'WR_BRAKE', 'WR_PAUSE', 'WR_RECOVERY']);
  });
});
