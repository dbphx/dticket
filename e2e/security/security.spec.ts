// Security / abuse suite (e2e/security/README.md): real buyers must get through, tools and attackers must be
// stopped. Runs against `pnpm full:up`; `pnpm e2e:security`. Every case ends the live session it opened and
// restores whatever config it changed; no case needs FLUSHALL (Redis keys are cleared by pattern).
import { spawnSync } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import { existsSync, readFileSync } from 'node:fs';
import { join as pathJoin } from 'node:path';
import { expect, test, type Page } from '@playwright/test';
import { ADMIN_URL, REPO_ROOT, liveStats, patchSession, waitForEdgeState } from '../../apps/waiting-page/e2e/helpers.js';
import { restoreStack } from '../chaos/harness.js';
import {
  EDGE_URL, IDENTITY_URL, QUEUE_URL, REAL_QH_URL, SITE_ORIGIN, STAFF, action, admin, admit, admitted, clearDestinationLimits,
  clearOtpIpLimit, devKeys, devToken, endLiveSessions, entryField, errCode, expectErr, flags, flipSig, freshEmail, freshPhone, hs256,
  http500s, image, inNetwork, jwtParts, join, joined, lastCode, logout, me, openSession, order, otpLogin, otpRequest, otpVerify, psql,
  redeem, redisCli, redisDelPattern, refresh, req, runImage, seen, setRefreshCookie, signAccess, signAdmission, signTicket, sleep,
  qParam, startRealModeQueue, stopRealModeQueue, tamper, ticketPayload, unsigned, wrongCode, wrQ, type Buyer, type Res,
} from './sec.js';

let caseStart = 0;

test.beforeAll(async () => {
  await endLiveSessions();
  await clearOtpIpLimit();
});

test.beforeEach(async () => {
  seen.length = 0;
  caseStart = Date.now();
});

test.afterEach(async () => {
  try {
    // invariant of every case: nothing the suite sent was answered with a 5xx other than 503
    expect(http500s(caseStart), 'unexpected 5xx answers').toEqual([]);
  } finally {
    await endLiveSessions().catch(() => {});
    await clearOtpIpLimit().catch(() => {});
  }
});

test.afterAll(async () => {
  await stopRealModeQueue();
  await restoreStack(); // every service up and answering, sessions ended
});

const sid = (s: { id: string }) => s.id;

// ---------------------------------------------------------------- SEC-01 … SEC-07: tickets, admissions, valve 2

test('SEC-01 forged queue ticket (altered seq / HMAC / kid) on /redeem, /join, /me: refused, never admitted', async () => {
  const s = await openSession({ rate: 1 });
  const a = await joined();
  const p = ticketPayload(a.ticket);
  const sig = a.ticket.split('.')[1]!;
  const forged: [string, unknown][] = [
    ['HMAC byte flipped', flipSig(a.ticket)],
    ['seq altered, original HMAC', `${Buffer.from(JSON.stringify({ ...p, seq: p.seq + 1_000 })).toString('base64url')}.${sig}`],
    ['cid altered, original HMAC', `${Buffer.from(JSON.stringify({ ...p, cid: randomUUID() })).toString('base64url')}.${sig}`],
    ['unknown kid', `${Buffer.from(JSON.stringify({ ...p, kid: 'wrt-evil' })).toString('base64url')}.${sig}`],
    ['no signature', `${a.ticket.split('.')[0]}.`],
    ['three parts', `${a.ticket}.x`],
    ['empty', ''],
    ['garbage', 'not-a-ticket'],
    ['oversized (5 KB)', 'A'.repeat(5_000)],
    ['number', 12345],
    ['object', { seq: 1 }],
    ['null', null],
  ];
  for (const [what, t] of forged) expectErr(await redeem(a.token, t), 400, 'WR_TICKET_INVALID', what);

  // a key holder's ticket with a seq the server never gave: the server's record wins (STALE + the right ticket)
  const keyed = await signTicket({ ...p, seq: 999_999 });
  const st = await redeem(a.token, keyed);
  expectErr(st, 409, 'WR_TICKET_STALE', 'validly signed, wrong seq');
  expect(ticketPayload(st.body.error.details.ticket).seq).toBe(a.seq);
  expect(st.text).not.toContain('admission');

  // /me ignores a forged ticket for a customer that has an entry, and never restores one for a customer that has none
  const m = await me(a.token, { 'x-queue-ticket': forged[1]![1] as string, cookie: `dt_wrt=${forged[1]![1]}` });
  expect(m.status).toBe(200);
  expect(m.body.seq).toBe(a.seq);
  const c = await devToken();
  expectErr(await me(c.token, { 'x-queue-ticket': flipSig(await signTicket({ ...p, cid: c.cid })) }), 404, 'WR_TICKET_EXPIRED', 'forged ticket, no entry');
  expectErr(await me(c.token, { 'x-queue-ticket': await signTicket({ ...p, cid: c.cid }) }), 404, 'WR_TICKET_EXPIRED', 'key-holder ticket, no PG row');
  // a forged existingTicket does not waive Turnstile
  expectErr(await join(c.token, { existingTicket: forged[1]![1] }), 403, 'BOT_CHECK_FAILED', 'forged existingTicket, no turnstile');

  const before = await psql(`SELECT count(*) FROM waitingroom.waiting_room_admission WHERE session_id = '${sid(s)}'`, 'waitingroom');
  expect(before[0]![0]).toBe('0');
  expect(await entryField(a.cid, 'seq')).toBe(String(a.seq));
  expect(await entryField(a.cid, 'status')).toBe('WAITING');

  // the real buyer with the real ticket gets through
  await admit(a);
  const after = await psql(`SELECT customer_id FROM waitingroom.waiting_room_admission WHERE session_id = '${sid(s)}'`, 'waitingroom');
  expect(after.map((r) => r[0])).toEqual([a.cid]);
});

test("SEC-02 customer B uses customer A's ticket: refused on /redeem, /join, /me; A keeps its place", async () => {
  await openSession({ rate: 1 });
  const a = await joined();
  const b = await devToken();
  expectErr(await redeem(b.token, a.ticket), 400, 'WR_TICKET_INVALID', "B redeems A's ticket");
  expectErr(await join(b.token, { existingTicket: a.ticket }), 403, 'BOT_CHECK_FAILED', "B joins with A's ticket, no turnstile");
  expectErr(await me(b.token, { 'x-queue-ticket': a.ticket }), 404, 'WR_TICKET_EXPIRED', "B /me with A's ticket header");
  expectErr(await me(b.token, { cookie: `dt_wrt=${a.ticket}` }), 404, 'WR_TICKET_EXPIRED', "B /me with A's ticket cookie");
  expect((await req('DELETE', `${EDGE_URL}/wr/v1/me${qParam()}`, { bearer: b.token, headers: { cookie: `dt_wrt=${a.ticket}` } })).status).toBe(204);

  await admit(a);
  // still refused once A is admitted: B never sees A's admission
  const r = await redeem(b.token, a.ticket);
  expectErr(r, 400, 'WR_TICKET_INVALID', "B redeems A's ticket after A was admitted");
  expect(r.text).not.toContain(a.admission!);
  const bj = await join(b.token);
  expect(bj.status).toBe(200);
  expect(bj.body.seq).not.toBe(a.seq);
  const am = await me(a.token);
  expect([am.body.status, am.body.seq, am.body.admission]).toEqual(['ADMITTED', a.seq, a.admission]);
});

test('SEC-03 forged admission (bad signature, wrong key, wrong aud/iss/alg, expired) → ADMISSION_INVALID/EXPIRED, never an order', async () => {
  await openSession();
  const a = await admitted();
  const { payload } = jwtParts(a.admission);
  const now = Math.floor(Date.now() / 1000);
  const jwksX = ((await req('GET', `${QUEUE_URL}/wr/v1/.well-known/jwks.json`)).body.keys as { kid: string; x: string }[])
    .find((k) => k.kid === jwtParts(a.admission).header.kid)!.x;
  const cases: [string, string, string][] = [
    ['signature byte flipped', flipSig(a.admission), 'ADMISSION_INVALID'],
    ['seq altered, original signature', tamper(a.admission, { seq: payload.seq + 1_000 }), 'ADMISSION_INVALID'],
    ['sub altered, original signature', tamper(a.admission, { sub: randomUUID() }), 'ADMISSION_INVALID'],
    ['exp extended, original signature', tamper(a.admission, { exp: now + 86_400 }), 'ADMISSION_INVALID'],
    ['own key, real kid', await signAdmission(payload, { key: 'random' }), 'ADMISSION_INVALID'],
    ['own key, unknown kid', await signAdmission(payload, { key: 'random', kid: 'wra-evil' }), 'ADMISSION_INVALID'],
    ['real key, aud dticket-web', await signAdmission({ ...payload, aud: 'web' }), 'ADMISSION_INVALID'],
    ['real key, iss dticket-identity', await signAdmission({ ...payload, iss: 'dticket-identity' }), 'ADMISSION_INVALID'],
    ['real key, no aud', await signAdmission({ ...payload, aud: undefined }), 'ADMISSION_INVALID'],
    ['real key, no exp', await signAdmission({ ...payload, exp: undefined }), 'ADMISSION_INVALID'],
    ['real key, nbf in 2 min', await signAdmission({ ...payload, nbf: now + 120 }), 'ADMISSION_INVALID'],
    ['real key, jti the entry does not hold', await signAdmission({ ...payload, jti: randomUUID() }), 'ADMISSION_INVALID'],
    ['alg none', unsigned({ alg: 'none', typ: 'JWT' }, payload), 'ADMISSION_INVALID'],
    ['alg HS256 keyed with the JWKS x', hs256(payload, Buffer.from(jwksX, 'base64url'), jwtParts(a.admission).header.kid), 'ADMISSION_INVALID'],
    ['garbage', 'abc.def.ghi', 'ADMISSION_INVALID'],
    ['oversized (6 KB)', `${a.admission}${'A'.repeat(6_000)}`, 'ADMISSION_INVALID'],
    ['real key, expired 60 s ago', await signAdmission({ ...payload, iat: now - 1000, nbf: now - 1000, exp: now - 60 }), 'ADMISSION_EXPIRED'],
  ];
  // 19 order POSTs from one customer: past the per-customer limit (07 §8.1, 10/min, checked before the guard),
  // which is not what this case is about; clear its bucket before each one (as SEC-06 does)
  for (const [what, tok, code] of cases) {
    await redisDelPattern(`rl:order.create:${a.cid}`);
    expectErr(await order(a.token, tok), 403, code, what);
  }
  await redisDelPattern(`rl:order.create:${a.cid}`);
  const none = await order(a.token, null);
  expectErr(none, 403, 'ADMISSION_REQUIRED', 'no admission');
  expect(String(none.body.error.details.queueUrl)).toMatch(/^\/waiting\?return=/);

  expect(await entryField(a.cid, 'holdsUsed')).toBe('0'); // no forged attempt burned budget
  await redisDelPattern(`rl:order.create:${a.cid}`);
  expect((await order(a.token, a.admission)).status).toBe(201); // the real admission works
  expect(await entryField(a.cid, 'holdsUsed')).toBe('1');
});

test("SEC-04 customer B uses customer A's admission on POST /v1/me/orders → ADMISSION_INVALID; A's budget untouched", async () => {
  await openSession();
  const [a, b] = await Promise.all([admitted(), admitted()]);
  expectErr(await order(b.token, a.admission), 403, 'ADMISSION_INVALID', "B + A's admission header");
  expectErr(await order(b.token, null, { cookie: `dt_wr=${a.admission}` }), 403, 'ADMISSION_INVALID', "B + A's admission cookie");
  const noBudget = await devToken();
  expectErr(await order(noBudget.token, a.admission), 403, 'ADMISSION_INVALID', "a third customer + A's admission");
  expect(await entryField(a.cid, 'holdsUsed')).toBe('0');
  expect((await order(b.token, b.admission)).status).toBe(201);
  expect((await order(a.token, a.admission)).status).toBe(201);
});

test('SEC-05 admission and ticket from an ended session (old epoch) → refused in the next session', async () => {
  const s1 = await openSession();
  const a = await admitted();
  expect(jwtParts(a.admission).payload.ep).toBe(s1.epoch);
  await action(s1.id, 'end', { force: true, reason: 'SEC-05' });
  // by design (§4.2): with no live session checkout is not gated, admission or not
  await expect.poll(async () => (await order(a.token, null)).status, { timeout: 10_000, intervals: [300] }).toBe(201);

  const s2 = await openSession();
  expect(s2.epoch).toBeGreaterThan(s1.epoch);
  expectErr(await order(a.token, a.admission), 403, 'ADMISSION_INVALID', 'old-epoch admission');
  const { payload } = jwtParts(a.admission);
  const now = Math.floor(Date.now() / 1000);
  expectErr(await order(a.token, await signAdmission({ ...payload, ep: s2.epoch - 1, iat: now, nbf: now, exp: now + 600 })), 403,
    'ADMISSION_INVALID', 'real key, fresh, previous epoch');
  expectErr(await redeem(a.token, a.ticket), 400, 'WR_TICKET_INVALID', 'old-epoch ticket');
  expectErr(await join(a.token, { existingTicket: a.ticket }), 403, 'BOT_CHECK_FAILED', 'old-epoch existingTicket, no turnstile');
  // the same buyer queues again normally in the new session and buys
  const again = await admit(await joined({ customerId: a.cid }));
  expect(jwtParts(again.admission).payload.ep).toBe(s2.epoch);
  expect((await order(again.token, again.admission)).status).toBe(201);
});

test('SEC-06 admin revokes a customer: admission refused at the guard within the 1 s cache window, ticket refused', async () => {
  const s = await openSession();
  const [a, b] = await Promise.all([admitted(), admitted()]);
  expect((await order(a.token, a.admission)).status).toBe(201);
  await sleep(3_200); // past the 3 s hold spacing: A could order again now
  const tr = Date.now();
  const rv = await admin('POST', `/${s.id}/revoke`, { customerIds: [a.cid], reason: 'SEC-06 abuse' });
  expect(rv.status).toBe(200);
  const tRevoked = Date.now();
  const tries: { dt: number; status: number; code?: string }[] = [];
  for (;;) {
    const r = await order(a.token, a.admission);
    tries.push({ dt: Date.now() - tr, status: r.status, code: errCode(r) });
    if (errCode(r) === 'ADMISSION_INVALID') break;
    if (Date.now() - tr > 5_000) break;
    // POST /v1/me/orders is limited to 10/min per customer (07 §8.1, RATE_LIMITED before the guard): reset A's
    // bucket on each poll, this case tests the guard's revocation, not the limit
    await redisDelPattern(`rl:order.create:${a.cid}`);
    await sleep(100);
  }
  console.log(`[SEC-06] revoke answered in ${tRevoked - tr} ms; guard attempts: ${JSON.stringify(tries)}`);
  const first = tries.find((t) => t.code === 'ADMISSION_INVALID');
  expect(first, 'revoked admission still accepted 5 s later').toBeTruthy();
  expect(first!.dt).toBeLessThanOrEqual(tRevoked - tr + 2_000); // §7.9 step 4: 1 s cache (+1 s margin)
  expect(tries.filter((t) => t.status === 201 && t.dt > tRevoked - tr + 1_100)).toEqual([]);
  await redisDelPattern(`rl:order.create:${a.cid}`);
  for (let i = 0; i < 3; i++) expectErr(await order(a.token, a.admission), 403, 'ADMISSION_INVALID', 'after revoke');

  expectErr(await redeem(a.token, a.ticket), 403, 'WR_REVOKED', 'redeem after revoke');
  expectErr(await join(a.token), 403, 'WR_REVOKED', 'join after revoke');
  expectErr(await me(a.token), 403, 'WR_REVOKED', 'me after revoke');
  await req('DELETE', `${EDGE_URL}/wr/v1/me${qParam()}`, { bearer: a.token });
  expectErr(await join(a.token), 403, 'WR_REVOKED', 'leave, then join again'); // revoked is final for the session
  const rows = await psql(`SELECT customer_id, reason FROM waitingroom.waiting_room_revocation WHERE session_id = '${s.id}'`, 'waitingroom');
  expect(rows).toEqual([[a.cid, 'SEC-06 abuse']]);
  expect((await order(b.token, b.admission)).status).toBe(201); // the honest buyer is unaffected
});

test('SEC-07a hold budget: faster than 3 s → HOLD_BUDGET_EXCEEDED; the 7th order of one admission → HOLD_BUDGET_EXCEEDED', async () => {
  test.setTimeout(120_000);
  await openSession();
  const a = await admitted();
  let last = Date.now();
  expect((await order(a.token, a.admission)).status).toBe(201);
  const fast = await order(a.token, a.admission);
  expectErr(fast, 429, 'HOLD_BUDGET_EXCEEDED', 'second order 0 s later');
  const ms = Number(fast.body.error.details.retryAfterMs);
  expect(ms).toBeGreaterThan(0);
  expect(ms).toBeLessThanOrEqual(3_000);
  expect(Number(fast.headers.get('retry-after'))).toBeGreaterThanOrEqual(1);
  for (let i = 2; i <= 6; i++) {
    await sleep(Math.max(0, last + 3_150 - Date.now()));
    last = Date.now();
    const r = await order(a.token, a.admission);
    expect(r.status, `order ${i}: ${r.text}`).toBe(201);
  }
  await sleep(Math.max(0, last + 3_150 - Date.now()));
  const seventh = await order(a.token, a.admission);
  expectErr(seventh, 429, 'HOLD_BUDGET_EXCEEDED', 'seventh order');
  expect(seventh.body.error.details.retryAfterMs ?? null).toBeNull(); // used up, not "wait"
  expect(await entryField(a.cid, 'holdsUsed')).toBe('6');
  // redeeming or joining again hands back the same admission: the budget does not reset
  const again = await redeem(a.token, a.ticket);
  expect([again.status, again.body.admission]).toEqual([200, a.admission]);
  const rejoin = await join(a.token);
  expect([rejoin.body.status, rejoin.body.admission]).toEqual(['ADMITTED', a.admission]);
  expectErr(await order(a.token, a.admission), 429, 'HOLD_BUDGET_EXCEEDED', 'after redeem / join again');
});

test('SEC-07b global holdRate: a burst from many admissions never exceeds holdRate; refused buyers get through after', async () => {
  test.setTimeout(150_000);
  const HOLD_RATE = 3;
  const N = 24;
  const s = await openSession();
  const buyers = await Promise.all(Array.from({ length: N }, () => joined()));
  await Promise.all(buyers.map((b) => admit(b)));
  await patchSession(s.id, { holdRate: HOLD_RATE });
  await sleep(3_000); // controller applies within 1 s; the guard's cfg cache is 1 s
  try {
    const t0 = Date.now();
    const burst = await Promise.all(buyers.map(async (b) => ({ b, r: await order(b.token, b.admission), at: Date.now() })));
    const d = (Date.now() - t0) / 1000;
    const ok = burst.filter((x) => x.r.status === 201);
    const busy = burst.filter((x) => errCode(x.r) === 'INVENTORY_BUSY');
    console.log(`[SEC-07b] burst of ${N} in ${d.toFixed(2)} s: ${ok.length} × 201, ${busy.length} × 503`);
    expect(ok.length + busy.length).toBe(N);
    expect(ok.length).toBeGreaterThanOrEqual(1);
    expect(ok.length).toBeLessThanOrEqual(HOLD_RATE + Math.ceil(HOLD_RATE * d));
    for (const x of busy) {
      expect(x.r.status).toBe(503);
      expect(x.r.headers.get('retry-after')).toBe('1');
      expect(await entryField(x.b.cid, 'holdsUsed')).toBe('0'); // a global 503 burns no budget
    }
    // the refused buyers retry (Retry-After) and all get their order; the 201s stay under the bucket
    const okAt: number[] = ok.map((x) => x.at);
    let pending = busy.map((x) => x.b);
    const until = Date.now() + 60_000;
    while (pending.length && Date.now() < until) {
      await sleep(1_000);
      const round = await Promise.all(pending.map(async (b) => ({ b, r: await order(b.token, b.admission), at: Date.now() })));
      for (const x of round) if (x.r.status === 201) okAt.push(x.at);
      pending = round.filter((x) => x.r.status !== 201).map((x) => x.b);
      for (const x of round) if (x.r.status !== 201) expectErr(x.r, 503, 'INVENTORY_BUSY', 'retry');
    }
    expect(pending.length, 'buyers still refused after 60 s').toBe(0);
    okAt.sort((x, y) => x - y);
    let maxWin = 0;
    for (let i = 0; i < okAt.length; i++) maxWin = Math.max(maxWin, okAt.filter((t) => t >= okAt[i]! && t < okAt[i]! + 1_000).length);
    console.log(`[SEC-07b] max 201s in any 1 s window: ${maxWin}`);
    expect(maxWin).toBeLessThanOrEqual(2 * HOLD_RATE); // bucket capacity + one second of refill
  } finally {
    await patchSession(s.id, { holdRate: 150 }).catch(() => {});
  }
});

// ---------------------------------------------------------------- SEC-08 … SEC-11: join gate, flood, farms

test('SEC-08 join needs a valid access token; phone_verified=false and blocked=true are refused', async () => {
  test.setTimeout(120_000);
  const s1 = await openSession(); // requirePhoneVerified defaults to true
  const good = await devToken();
  const unverified = await devToken({ phoneVerified: false });
  const { payload } = jwtParts(good.token);
  const now = Math.floor(Date.now() / 1000);
  const bad: [string, Record<string, string>][] = [
    ['no Authorization', {}],
    ['empty bearer', { authorization: 'Bearer ' }],
    ['Basic scheme', { authorization: `Basic ${Buffer.from('a:b').toString('base64')}` }],
    ['garbage bearer', { authorization: 'Bearer abc.def.ghi' }],
    ['expired (real key)', { authorization: `Bearer ${await signAccess({ ...payload, iat: now - 2_000, exp: now - 60 })}` }],
    ['tampered sub, original signature', { authorization: `Bearer ${tamper(good.token, { sub: randomUUID() })}` }],
    ['tampered phone_verified, original signature', { authorization: `Bearer ${tamper(unverified.token, { phone_verified: true })}` }],
    ['tampered exp, original signature', { authorization: `Bearer ${tamper(good.token, { exp: now + 86_400 })}` }],
    ['signed with another key', { authorization: `Bearer ${await signAccess(payload, { key: 'random' })}` }],
    ['alg none', { authorization: `Bearer ${unsigned({ alg: 'none', typ: 'JWT' }, payload)}` }],
    ['real key, wrong aud', { authorization: `Bearer ${await signAccess({ ...payload, aud: 'dticket-api' })}` }],
    ['real key, wrong iss', { authorization: `Bearer ${await signAccess({ ...payload, iss: 'evil' })}` }],
    ['real key, sub not a customer id', { authorization: `Bearer ${await signAccess({ ...payload, sub: 'admin' })}` }],
    ['admission token as bearer', { authorization: `Bearer ${await signAdmission({ sub: good.cid, ep: s1.epoch, jti: randomUUID(), exp: now + 600 })}` }],
  ];
  for (const [what, headers] of bad) {
    const r = await req('POST', `${EDGE_URL}/wr/v1/join`, { json: { turnstileToken: 'pass' }, headers });
    expectErr(r, 401, 'UNAUTHENTICATED', `join: ${what}`);
  }
  // the same gate on /me and /redeem
  const expired = bad[4]![1];
  expectErr(await req('GET', `${EDGE_URL}/wr/v1/me`, { headers: expired }), 401, 'UNAUTHENTICATED', 'me: expired');
  expectErr(await req('POST', `${EDGE_URL}/wr/v1/redeem`, { json: { ticket: 'x' }, headers: expired }), 401, 'UNAUTHENTICATED', 'redeem: expired');

  expectErr(await join((await devToken({ phoneVerified: false })).token), 403, 'PHONE_NOT_VERIFIED', 'phone not verified');
  expectErr(await join((await devToken({ blocked: true })).token), 403, 'ACCOUNT_BLOCKED', 'blocked');
  expect((await join(good.token)).status).toBe(200);

  // the real identity: an email login has no verified phone; an SMS login does; a locked customer gets no new
  // token (round 5: refresh answers 403 ACCOUNT_LOCKED) and its current one is refused. The lock is identity's
  // dev route (the real block: sessions revoked, the marker, a state event), not an UPDATE of its table.
  const email = await otpLogin(freshEmail());
  expectErr(await join(email.accessToken), 403, 'PHONE_NOT_VERIFIED', 'email login');
  const sms = await otpLogin(freshPhone());
  expect((await join(sms.accessToken)).status).toBe(200);
  const setStatus = async (status: string) => {
    const r = await req('POST', `${IDENTITY_URL}/dev/customers/${sms.customerId}/status`, { json: { status } });
    expect(r.status, r.text).toBe(200);
  };
  await setStatus('locked');
  try {
    // the real block revokes the customer's sessions, so the refresh is refused before the status check
    // (401 REFRESH_INVALID; a session that escaped the revoke would get 403 ACCOUNT_LOCKED): no new token
    const rf = await refresh(sms.rt);
    expectErr(rf, 401, 'REFRESH_INVALID', 'refresh of a locked customer (session revoked by the block)');
    expect(rf.body?.accessToken).toBeUndefined();
    await sleep(3_500); // the decision cache (1 s) + one locked-set refresh (≤ 2 s); join is limited to 5/min per account
    expectErr(await join(sms.accessToken), 403, 'ACCOUNT_BLOCKED', 'locked customer, current token');
    // the marker gone (Redis data loss): the queue's locked set from identity (ListLockedCustomers) still holds
    await redisCli(['DEL', `id:blocked:${sms.customerId}`]);
    await sleep(3_500);
    expectErr(await join(sms.accessToken), 403, 'ACCOUNT_BLOCKED', 'locked customer, marker lost');
  } finally {
    await setStatus('active');
  }

  // a session that does not require a verified phone lets the unverified buyer in, still not the blocked one
  await openSession({ requirePhoneVerified: false });
  expect((await join((await devToken({ phoneVerified: false })).token)).status).toBe(200);
  expectErr(await join((await devToken({ blocked: true })).token), 403, 'ACCOUNT_BLOCKED', 'blocked, phone not required');
});

test('SEC-09 join flood from one customer → 429 RATE_LIMITED after 5/min; one entry, one seq; other buyers unaffected', async () => {
  const s = await openSession();
  const { token, cid } = await devToken();
  const issued0 = (await liveStats(s.id)).issued ?? 0;
  const rs = await Promise.all(Array.from({ length: 12 }, () => join(token)));
  const ok = rs.filter((r) => r.status === 200);
  const limited = rs.filter((r) => r.status === 429);
  expect([ok.length, limited.length]).toEqual([5, 7]);
  for (const r of limited) {
    expectErr(r, 429, 'RATE_LIMITED', 'flood');
    expect(Number(r.headers.get('retry-after'))).toBeGreaterThanOrEqual(1);
  }
  expect(new Set(ok.map((r) => r.body.seq)).size).toBe(1);
  await expect.poll(async () => (await liveStats(s.id)).issued, { timeout: 5_000 }).toBe(issued0 + 1);
  await expect.poll(async () => (await psql(`SELECT count(*), min(seq) FROM waitingroom.waiting_room_ticket WHERE session_id = '${s.id}' AND customer_id = '${cid}'`, 'waitingroom'))[0],
    { timeout: 15_000, intervals: [500] }).toEqual(['1', String(ok[0]!.body.seq)]);
  expectErr(await join(token), 429, 'RATE_LIMITED', 'still limited');
  // no per-IP limit in the app (§7.2: mobile NAT): 30 more buyers from the same IP all get in. Each is its own
  // phone (X-Device-Hash): since GO-API-124 the edge limits join per IP + device (5 r/s, burst 20) under a wide per-IP
  // cap (50 r/s, burst 500), so 30 devices behind one NAT IP are 30 buckets, not one
  const others = await Promise.all(Array.from({ length: 30 }, async () => join((await devToken()).token, undefined, { 'x-device-hash': `sec09-${randomUUID()}` })));
  expect(others.map((r) => r.status)).toEqual(Array(30).fill(200));
});

test('SEC-10 multi-account farm: > 8 accounts per IP → IP_FANOUT, > 3 per device_hash → DEVICE_FANOUT; flagged only, never revoked', async () => {
  test.setTimeout(180_000);
  const s = await openSession();
  // the activity index is per session (wr:{qid}:fl:{sessionId}:{kind}:{value}); start from a clean slate anyway
  await redisDelPattern(`wr:${wrQ()}:fl:*`);

  // (a) through the edge: a spoofed X-Forwarded-For is ignored (TRUST_PROXY_HOPS=1: nginx appends the real peer)
  const host: Buyer[] = [];
  for (let i = 1; i <= 9; i++) host.push(await joined({ headers: { 'x-forwarded-for': `1.2.3.${i}` } }));
  // (b) one device hash, 4 accounts (also from the host IP: accounts 10–13 there)
  const device = `sec-dev-${randomUUID()}`;
  const dev: Buyer[] = [];
  for (let i = 1; i <= 4; i++) dev.push(await joined({ headers: { 'x-device-hash': device } }));

  // (c) inside the compose network, straight to queue-http (a trusted hop): XFF names the client
  const farm = await Promise.all(Array.from({ length: 9 }, () => devToken()));
  const spread = await Promise.all(Array.from({ length: 9 }, () => devToken()));
  const wget = (tok: string, ip: string) => `wget -q -O - --header "Authorization: Bearer ${tok}" --header "X-Forwarded-For: ${ip}" `
    + `--header "Content-Type: application/json" --post-data '{"turnstileToken":"pass"}' http://queue-http:3000/wr/v1/join${qParam()}; echo " rc=$?"`;
  const script = [...farm.map((t) => wget(t.token, '203.0.113.77')), ...spread.map((t, i) => wget(t.token, `198.51.100.${i + 1}`))].join('\n');
  const out = await inNetwork(script);
  expect((out.match(/ rc=0/g) ?? []).length, out).toBe(18);

  const want = {
    IP_FANOUT: new Set([host[8]!.cid, ...dev.map((d) => d.cid), farm[8]!.cid]),
    DEVICE_FANOUT: new Set([dev[3]!.cid]),
  };
  let got: any[] = [];
  await expect.poll(async () => {
    got = await flags(s.id);
    return got.filter((f) => f.rule === 'IP_FANOUT' || f.rule === 'DEVICE_FANOUT').length;
  }, { timeout: 20_000, intervals: [500] }).toBeGreaterThanOrEqual(want.IP_FANOUT.size + want.DEVICE_FANOUT.size);
  await sleep(2_000); // one more flush period: nothing else may arrive
  got = await flags(s.id);
  const by = (rule: string) => new Set(got.filter((f) => f.rule === rule).map((f) => f.customerId as string));
  expect(by('IP_FANOUT')).toEqual(want.IP_FANOUT);
  expect(by('DEVICE_FANOUT')).toEqual(want.DEVICE_FANOUT);
  const ipOf = (cid: string) => got.find((f) => f.rule === 'IP_FANOUT' && f.customerId === cid)!.details.ip as string;
  expect(ipOf(host[8]!.cid)).not.toMatch(/^1\.2\.3\./); // the spoofed header never became the client IP
  expect(ipOf(farm[8]!.cid)).toBe('203.0.113.77');
  for (const t of spread) expect(by('IP_FANOUT').has(t.cid)).toBe(false); // 9 buyers on 9 IPs: no flag
  const top = got.find((f) => f.customerId === dev[3]!.cid)!;
  expect(top.customerScore).toBe(80);
  expect(top.priority).toBe(true);
  const pg = await psql(`SELECT rule, count(*) FROM waitingroom.waiting_room_flag WHERE session_id = '${s.id}' GROUP BY rule ORDER BY rule`, 'waitingroom');
  expect(pg).toEqual([['DEVICE_FANOUT', '1'], ['IP_FANOUT', String(want.IP_FANOUT.size)]]);

  // flags never revoke: the most suspicious account still gets admitted and orders
  expect((await psql(`SELECT count(*) FROM waitingroom.waiting_room_revocation WHERE session_id = '${s.id}'`, 'waitingroom'))[0]![0]).toBe('0');
  // since GO-API-124 (e58e5c7) a flagged buyer (score >= WR_FLAG_CHALLENGE_SCORE) passes Turnstile at redeem: without
  // a token it is refused (FLAGGED), with one (the stack's mock verifier: 'pass') it is admitted
  await expect.poll(async () => { const r = await redeem(dev[3]!.token, dev[3]!.ticket); return `${r.status} ${errCode(r)} ${r.body?.error?.details?.reason ?? ''}`.trim(); },
    { timeout: 30_000, intervals: [1_000] }).toBe('403 BOT_CHECK_FAILED FLAGGED'); // 1/s: under the 60/min per-account limit
  const d4 = await admit(dev[3]!, { extra: { turnstileToken: 'pass' } });
  expect((await order(d4.token, d4.admission)).status).toBe(201);
});

test('SEC-11 SUPERHUMAN_REDEEM: several accounts on one device redeem < 300 ms after being called → flagged; a human is not', async () => {
  // GO-API-124 (e58e5c7): fast redeems are counted per device (3 accounts), not per IP (CGNAT); /redeem is limited
  // per account (60/min) and per IP + device at the edge. So the ring is one device, and its bots watch the public
  // status (unlimited, as a bot would) and fire one redeem the moment their number is called.
  test.setTimeout(120_000);
  const s = await openSession({ rate: 50 }, { paused: true });
  await redisDelPattern(`wr:${wrQ()}:fl:*`); // per session: wr:{qid}:fl:{sessionId}:fast:dev:…
  const ring = `sec11-ring-${randomUUID()}`;
  const bots = await Promise.all(Array.from({ length: 4 }, () => joined()));
  // the human is a fifth account on the ring's own device: only its slow redeem (>= 300 ms after its call) keeps it
  // out of the flag (flag_recorder.go: a redeem >= SuperhumanMs returns before the device's fast set is touched)
  const human = await joined({ headers: { 'x-device-hash': ring } });
  const HUMAN_DELAY_MS = 2_500; // reads the page, clicks
  let stop = false;
  const serving = async () => Number((await req('GET', `${QUEUE_URL}/wr/v1/status${qParam()}`)).body.serving ?? 0);
  const botRuns = bots.map(async (b) => {
    while (!stop && (await serving()) < b.seq!) await sleep(25);
    while (!stop) {
      const r = await redeem(b.token, b.ticket, {}, { 'x-device-hash': ring });
      if (r.status === 200) return r;
      expect(errCode(r)).toBe('WR_NOT_YET'); // called on the status a moment before the stepper wrote it
      await sleep(25);
    }
    return null;
  });
  await action(s.id, 'resume');
  const humanRun = (async () => {
    await expect.poll(serving, { timeout: 15_000, intervals: [200] }).toBeGreaterThanOrEqual(human.seq!);
    await sleep(HUMAN_DELAY_MS);
    return admit(human, { headers: { 'x-device-hash': ring } });
  })();
  const results = await Promise.race([Promise.all(botRuns), sleep(20_000).then(() => null)]);
  stop = true;
  expect(results, 'bots not admitted within 20 s').not.toBeNull();
  await humanRun;
  let sh: any[] = [];
  await expect.poll(async () => (sh = await flags(s.id, 'SUPERHUMAN_REDEEM')).length, { timeout: 15_000, intervals: [500] })
    .toBeGreaterThanOrEqual(2);
  await sleep(2_000);
  sh = await flags(s.id, 'SUPERHUMAN_REDEEM');
  const flagged = new Set(sh.map((f) => f.customerId as string));
  console.log(`[SEC-11] flagged ${flagged.size}/4 bots: ${JSON.stringify(sh.map((f) => f.details))}`);
  for (const f of sh) {
    expect(bots.map((b) => b.cid)).toContain(f.customerId);
    expect(f.details.latencyMs).toBeLessThan(300);
    expect(f.details.accounts).toBeGreaterThanOrEqual(3);
  }
  expect(flagged.has(human.cid)).toBe(false);
  expect((await psql(`SELECT count(*) FROM waitingroom.waiting_room_revocation WHERE session_id = '${s.id}'`, 'waitingroom'))[0]![0]).toBe('0');
});

// ---------------------------------------------------------------- SEC-12 … SEC-14: OTP, sessions, CSRF

test('SEC-12a OTP: 5 wrong codes kill the challenge, even for the right code', async () => {
  const dest = freshPhone();
  await clearDestinationLimits(dest);
  const rq = await otpRequest(dest);
  expect(rq.status).toBe(200);
  const { challengeId, code } = await lastCode(dest);
  for (let i = 1; i <= 4; i++) {
    const r = await otpVerify(challengeId, wrongCode(code, i));
    expectErr(r, 400, 'OTP_INVALID', `wrong code ${i}`);
    expect(r.body.error.details.attemptsLeft).toBe(5 - i);
  }
  expectErr(await otpVerify(challengeId, wrongCode(code, 5)), 429, 'OTP_LOCKED', 'wrong code 5');
  const right = await otpVerify(challengeId, code);
  expectErr(right, 429, 'OTP_LOCKED', 'right code after 5 wrong');
  expect(setRefreshCookie(right)).toBeNull();
  const row = await psql(`SELECT attempts, consumed_at IS NULL FROM identity.otp_challenge WHERE id = '${challengeId}'`, 'identity');
  expect(row).toEqual([['5', 't']]);
  expectErr(await otpVerify('not-a-uuid', code), 400, 'OTP_INVALID', 'challengeId not a uuid');
  expectErr(await otpVerify(randomUUID(), code), 400, 'OTP_INVALID', 'unknown challenge');
  await clearDestinationLimits(dest);
});

test('SEC-12b OTP: 3 failed challenges lock the destination for 15 min; other destinations unaffected', async () => {
  const dest = freshPhone();
  await clearDestinationLimits(dest);
  let lastId = '';
  let lastCodeVal = '';
  try {
    for (let c = 1; c <= 3; c++) {
      await clearDestinationLimits(dest, ['d60s']);
      expect((await otpRequest(dest)).status).toBe(200);
      const { challengeId, code } = await lastCode(dest);
      lastId = challengeId;
      lastCodeVal = code;
      let r: Res | null = null;
      for (let i = 1; i <= 5; i++) r = await otpVerify(challengeId, wrongCode(code, i));
      expectErr(r!, 429, 'OTP_LOCKED', `challenge ${c} exhausted`);
      if (c < 3) expect(r!.body.error.details?.retryAfter).toBeUndefined();
      else expect(r!.body.error.details.retryAfter).toBe(900);
    }
    await clearDestinationLimits(dest, ['d60s']);
    const locked = await otpRequest(dest);
    expectErr(locked, 429, 'OTP_LOCKED', 'request while locked');
    expect(locked.body.error.details.retryAfter).toBeGreaterThan(880);
    expect(locked.body.error.details.retryAfter).toBeLessThanOrEqual(900);
    expect(Number(locked.headers.get('retry-after'))).toBeGreaterThan(880);
    expectErr(await otpVerify(lastId, lastCodeVal), 429, 'OTP_LOCKED', 'right code while locked');
    const other = freshPhone();
    expect((await otpRequest(other)).status).toBe(200);
  } finally {
    await clearDestinationLimits(dest);
  }
});

test('SEC-12c OTP request flood: 1/60 s and 5/h per destination, 20/h per IP', async () => {
  const dest = freshPhone();
  await clearDestinationLimits(dest);
  try {
    expect((await otpRequest(dest)).status).toBe(200);
    const again = await otpRequest(dest);
    expectErr(again, 429, 'RATE_LIMITED', 'second request within 60 s');
    expect(again.body.error.details.retryAfter).toBeGreaterThan(50);
    expect(again.body.error.details.retryAfter).toBeLessThanOrEqual(60);
    for (let i = 2; i <= 5; i++) {
      await clearDestinationLimits(dest, ['d60s']);
      expect((await otpRequest(dest)).status, `request ${i} of the hour`).toBe(200);
    }
    await clearDestinationLimits(dest, ['d60s']);
    const hour = await otpRequest(dest);
    expectErr(hour, 429, 'RATE_LIMITED', 'sixth request of the hour');
    expect(hour.body.error.details.retryAfter).toBeGreaterThan(3_000);
  } finally {
    await clearDestinationLimits(dest);
  }
  await clearOtpIpLimit();
  for (let i = 1; i <= 20; i++) expect((await otpRequest(freshPhone())).status, `IP request ${i}`).toBe(200);
  const ip = await otpRequest(freshPhone());
  expectErr(ip, 429, 'RATE_LIMITED', '21st request from one IP');
  expect(ip.body.error.details.retryAfter).toBeGreaterThan(3_000);
  await clearOtpIpLimit();
});

test('SEC-12d OTP: known and unknown destinations get byte-identical answers; non-+84 SMS is refused', async () => {
  const norm = (r: Res) => r.text
    .replace(/"challengeId":"[0-9a-f-]{36}"/, '"challengeId":"<id>"')
    .replace(/"expiresAt":"[0-9TZ:.-]{24}"/, '"expiresAt":"<t>"')
    .replace(/"retryAfter":\d+/, '"retryAfter":<n>')
    .replace(/"devCode":"\d{6}"/, '"devCode":"<c>"'); // dev/test stacks only (IDENTITY_DEV + OTP_MODE=log)
  const shape = (r: Res) => ({
    status: r.status, body: norm(r), len: r.text.length,
    headers: [...r.headers.keys()].filter((k) => k !== 'date').sort(), type: r.headers.get('content-type'),
  });
  for (const make of [freshPhone, freshEmail]) {
    const known = (await otpLogin(make())).destination; // the customer exists now
    await clearDestinationLimits(known, ['d60s']);
    const unknown = make();
    const [k, u] = [await otpRequest(known), await otpRequest(unknown)];
    expect(k.status).toBe(200);
    expect(shape(k)).toEqual(shape(u));
    const [k2, u2] = [await otpRequest(known), await otpRequest(unknown)]; // rate limited: same answer too
    expect(k2.status).toBe(429);
    expect(shape(k2)).toEqual(shape(u2));
    await clearDestinationLimits(known);
    await clearDestinationLimits(unknown);
  }
  const before = (await psql('SELECT count(*) FROM identity.otp_challenge', 'identity'))[0]![0];
  for (const d of ['+14155550123', '+8613800138000', '+447911123456', '+33612345678', '0084912345678', '+84 12', '+840912345678', '+85291234567']) {
    const r = await otpRequest(d, 'sms');
    expectErr(r, 400, 'VALIDATION_FAILED', `sms to ${d}`);
    expect(r.body.error.details.fields.destination).toMatch(/\+84/);
  }
  expect((await psql('SELECT count(*) FROM identity.otp_challenge', 'identity'))[0]![0]).toBe(before);
  expect((await otpRequest(`09${String(Date.now()).slice(-8)}`, 'sms')).status).toBe(200); // local 0-prefixed VN number
});

test('SEC-13 refresh token reuse after rotation revokes the family; logout and logout-all kill refresh', async () => {
  test.setTimeout(90_000);
  const l = await otpLogin(freshPhone());
  const r1 = await refresh(l.rt);
  expect(r1.status).toBe(200);
  const rt2 = setRefreshCookie(r1)!;
  expect(rt2).toBeTruthy();
  expect(rt2).not.toBe(l.rt);
  const grace = await refresh(l.rt); // §4.2: parallel-request grace (10 s): an access token, no new cookie
  expect(grace.status).toBe(200);
  expect(setRefreshCookie(grace)).toBeNull();
  await sleep(10_500);
  const reuse = await refresh(l.rt);
  expectErr(reuse, 401, 'REFRESH_INVALID', 'rotated token reused after the grace');
  expect(setRefreshCookie(reuse)).toBe('');
  expectErr(await refresh(rt2), 401, 'REFRESH_INVALID', 'the current token of the stolen family');
  const fam = await psql(`SELECT count(*), count(revoked_at), string_agg(DISTINCT revoke_reason, ',') FROM identity.session WHERE subject_id = '${l.customerId}'`, 'identity');
  expect(fam).toEqual([['2', '2', 'reuse_detected']]);

  const l2 = await otpLogin(freshPhone());
  const out = await logout(l2.rt);
  expect(out.status).toBe(204);
  expect(setRefreshCookie(out)).toBe('');
  expectErr(await refresh(l2.rt), 401, 'REFRESH_INVALID', 'after logout');

  const phone = freshPhone();
  const a = await otpLogin(phone);
  const b = await otpLogin(phone); // a second device: another family
  expect(b.customerId).toBe(a.customerId);
  expect((await refresh(b.rt)).status).toBe(200);
  const b2 = (await psql(`SELECT count(*) FROM identity.session WHERE subject_id = '${a.customerId}' AND revoked_at IS NULL AND rotated_at IS NULL`, 'identity'))[0]![0];
  expect(b2).toBe('2');
  expect((await logout(a.rt, true)).status).toBe(204);
  expect((await psql(`SELECT count(*) FROM identity.session WHERE subject_id = '${a.customerId}' AND revoked_at IS NULL`, 'identity'))[0]![0]).toBe('0');
});

test('SEC-14 CSRF on the auth POSTs: non-JSON → 415, cross-site → 403, same-origin JSON passes', async ({ browser }) => {
  const ep = {
    request: () => ({ channel: 'sms', destination: freshPhone(), purpose: 'login' }),
    verify: () => ({ challengeId: randomUUID(), code: '123456' }),
    refresh: () => ({}),
    logout: () => ({}),
  } as const;
  const url = (k: string) => `${EDGE_URL}/v1/auth/${k === 'request' ? 'otp/request' : k === 'verify' ? 'otp/verify' : k}`;
  for (const k of Object.keys(ep) as (keyof typeof ep)[]) {
    const body = JSON.stringify(ep[k]());
    for (const ct of ['text/plain', 'text/plain;charset=UTF-8', 'application/x-www-form-urlencoded', 'multipart/form-data; boundary=x', '']) {
      const r = await req('POST', url(k), { raw: body, headers: ct ? { 'content-type': ct } : {} });
      expectErr(r, 415, 'UNSUPPORTED_MEDIA_TYPE', `${k} with Content-Type "${ct}"`);
    }
    for (const h of <Record<string, string>[]>[
      { 'sec-fetch-site': 'cross-site' },
      { origin: 'http://evil.com' },
      { origin: 'null' },
      { origin: 'http://localhost.evil.com' },
      { origin: 'https://evil.com', 'sec-fetch-site': 'same-site' },
    ]) {
      const r = await req('POST', url(k), { json: ep[k](), headers: h });
      expectErr(r, 403, 'CROSS_SITE_REQUEST', `${k} with ${JSON.stringify(h)}`);
    }
  }
  // the legitimate same-origin JSON request passes the guard (and gets the endpoint's own answer)
  const legit = { origin: SITE_ORIGIN, 'sec-fetch-site': 'same-origin' };
  expect((await req('POST', url('request'), { json: ep.request(), headers: legit })).status).toBe(200);
  expectErr(await req('POST', url('verify'), { json: ep.verify(), headers: legit }), 400, 'OTP_INVALID', 'legit verify');
  expectErr(await req('POST', url('refresh'), { json: {}, headers: legit }), 401, 'REFRESH_INVALID', 'legit refresh, no cookie');
  expect((await req('POST', url('logout'), { json: {}, headers: legit })).status).toBe(204);

  // a real browser: an attacker page auto-submits a text/plain form (login CSRF with the attacker's challenge)
  const ctx = await browser.newContext();
  const page = await ctx.newPage();
  const attacker = await otpRequest(freshPhone());
  await ctx.route('http://evil.test/**', (route) => route.fulfill({
    contentType: 'text/html',
    body: `<form id="f" method="POST" action="${EDGE_URL}/v1/auth/otp/verify" enctype="text/plain">
      <input name='{"challengeId":"${attacker.body.challengeId}","code":"000000","x":"' value='"}'></form>
      <script>document.getElementById('f').submit()</script>`,
  }));
  const resp = page.waitForResponse((r) => r.url().endsWith('/v1/auth/otp/verify'));
  await page.goto('http://evil.test/csrf');
  const r = await resp;
  expect(r.status()).toBe(403);
  expect((await r.json()).error.code).toBe('CROSS_SITE_REQUEST');
  expect((await r.headersArray()).filter((h) => h.name.toLowerCase() === 'set-cookie')).toEqual([]);
  await ctx.close();
});

// ---------------------------------------------------------------- SEC-15 … SEC-17: production hardening, Turnstile, admin

test('SEC-15a a production build of the waiting page ignores #token= (and strips it)', async ({ browser }) => {
  test.setTimeout(180_000);
  const out = pathJoin(REPO_ROOT, 'test-results', 'security', 'waiting-prod');
  const env = { ...process.env };
  delete env.VITE_DEV_TOKEN_FRAGMENT;
  const b = spawnSync('pnpm', ['-F', '@dticket/waiting-page', 'exec', 'vite', 'build', '--outDir', out, '--emptyOutDir'], { cwd: REPO_ROOT, env, encoding: 'utf8', timeout: 150_000 });
  expect(b.status, b.stderr || b.stdout).toBe(0);
  const indexHtml = readFileSync(pathJoin(out, 'index.html'), 'utf8');

  const s = await openSession(); // a live room: a signed-out tab is sent to /login, a signed-in one stays
  await waitForEdgeState('ACTIVE', s.epoch, 30_000, { event: wrQ(), qid: wrQ() }); // the event's own room
  const { token } = await devToken();
  let servedProd = 0;
  const check = async (prod: boolean) => {
    const ctx = await browser.newContext();
    if (prod) {
      const waitingPage = (u: URL) => u.origin === new URL(EDGE_URL).origin && u.pathname === '/waiting';
      await ctx.route(waitingPage, (r) => r.fulfill({ contentType: 'text/html', body: indexHtml }));
      await ctx.route(`${EDGE_URL}/assets/**`, (r) => {
        const f = pathJoin(out, new URL(r.request().url()).pathname);
        if (!existsSync(f)) return r.fallback();
        servedProd++;
        return r.fulfill({ path: f });
      });
    }
    const page = await ctx.newPage();
    await page.goto(`/waiting?return=%2Fevents&event=${wrQ()}#token=${encodeURIComponent(token)}`);
    const stored = () => page.evaluate(() => sessionStorage.getItem('dt_access')).catch(() => 'navigating');
    if (prod) await page.waitForURL((u) => u.pathname === '/login', { timeout: 15_000 });
    else await expect.poll(stored, { timeout: 15_000 }).toBe(token); // may already have moved on to `return`
    const result = { url: page.url(), stored: await stored() };
    await ctx.close();
    return result;
  };
  const dev = await check(false); // control: the stack's dev build (VITE_DEV_TOKEN_FRAGMENT=1) takes it
  expect(dev.stored).toBe(token);
  expect(dev.url).not.toContain('token=');
  const prod = await check(true);
  expect(servedProd, 'the production bundle was not served').toBeGreaterThan(0);
  expect(prod.stored).toBeNull();
  expect(prod.url).not.toContain('token=');
  expect(new URL(prod.url).searchParams.get('next')).toMatch(/^\/waiting\?return=/);
});

test('SEC-15b identity refuses to boot with dev settings under APP_ENV=production, commerce refuses the removed inprocess identity, each service refuses the shared DATABASE_URL; the queue refuses mock adapters in production', async () => {
  test.setTimeout(180_000);
  const prodBase = { APP_ENV: 'production', OTP_PEPPER: 'x'.repeat(43), IDENTITY_PRIVATE_JWK: '{"kty":"OKP"}' };
  const api: [string, Record<string, string>, RegExp][] = [
    ['IDENTITY_DEV=1', { ...prodBase, IDENTITY_DEV: '1' }, /IDENTITY_DEV=1 is only accepted/],
    ['OTP_MODE=log', { ...prodBase, OTP_MODE: 'log' }, /OTP_MODE=log prints OTP codes/],
    ['OTP_MODE unset (defaults to log)', { ...prodBase }, /OTP_MODE=log prints OTP codes/],
    ['COOKIE_INSECURE=1', { ...prodBase, COOKIE_INSECURE: '1' }, /COOKIE_INSECURE=1 is only accepted/],
    ['no OTP_PEPPER', { APP_ENV: 'production', IDENTITY_PRIVATE_JWK: '{}' }, /OTP_PEPPER is required/],
    ['no IDENTITY_PRIVATE_JWK', { APP_ENV: 'production', OTP_PEPPER: 'p' }, /IDENTITY_PRIVATE_JWK is required/],
    ['APP_ENV=development but NODE_ENV=production', { APP_ENV: 'development', NODE_ENV: 'production', IDENTITY_DEV: '1' }, /IDENTITY_DEV=1 is only accepted/],
    ['APP_ENV unset', { IDENTITY_DEV: '1' }, /IDENTITY_DEV=1 is only accepted/],
  ];
  // identity's settings are checked by the identity service only: commerce no longer runs identity in process
  // (IDENTITY_MODE=inprocess was removed with database per service, GO-API-147, and refuses to start)
  const identityImage = image('identity');
  const identityDb = { IDENTITY_DATABASE_URL: 'postgres://u:p@127.0.0.1:1/identity' }; // its own database; never reached
  for (const [what, env, msg] of api) {
    const r = await runImage(identityImage, { ...env, ...identityDb });
    expect(r.code, `${identityImage} ${what}: ${r.out}`).not.toBe(0);
    expect(r.out, `${identityImage} ${what}`).toContain('invalid configuration');
    expect(r.out, `${identityImage} ${what}`).toMatch(msg);
  }
  const devIdentity = { APP_ENV: 'development', IDENTITY_DEV: '1', OTP_MODE: 'log' };
  // control: the same image in a dev env with its own database's DSN gets past its configuration (then fails on the
  // unreachable Postgres)
  const ctl = await runImage(identityImage, { ...devIdentity, ...identityDb });
  expect(ctl.out, identityImage).not.toContain('invalid configuration');
  expect(ctl.code, identityImage).not.toBe(0);
  // ... and without it the shared DATABASE_URL is not read (no fallback): a startup error
  const shared = await runImage(identityImage, { ...devIdentity, DATABASE_URL: 'postgres://u:p@127.0.0.1:1/x' });
  expect(shared.code, shared.out).not.toBe(0);
  expect(shared.out).toContain('IDENTITY_DATABASE_URL is required');

  // commerce: the removed in-process identity refuses to start; the same config without it gets past configuration
  const commerceImage = image('commerce');
  const commerceDev = { APP_ENV: 'development', COMMERCE_DATABASE_URL: 'postgres://u:p@127.0.0.1:1/commerce' };
  const inprocess = await runImage(commerceImage, { ...commerceDev, IDENTITY_MODE: 'inprocess' });
  expect(inprocess.code, inprocess.out).not.toBe(0);
  expect(inprocess.out).toContain('invalid configuration');
  expect(inprocess.out).toContain('IDENTITY_MODE=inprocess was removed with database-per-service');
  const commerceCtl = await runImage(commerceImage, commerceDev);
  expect(commerceCtl.out, commerceImage).not.toContain('invalid configuration');
  expect(commerceCtl.code, commerceImage).not.toBe(0);
  const commerceShared = await runImage(commerceImage, { APP_ENV: 'development', DATABASE_URL: 'postgres://u:p@127.0.0.1:1/x' });
  expect(commerceShared.code, commerceShared.out).not.toBe(0);
  expect(commerceShared.out).toContain('COMMERCE_DATABASE_URL is required');

  const k = await devKeys();
  const queueBase = {
    NODE_ENV: 'production', WR_ROLE: 'http', WR_TICKET_KEYS: k.WR_TICKET_KEYS!, WR_TICKET_ACTIVE_KID: k.WR_TICKET_ACTIVE_KID!,
    WR_ADMISSION_KEYS: k.WR_ADMISSION_KEYS!, WR_ADMISSION_ACTIVE_KID: k.WR_ADMISSION_ACTIVE_KID!, INTERNAL_TOKEN: 'i'.repeat(32),
    IDENTITY_JWKS_URL: 'http://identity:4021/v1/auth/.well-known/jwks.json', IDENTITY_ISSUER: 'dticket-identity', IDENTITY_AUDIENCE: 'web',
    // production: mTLS to identity's gRPC (the files are only read after the configuration check)
    GRPC_TLS_CERT: '/tls/queue.pem', GRPC_TLS_KEY: '/tls/queue-key.pem', GRPC_TLS_CA: '/tls/ca.pem',
  };
  const realModes = { IDENTITY_MODE: 'real', TURNSTILE_MODE: 'real', TURNSTILE_SECRET: 's', TURNSTILE_HOSTNAMES: 'tickets.example.vn', METRICS_MODE: 'real', STAFF_AUTH_MODE: 'real' };
  for (const mode of ['IDENTITY_MODE', 'TURNSTILE_MODE', 'METRICS_MODE', 'STAFF_AUTH_MODE']) {
    const r = await runImage(image('queue'), { ...queueBase, ...realModes, [mode]: 'mock' });
    expect(r.code, r.out).not.toBe(0);
    expect(r.out).toContain(`refusing to start in production with mock/unset adapters: ${mode}=mock`);
  }
  const shortToken = await runImage(image('queue'), { ...queueBase, ...realModes, INTERNAL_TOKEN: 'short' });
  expect(shortToken.out).toContain('INTERNAL_TOKEN (>= 16 chars) is required in production');
  const wrDb = 'postgres://u:p@127.0.0.1:1/waitingroom'; // the waiting room's own database; never reached
  const all = await runImage(image('queue'), { ...queueBase, ...realModes, REDIS_URL: 'redis://127.0.0.1:1', WAITINGROOM_DATABASE_URL: wrDb });
  expect(all.out).not.toContain('invalid configuration'); // control: all-real config passes, then fails on the network
  expect(all.code, all.out).not.toBe(0);
  // the same config with only the shared DATABASE_URL: not read (no fallback), refused at configuration
  const wrShared = await runImage(image('queue'), { ...queueBase, ...realModes, REDIS_URL: 'redis://127.0.0.1:1', DATABASE_URL: wrDb });
  expect(wrShared.code, wrShared.out).not.toBe(0);
  expect(wrShared.out).toContain('WAITINGROOM_DATABASE_URL is required');
});

test('SEC-16a Turnstile (stack: mock verifier, managed mode): a join without a valid token is refused', async () => {
  await openSession();
  for (const [what, body] of [['no token', {}], ['empty', { turnstileToken: '' }], ['wrong', { turnstileToken: 'fail' }],
    ['number', { turnstileToken: 1 }], ['text/plain body', 'pass']] as [string, unknown][]) {
    const { token } = await devToken(); // fresh account each time: refused joins count toward the 5/min limit
    const r = typeof body === 'string'
      ? await req('POST', `${EDGE_URL}/wr/v1/join${qParam()}`, { bearer: token, raw: body, headers: { 'content-type': 'text/plain' } })
      : await join(token, body);
    expectErr(r, 403, 'BOT_CHECK_FAILED', what);
  }
  const { token } = await devToken();
  const ok = await join(token);
  expect(ok.status).toBe(200);
  // §7.2 step 4: a valid own ticket re-joins without Turnstile (automatic re-join after an outage)
  expect((await join(token, { existingTicket: ok.body.ticket })).status).toBe(200);
  // managed mode: no Turnstile at redeem
  expect((await admit({ cid: '', token, ticket: ok.body.ticket, seq: ok.body.seq, admission: null })).admission).toBeTruthy();
});

test('SEC-16b Turnstile strict mode: redeem without a valid token is refused', async () => {
  await openSession({ turnstileMode: 'strict' });
  const a = await joined();
  await expect.poll(async () => errCode(await redeem(a.token, a.ticket)), { timeout: 15_000, intervals: [300] }).toBe('BOT_CHECK_FAILED');
  expectErr(await redeem(a.token, a.ticket, { turnstileToken: 'nope' }), 403, 'BOT_CHECK_FAILED', 'strict, wrong token');
  const ok = await admit(a, { extra: { turnstileToken: 'pass' } });
  expect(ok.admission).toBeTruthy();
});

test('SEC-16c Turnstile real verifier (TURNSTILE_MODE=real side instance): join without a valid token is refused', async () => {
  test.setTimeout(150_000);
  await openSession();
  await startRealModeQueue();
  const { token } = await devToken();
  expectErr(await join(token, {}, {}, REAL_QH_URL), 403, 'BOT_CHECK_FAILED', 'real: no token');
  // Cloudflare's always-fail test secret (or no egress: fail closed): the mock's magic word is not accepted
  expectErr(await join(token, { turnstileToken: 'pass' }, {}, REAL_QH_URL), 403, 'BOT_CHECK_FAILED', 'real: "pass"');
  expect((await join(token)).status).toBe(200); // control: the stack's mock verifier
});

test('SEC-17 admin API without staff auth → 401 on every route (mock stack and STAFF_AUTH_MODE=real); not on the public edge', async () => {
  test.setTimeout(150_000);
  const s = await openSession();
  const id = s.id;
  const routes: [string, string, unknown?][] = [
    ['GET', ''], ['POST', '', { opensAt: Date.now() + 3_600_000 }], ['GET', `/${id}`], ['PATCH', `/${id}`, { rate: 1, confirm: true }],
    ['POST', `/${id}/actions/pause`, {}], ['POST', `/${id}/actions/end`, { force: true, reason: 'x' }], ['GET', `/${id}/live`],
    ['POST', `/${id}/revoke`, { customerIds: [randomUUID()], reason: 'x' }], ['GET', `/${id}/flags`],
    ['POST', `/${id}/flags/${randomUUID()}/dismiss`, {}], ['GET', `/${id}/report`],
  ];
  for (const staff of <Record<string, string>[]>[{}, { 'x-dev-staff': 'admin' }, { 'x-dev-staff': `${STAFF}, ${STAFF}` }, { authorization: `Bearer ${(await devToken()).token}` }]) {
    for (const [m, p, body] of routes) expectErr(await admin(m, p, body, staff), 401, 'UNAUTHENTICATED', `${m} ${p} ${JSON.stringify(staff)}`);
  }
  expect((await liveStats(id)).state).toBe('ACTIVE'); // nothing above changed the session
  expect((await admin('GET', `/${id}`)).body.rate).toBe(200);
  // the edge does not route /admin or /internal at all
  for (const p of ['/admin/v1/waiting-room/sessions', '/internal/redis-events']) {
    const r = await req('GET', `${EDGE_URL}${p}`, { headers: { 'x-dev-staff': STAFF } });
    expect(r.status, p).toBe(404);
  }
  const internal = await req('POST', `${QUEUE_URL}/internal/redis-events`, { json: { type: 'failover' } });
  expect([401, 403]).toContain(internal.status);

  await startRealModeQueue();
  for (const [m, p, body] of routes) {
    expectErr(await admin(m, p, body, { 'x-dev-staff': STAFF }, `${REAL_QH_URL}/admin/v1/waiting-room/sessions`), 401, 'UNAUTHENTICATED', `real: ${m} ${p}`);
  }
  expect((await liveStats(id)).state).toBe('ACTIVE');
});

// ---------------------------------------------------------------- SEC-18, SEC-19: redirects, XSS, injection

const EVIL = ['//evil.com', 'https://evil.com', 'http://evil.com/events', '/\\evil.com', '\\\\evil.com', '/%2e//evil.com', '/.//evil.com',
  'javascript:alert(1)', 'http:evil.com', '%2F%2Fevil.com', ' //evil.com', 'https:/\\evil.com', '//localhost:8080@evil.com'];

/** Turnstile's own origin: the pages load its widget since GO-API-132 (the SCRIPT of apps/web and apps/waiting-page src/turnstile.ts); nothing else off-site. */
const TURNSTILE_ORIGIN = 'https://challenges.cloudflare.com';

function watchEvil(page: Page): string[] {
  const hits: string[] = [];
  page.on('request', (r) => {
    const u = new URL(r.url());
    if (!u.hostname.match(/^(localhost|127\.0\.0\.1)$/) && u.origin !== TURNSTILE_ORIGIN) hits.push(r.url());
  });
  page.on('dialog', (d) => { hits.push(`dialog: ${d.message()}`); void d.dismiss(); });
  return hits;
}

test('SEC-18a open redirect: /login?next= and /waiting?return= stay on-site', async ({ browser }) => {
  test.setTimeout(180_000);
  const ctx = await browser.newContext();
  await ctx.route((u) => u.hostname.endsWith('evil.com'), (r) => r.abort());
  const page = await ctx.newPage();
  const hits = watchEvil(page);
  // a real OTP login on /login?next=//evil.com
  const phone = freshPhone();
  await clearDestinationLimits(phone);
  await page.goto(`/login?next=${encodeURIComponent('//evil.com')}`);
  await page.getByRole('tab', { name: 'Số điện thoại' }).click();
  await page.getByLabel('Email hoặc số điện thoại').fill(phone);
  await page.getByRole('button', { name: 'Gửi mã' }).click();
  await expect(page.getByRole('heading', { name: 'Nhập mã xác thực' })).toBeVisible();
  await page.locator('#code').fill((await lastCode(phone)).code);
  // a new account lands on the safe `next` at once (no setup page); the nav link then opens the form
  await page.waitForURL((u) => u.pathname !== '/login', { timeout: 15_000 });
  expect(page.url()).toBe(`${SITE_ORIGIN}/events`);
  await page.locator('#finish-account').click();
  await expect(page.getByRole('heading', { name: 'Hoàn tất tài khoản' })).toBeVisible();
  await page.locator('#acc-username').fill(`sec${randomUUID().replace(/-/g, '').slice(0, 12)}`);
  await page.locator('#acc-password').fill('matkhau123');
  await page.locator('#acc-confirm').fill('matkhau123');
  await page.locator('#acc-full-name').fill('Sec Tester');
  await page.getByRole('button', { name: 'Lưu và tiếp tục' }).click();
  await page.waitForURL((u) => u.pathname !== '/account', { timeout: 15_000 });
  expect(page.url()).toBe(`${SITE_ORIGIN}/events`);
  // the setup page's own next is judged the same way (a complete account leaves for it at once)
  for (const next of EVIL) {
    await page.goto(`/account?setup=1&next=${encodeURIComponent(next)}`);
    await page.waitForURL((u) => u.pathname !== '/account', { timeout: 15_000 });
    expect(new URL(page.url()).origin, `/account next=${next} → ${page.url()}`).toBe(SITE_ORIGIN);
  }
  // signed in now (dt_rt): /login and /signup refresh and leave for `next` at once
  for (const form of ['/login', '/signup']) {
    for (const next of EVIL) {
      await page.goto(`${form}?next=${encodeURIComponent(next)}`);
      await page.waitForURL((u) => u.pathname !== form, { timeout: 15_000 });
      // on this origin (some inputs are relative paths: `http:evil.com` → /evil.com, `%2F%2Fevil.com` → /%2F%2Fevil.com)
      expect(new URL(page.url()).origin, `${form} next=${next} → ${page.url()}`).toBe(SITE_ORIGIN);
    }
  }
  await page.goto(`/login?next=${encodeURIComponent('/events/dem-nhac-mua-ha')}`);
  await page.waitForURL((u) => u.pathname !== '/login');
  expect(page.url()).toBe(`${SITE_ORIGIN}/events/dem-nhac-mua-ha`); // control: a same-site next is honoured

  // the waiting page with no live session sends the tab straight to `return`
  await endLiveSessions();
  await waitForEdgeState('OFF');
  for (const ret of EVIL) {
    await page.goto(`/waiting?return=${encodeURIComponent(ret)}`);
    await page.waitForURL((u) => u.pathname !== '/waiting', { timeout: 15_000 });
    expect(new URL(page.url()).origin, `return=${ret} → ${page.url()}`).toBe(SITE_ORIGIN);
  }
  await page.goto(`/waiting?return=${encodeURIComponent('/checkout/dem-nhac-mua-ha')}`);
  await page.waitForURL((u) => u.pathname !== '/waiting');
  expect(new URL(page.url()).pathname).toBe('/checkout/dem-nhac-mua-ha');
  expect(hits).toEqual([]);
  await ctx.close();
});

test('SEC-18b stored XSS: an event title / summary / description and a waiting-room message with HTML render as text', async ({ browser }) => {
  test.setTimeout(120_000);
  const slug = 'lien-hoan-am-nhac-thanh-pho';
  const orig = (await psql(`SELECT encode(convert_to(title,'UTF8'),'hex'), encode(convert_to(summary,'UTF8'),'hex'), encode(convert_to(description_html,'UTF8'),'hex') FROM catalog.event WHERE slug = '${slug}'`, 'catalog'))[0]!;
  const title = `<script>window.__xss='title'</script><img src=x onerror="window.__xss='title-img'">Sec`;
  const summary = `<svg onload="window.__xss='summary'"></svg>`;
  const desc = `<p>ok</p><img src=x onerror="window.__xss='desc'"><script>window.__xss='desc-script'</script>`
    + `<a href="javascript:window.__xss='desc-link'">x</a><iframe src="javascript:window.__xss='if'"></iframe>`;
  await psql(`UPDATE catalog.event SET title = $x$${title}$x$, summary = $x$${summary}$x$, description_html = $x$${desc}$x$ WHERE slug = '${slug}'`, 'catalog');
  const ctx = await browser.newContext();
  try {
    const page = await ctx.newPage();
    const hits = watchEvil(page);
    const xss = () => page.evaluate(() => ({
      flag: (window as unknown as { __xss?: string }).__xss ?? null,
      handlers: document.querySelectorAll('[onerror],[onload],[onclick],a[href^="javascript:"],iframe,script:not([src])').length,
    }));
    await page.goto('/events');
    await expect(page.locator('.event-card', { hasText: '<script>' })).toHaveCount(1);
    await sleep(1_000);
    expect(await xss()).toEqual({ flag: null, handlers: 0 });
    await page.goto(`/events/${slug}`);
    await expect(page.getByRole('heading', { level: 1 })).toHaveText(title);
    await expect(page.getByText('ok', { exact: true })).toBeVisible(); // the sanitised description still renders
    await sleep(1_000);
    expect(await xss()).toEqual({ flag: null, handlers: 0 });

    // admin-set waiting-room message, shown to every waiting buyer
    const msg = `<img src=x onerror="window.__xss='msg'"><b>bold</b>`;
    const s = await openSession({ messageVi: msg });
    await waitForEdgeState('ACTIVE', s.epoch, 30_000, { event: wrQ(), qid: wrQ() }); // the event's own room
    await page.goto(`/waiting?return=%2Fevents&event=${wrQ()}#token=${encodeURIComponent((await devToken()).token)}`);
    await expect(page.locator('#message')).toHaveText(msg, { timeout: 15_000 });
    await sleep(1_000);
    expect(await xss()).toEqual({ flag: null, handlers: 0 });
    expect(hits).toEqual([]);
  } finally {
    await ctx.close();
    await psql(`UPDATE catalog.event SET title = convert_from(decode('${orig[0]}','hex'),'UTF8'), summary = convert_from(decode('${orig[1]}','hex'),'UTF8'),
      description_html = convert_from(decode('${orig[2]}','hex'),'UTF8') WHERE slug = '${slug}'`, 'catalog');
  }
});

test('SEC-19a injection hygiene (OTP destination, event slug, admin ids): 4xx, never 500; the database is intact', async () => {
  // three services, three databases: one count from each
  const counts = async () => [
    (await psql('SELECT count(*) FROM catalog.event', 'catalog'))[0]![0]!,
    (await psql('SELECT count(*) FROM identity.customer', 'identity'))[0]![0]!,
    (await psql('SELECT count(*) FROM waitingroom.waiting_room_session', 'waitingroom'))[0]![0]!,
  ];
  const before = (await counts())!;
  const dests: [string, unknown][] = [
    ['sms', "0912345678' OR '1'='1"], ['sms', '0912345678; DROP TABLE customer;--'], ['sms', '+84912345678\u0000'],
    ['sms', '9'.repeat(10_000)], ['sms', 123], ['sms', null], ['sms', ['0912345678']], ['sms', '０９１２３４５６７８'],
    ['email', "x' OR 1=1--@evil.com"], ['email', 'a'.repeat(300) + '@x.com'], ['email', '"><script>@x.com'], ['email', '<x>@y.z'],
    ['fax', '0912345678'], ['sms\u0000', '0912345678'],
  ];
  for (const [channel, destination] of dests) {
    await clearOtpIpLimit();
    const r = await req('POST', `${EDGE_URL}/v1/auth/otp/request`, { json: { channel, destination, purpose: 'login' }, headers: { origin: SITE_ORIGIN } });
    expect(r.status, `${channel} ${JSON.stringify(destination).slice(0, 60)}: ${r.text}`).toBeLessThan(500);
    if (typeof destination !== 'string' || r.status !== 200) expect(r.status).toBeGreaterThanOrEqual(400);
  }
  for (const raw of ['{', '{"channel":"sms","destination":"0912345678","purpose":"login"', `{"destination":"${'x'.repeat(20_000)}"}`, '[]', 'null', '"x"']) {
    const r = await req('POST', `${EDGE_URL}/v1/auth/otp/request`, { raw, headers: { 'content-type': 'application/json' } });
    expect(r.status, raw.slice(0, 40)).toBeGreaterThanOrEqual(400);
    expect(r.status, raw.slice(0, 40)).toBeLessThan(500);
  }
  for (const slug of ["x'%20OR%201=1--", '%27%3B%20DROP%20TABLE%20event%3B--', 'a'.repeat(5_000), '..%2F..%2Fetc%2Fpasswd', '%00', '%C0%AE%C0%AE',
    'dem-nhac-mua-ha%27', '%C4%91%C3%AAm', 'DEM-NHAC-MUA-HA', '-', 'dem--nhac']) {
    const r = await req('GET', `${EDGE_URL}/v1/events/${slug}`);
    expect([400, 404], `/v1/events/${slug.slice(0, 40)} → ${r.status}`).toContain(r.status);
  }
  for (const q of ["status=' OR 1=1--", 'status=ON_SALE&status=DRAFT', `status=${'x'.repeat(3_000)}`, 'status=%00']) {
    const r = await req('GET', `${EDGE_URL}/v1/events?${q}`);
    expect(r.status, q.slice(0, 40)).toBeLessThan(500);
    if (r.status === 200) expect(JSON.stringify(r.body)).not.toContain('DRAFT');
  }
  for (const p of ["/x'%20OR%201=1--", `/${'a'.repeat(3_000)}`, '/00000000-0000-0000-0000-000000000000', '/%00']) {
    for (const sfx of ['', '/live', '/flags', '/report']) {
      const r = await admin('GET', `${p}${sfx}`);
      expect([400, 404], `admin GET ${p.slice(0, 30)}${sfx} → ${r.status} ${r.text.slice(0, 100)}`).toContain(r.status);
    }
  }
  expect(await counts()).toEqual(before); // nothing above wrote a row
  // openSession adds a session and its probe buyer (POST /dev/token upserts the customer row the checkout needs):
  // take the counts again after it, so the admin calls below are checked to write nothing either
  const s = await openSession();
  const mid = (await counts())!;
  expect(mid[0]).toBe(before[0]);
  expect(mid[1]).toBe(String(Number(before[1]) + 1)); // the probe buyer's customer row, exactly one
  for (const body of [{ customerIds: ["' OR 1=1--"], reason: 'x' }, { customerIds: 'x', reason: 'x' }, { customerIds: [randomUUID()], reason: 'r'.repeat(10_000) }]) {
    const r = await admin('POST', `/${s.id}/revoke`, body);
    expect(r.status, JSON.stringify(body).slice(0, 60)).toBeLessThan(500);
  }
  expect((await admin('GET', `/${s.id}/flags?rule=${encodeURIComponent("' OR '1'='1")}`)).status).toBeLessThan(500);
  expect(mid[2]).toBe(String(Number(before[2]) + 1)); // the one session openSession made
  expect(await counts()).toEqual(mid);
});

test('SEC-19b X-Device-Hash: SQL-ish, oversized and invalid UTF-8 values → no 500, stored literally, the ticket batch is not poisoned', async () => {
  const s = await openSession();
  const cases: [string, string, (stored: string | null) => void][] = [
    ['sql', "x'); DROP TABLE waiting_room_ticket;--", (v) => expect(v).toBe("x'); DROP TABLE waiting_room_ticket;--")],
    ['invalid utf-8 (FF FE C3 28)', 'ÿþÃ(', (v) => expect(v).toBe('ÿþÃ(')], // latin1-decoded
    ['lone continuation bytes', '\u0080\u0081abc¿', (v) => expect(v).toBe('\u0080\u0081abc¿')],
    ['6 KB', 'd'.repeat(6_000), (v) => expect(v).toBe('d'.repeat(128))],
    ['whitespace only', ' \t ', (v) => expect(v).toBeNull()],
    ['json', '{"a":[1,2]}', (v) => expect(v).toBe('{"a":[1,2]}')],
  ];
  const buyers = await Promise.all(cases.map(async ([what, value]) => {
    const { token, cid } = await devToken();
    const r = await join(token, { turnstileToken: 'pass' }, { 'x-device-hash': value });
    expect(r.status, `${what}: ${r.text}`).toBe(200);
    return cid;
  }));
  // honest buyers joining in the same writer batch
  const honest = await Promise.all(Array.from({ length: 5 }, async () => (await joined()).cid));
  const ids = [...buyers, ...honest].map((c) => `'${c}'`).join(',');
  await expect.poll(async () => (await psql(`SELECT count(*) FROM waitingroom.waiting_room_ticket WHERE session_id = '${s.id}' AND customer_id IN (${ids})`, 'waitingroom'))[0]![0],
    { timeout: 20_000, intervals: [500] }).toBe(String(buyers.length + honest.length));
  for (let i = 0; i < cases.length; i++) {
    const row = (await psql(`SELECT coalesce(encode(convert_to(device_hash,'UTF8'),'hex'),'<null>') FROM waitingroom.waiting_room_ticket WHERE session_id = '${s.id}' AND customer_id = '${buyers[i]}'`, 'waitingroom'))[0]![0]!;
    cases[i]![2](row === '<null>' ? null : Buffer.from(row, 'hex').toString('utf8'));
  }
  // a header value nginx itself refuses (> 8 KB line) is a 4xx, not a 5xx
  const big = await join((await devToken()).token, { turnstileToken: 'pass' }, { 'x-device-hash': 'e'.repeat(10_000) });
  expect(big.status).toBeGreaterThanOrEqual(400);
  expect(big.status).toBeLessThan(500);
});

test('SEC-19c request bodies on the queue: oversized, malformed, wrong types → 4xx, never 500', async () => {
  await openSession();
  const { token } = await devToken();
  const bodies: [string, string, string][] = [
    ['huge', 'application/json', `{"turnstileToken":"${'x'.repeat(2_000_000)}"}`],
    ['invalid json', 'application/json', '{"turnstileToken":'],
    ['two values', 'application/json', '{} {}'],
    ['xml', 'application/xml', '<join/>'],
    ['array', 'application/json', '[1,2,3]'],
    ['deep nesting', 'application/json', `${'['.repeat(5_000)}${']'.repeat(5_000)}`],
    ['nul in token', 'application/json', '{"turnstileToken":"pa\\u0000ss"}'],
  ];
  for (const [what, ct, raw] of bodies) {
    for (const path of ['/wr/v1/join', '/wr/v1/redeem']) {
      const r = await req('POST', `${EDGE_URL}${path}`, { bearer: token, raw, headers: { 'content-type': ct }, timeoutMs: 60_000 });
      expect(r.status, `${path} ${what}: ${r.text.slice(0, 120)}`).toBeGreaterThanOrEqual(400);
      expect(r.status, `${path} ${what}`).toBeLessThan(500);
    }
  }
  expect((await join(token)).status).toBe(200); // the buyer still gets in
});

test('SEC-19d NUL byte in an OTP email destination → 4xx, never 500', async () => {
  // Was bug SEC-B1 (fixed: identity.NormalizeDestination refuses control characters and invalid UTF-8 before
  // any rate limit or write): U+0000 in the address failed the PG INSERT (22021) → 500, after a limit hit.
  await clearOtpIpLimit();
  for (const d of ['a@b\u0000.com', 'a@b.com\u0000', 'a\u0000b@c.com', 'a\u0001b@c.com']) {
    const r = await otpRequest(d, 'email');
    expect(r.status, `${JSON.stringify(d)}: ${r.text}`).toBe(400);
  }
});

test('SEC-19e NUL byte in an admin message → 400, never 500', async () => {
  // Was bug SEC-B2 (fixed: internal/wr/admin refuses U+0000 / invalid UTF-8 in every free-text field and
  // flag filter): the INSERT into waiting_room_session failed in Postgres (22021) → 500 INTERNAL.
  await endLiveSessions();
  const now = Date.now();
  for (const body of [{ messageVi: 'a\u0000b' }, { messageEn: '\u0000' }]) {
    const r = await admin('POST', '', { opensAt: now + 600_000, prequeueAt: now + 300_000, ...body });
    expect(r.status, r.text).toBe(400);
  }
});


test('SEC-19f long multi-byte User-Agent on otp/request and otp/verify → no 500', async () => {
  // round 4 I3: clip cut the User-Agent at byte 512 mid-rune → invalid UTF-8 → 22021 → 500
  await clearOtpIpLimit();
  const ua = 'a'.repeat(511) + 'é'.repeat(60);
  const dest = freshEmail();
  const rq = await otpRequest(dest, 'email', { 'user-agent': ua });
  expect(rq.status, rq.text).toBe(200);
  const { challengeId, code } = await lastCode(dest);
  const v = await otpVerify(challengeId, code, { 'user-agent': ua });
  expect(v.status, v.text).toBe(200);
});

const CUSTOMERS = `${QUEUE_URL}/admin/v1/waiting-room/customers`;
const staffJSON = { 'x-dev-staff': STAFF };

test('SEC-20 a blocked customer is stopped at once with no session running: orders, OTP login, refresh, join; unblock restores', async () => {
  test.setTimeout(120_000);
  await endLiveSessions();
  await clearOtpIpLimit();
  const login = await otpLogin(freshPhone()); // SMS: phone_verified, so join reaches the block check
  // no waiting-room session: the guard does not gate (once its 1 s state cache sees OFF), the order goes through
  await expect.poll(async () => (await order(login.accessToken)).status, { timeout: 10_000, intervals: [500] }).toBe(201);

  const b = await admin('POST', `/${login.customerId}/block`, { reason: 'SEC-20 fraud' }, staffJSON, CUSTOMERS);
  expect(b.status, b.text).toBe(200);
  expect(b.body.locked).toBe(true);
  expect(b.body.sessionId, 'no session was running: only the global marker and PG').toBeNull();

  // the still-valid access token (blocked=false, up to 15 min left) is refused at the api within the 1 s cache
  await expect.poll(async () => (await order(login.accessToken)).status, { timeout: 5_000, intervals: [250] }).toBe(403);
  expectErr(await order(login.accessToken), 403, 'ACCOUNT_BLOCKED', 'orders');
  // round 5 I5: the Redis marker is lost (failover / FLUSHALL): PG stays the source of truth, still refused
  await redisDelPattern('id:blocked:*');
  for (let i = 0; i < 6; i++) {
    expectErr(await order(login.accessToken), 403, 'ACCOUNT_BLOCKED', `orders after the marker loss #${i}`);
    await sleep(500);
  }
  // no refresh (identity sessions revoked), no new login (403 ACCOUNT_LOCKED, no token)
  expect((await refresh(login.rt)).status).toBe(401);
  await clearDestinationLimits(login.destination, ['d60s']);
  const rq = await otpRequest(login.destination);
  expect(rq.status, rq.text).toBe(200);
  const { challengeId, code } = await lastCode(login.destination);
  const v = await otpVerify(challengeId, code);
  expectErr(v, 403, 'ACCOUNT_LOCKED', 'otp verify');
  expect(v.body?.accessToken).toBeUndefined();
  expect(setRefreshCookie(v)).toBeNull();
  // a session opened later: the queue reads the same marker (no rvc was ever written for it)
  await openSession();
  expectErr(await join(login.accessToken), 403, 'ACCOUNT_BLOCKED', 'join');

  // reversible: unblock (audited) → login works again
  const u = await admin('POST', `/${login.customerId}/unblock`, { reason: 'SEC-20 appeal' }, staffJSON, CUSTOMERS);
  expect(u.status, u.text).toBe(200);
  expect(u.body.locked).toBe(false);
  await clearDestinationLimits(login.destination, ['d60s']);
  const again = await otpLogin(login.destination);
  expect(again.accessToken).toBeTruthy();
  const audits = await psql(`SELECT action FROM identity.audit_log WHERE target = '${login.customerId}' ORDER BY created_at`, 'identity');
  expect(audits.map((r) => r[0])).toEqual(['CUSTOMER_BLOCK', 'CUSTOMER_UNBLOCK']);
  await endLiveSessions();
});

test('SEC-20b admin writes take application/json only (415 for text/plain and forms, nothing written)', async () => {
  const login = await devToken();
  for (const ct of ['text/plain', 'application/x-www-form-urlencoded']) {
    const r = await req('POST', `${CUSTOMERS}/${login.cid}/block`, { raw: '{"reason":"csrf"}', headers: { ...staffJSON, 'content-type': ct } });
    expectErr(r, 415, 'UNSUPPORTED_MEDIA_TYPE', ct);
  }
});

test('SEC-21 the buyer edge (:8080) serves neither the backoffice nor /v1/admin/*; the backoffice listener (:8081) serves only those', async () => {
  const BACKOFFICE = ADMIN_URL.replace('//localhost', '//127.0.0.1');
  for (const path of ['/v1/admin/events', '/v1/admin/catalog/options', '/backoffice/', '/backoffice/index.html']) {
    const r = await req('GET', `${EDGE_URL}${path}`, { headers: staffJSON });
    expect(r.status, `${EDGE_URL}${path}`).toBe(404);
  }
  expect((await req('POST', `${EDGE_URL}/v1/admin/events`, { json: { slug: 'x' }, headers: staffJSON })).status).toBe(404);
  // the backoffice listener: the SPA with a strict CSP, the admin api, nothing else
  const spa = await fetch(`${BACKOFFICE}/backoffice/`);
  expect(spa.status).toBe(200);
  expect(spa.headers.get('content-security-policy')).toContain("frame-ancestors 'none'");
  expect(spa.headers.get('content-security-policy')).not.toContain('unsafe-inline');
  expect((await req('GET', `${BACKOFFICE}/v1/admin/events`, { headers: staffJSON })).status).toBe(200);
  expect((await req('GET', `${BACKOFFICE}/v1/admin/events`)).status).toBe(401);
  expect((await req('GET', `${BACKOFFICE}/v1/events`)).status).toBe(404);
  expect((await req('GET', `${BACKOFFICE}/wr/v1/status`)).status).toBe(404);
});
