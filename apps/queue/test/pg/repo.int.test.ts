import { randomUUID } from 'node:crypto';
import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { WrRepo } from '../../src/pg/repo.js';
import type { TicketRow } from '../../src/pg/types.js';
import { seedSession, startPgCtx, stopPgCtx, ticket, truncateAll, type PgCtx } from './helpers.js';

let ctx: PgCtx;
let repo: WrRepo;
let sid: string;

beforeAll(async () => {
  ctx = await startPgCtx();
  repo = new WrRepo(ctx.pool);
}, 180_000);
afterAll(() => stopPgCtx(ctx));
beforeEach(async () => {
  await truncateAll(ctx.pool);
  sid = await seedSession(ctx.pool);
});

const issued = async () =>
  Number((await ctx.pool.query('SELECT issued_ceiling FROM waiting_room_session WHERE id=$1', [sid])).rows[0].issued_ceiling);

describe('session', () => {
  it('liveSession returns the non-ended session and maps columns', async () => {
    const s = await repo.liveSession();
    expect(s?.id).toBe(sid);
    expect(s?.state).toBe('ACTIVE');
    expect(s?.rate).toBe(70);
    expect(s?.issuedCeiling).toBe(0);
    expect(s?.opensAt).toBeInstanceOf(Date);
    expect(await repo.liveSession('other')).toBeNull();
    await repo.updateSessionState(sid, 'ENDED', ['SCHEDULED', 'PREQUEUE', 'OPENING', 'ACTIVE', 'PAUSED', 'DRAINING']);
    expect(await repo.liveSession()).toBeNull();
  });

  it('setHardPause writes hard_pause and bumps updated_at', async () => {
    const before = (await repo.liveSession())!.updatedAt.getTime();
    await new Promise((r) => setTimeout(r, 5));
    await repo.setHardPause(sid, true);
    const s = (await repo.liveSession())!;
    expect(s.hardPause).toBe(true);
    expect(s.updatedAt.getTime()).toBeGreaterThan(before);
    await repo.setHardPause(sid, false);
    expect((await repo.liveSession())!.hardPause).toBe(false);
  });

  it('raiseCeiling never decreases', async () => {
    await repo.raiseCeiling(sid, 100);
    await repo.raiseCeiling(sid, 40);
    expect(await issued()).toBe(100);
    await repo.raiseCeiling(sid, 150);
    expect(await issued()).toBe(150);
    expect((await repo.liveSession())?.issuedCeiling).toBe(150);
  });
});

describe('tickets', () => {
  it('upsertTicketsSync is idempotent and keeps latest status', async () => {
    const t0 = Date.now();
    const a = ticket({ status: 'WAITING', updatedAt: new Date(t0) });
    await repo.upsertTicketsSync(sid, [a]);
    await repo.upsertTicketsSync(sid, [a]);
    const newer: TicketRow = { ...a, status: 'ADMITTED', firstTryAtClock: 5000, updatedAt: new Date(t0 + 1000) };
    await repo.upsertTicketsSync(sid, [newer]);
    // a late flush of the older state must not overwrite
    await repo.upsertTicketsSync(sid, [a]);
    const got = await repo.ticket(sid, a.customerId);
    expect(got?.status).toBe('ADMITTED');
    expect(got?.firstTryAtClock).toBe(5000);
    expect(typeof got?.seq).toBe('number');
    const n = await ctx.pool.query('SELECT count(*)::int AS n FROM waiting_room_ticket');
    expect(n.rows[0].n).toBe(1);
  });

  it('upsertTicketsSync never turns a numbered row back into a PRE/null-seq row, even if newer', async () => {
    const t0 = Date.now();
    const pre = ticket({ status: 'PRE', seq: null, updatedAt: new Date(t0) });
    await repo.upsertTicketsSync(sid, [pre]);
    expect(await repo.assignOpenSeqs(sid, [{ cid: pre.customerId, seq: 7 }], new Date(t0 + 1000)))
      .toEqual(new Set([pre.customerId]));
    // the writer flushes a PRE snapshot taken after the opening's write
    await repo.upsertTicketsSync(sid, [{ ...pre, updatedAt: new Date(t0 + 5000) }]);
    expect(await repo.ticket(sid, pre.customerId)).toMatchObject({ status: 'WAITING', seq: 7 });
    // a numbered update still goes through
    await repo.upsertTicketsSync(sid, [{ ...pre, status: 'ABANDONED', seq: 7, updatedAt: new Date(t0 + 6000) }]);
    expect(await repo.ticket(sid, pre.customerId)).toMatchObject({ status: 'ABANDONED', seq: 7 });
  });

  it('upsertTicketsSync accepts a newer non-PRE row without seq over a numbered one (left before Redis got the seq)', async () => {
    const t0 = Date.now();
    const pre = ticket({ status: 'PRE', seq: null, updatedAt: new Date(t0) });
    await repo.upsertTicketsSync(sid, [pre]);
    await repo.assignOpenSeqs(sid, [{ cid: pre.customerId, seq: 9 }], new Date(t0 + 1000));
    await repo.upsertTicketsSync(sid, [{ ...pre, status: 'ABANDONED', seq: null, updatedAt: new Date(t0 + 2000) }]);
    expect(await repo.ticket(sid, pre.customerId)).toMatchObject({ status: 'ABANDONED', seq: null });
  });

  it('assignOpenSeqs on a lagging clock still reports a row it already numbered with the same seq', async () => {
    const t0 = Date.now();
    const pre = ticket({ status: 'PRE', seq: null, updatedAt: new Date(t0) });
    await repo.upsertTicketsSync(sid, [pre]);
    await repo.assignOpenSeqs(sid, [{ cid: pre.customerId, seq: 4 }], new Date(t0 + 5000));
    // rerun on another instance whose clock is 4 s behind
    expect(await repo.assignOpenSeqs(sid, [{ cid: pre.customerId, seq: 4 }], new Date(t0 + 1000)))
      .toEqual(new Set([pre.customerId]));
    expect(await repo.assignOpenSeqs(sid, [{ cid: pre.customerId, seq: 5 }], new Date(t0 + 1000))).toEqual(new Set());
  });

  it('S2: revertTickets never overwrites a newer flushed row nor moves updated_at back', async () => {
    const t0 = Date.now();
    const pre = ticket({ status: 'PRE', seq: null, updatedAt: new Date(t0) });
    await repo.upsertTicketsSync(sid, [pre]);
    await repo.assignOpenSeqs(sid, [{ cid: pre.customerId, seq: 3 }], new Date(t0 + 1000));
    // the writer flushed a newer state (ADMITTED at t0+5s) before the opening's revert (stamped t0+2s) ran
    await repo.upsertTicketsSync(sid, [{ ...pre, status: 'ADMITTED', seq: 3, updatedAt: new Date(t0 + 5000) }]);
    await repo.revertTickets(sid, [{ cid: pre.customerId, status: 'ABANDONED', seq: 3 }], new Date(t0 + 2000));
    const got = await repo.ticket(sid, pre.customerId);
    expect(got).toMatchObject({ status: 'ADMITTED', seq: 3 });
    expect(got!.updatedAt.getTime()).toBe(t0 + 5000);
    // a revert newer than the row still applies
    await repo.revertTickets(sid, [{ cid: pre.customerId, status: 'ABANDONED', seq: 3 }], new Date(t0 + 6000));
    expect(await repo.ticket(sid, pre.customerId)).toMatchObject({ status: 'ABANDONED', seq: 3 });
  });

  it('assignOpenSeqs returns only the rows it wrote; revertTickets restores the Redis status', async () => {
    const t0 = Date.now();
    const left = ticket({ status: 'ABANDONED', seq: null, updatedAt: new Date(t0 + 10_000) }); // newer than the opening
    const waiting = ticket({ status: 'PRE', seq: null, updatedAt: new Date(t0) });
    await repo.upsertTicketsSync(sid, [left, waiting]);
    const fresh = randomUUID(); // not flushed by the writer yet
    const got = await repo.assignOpenSeqs(sid,
      [{ cid: left.customerId, seq: 1 }, { cid: waiting.customerId, seq: 2 }, { cid: fresh, seq: 3 }], new Date(t0 + 1000));
    expect(got).toEqual(new Set([waiting.customerId, fresh]));
    expect(await repo.ticket(sid, left.customerId)).toMatchObject({ status: 'ABANDONED', seq: null });
    expect(await repo.seqsInRange(sid, 1, 3)).toHaveLength(2);
    await repo.revertTickets(sid, [{ cid: fresh, status: 'ABANDONED', seq: null }], new Date(t0 + 2000));
    expect(await repo.ticket(sid, fresh)).toMatchObject({ status: 'ABANDONED', seq: null });
  });

  it('stores null seq, ip and device hash and reads them back', async () => {
    const a = ticket({ seq: null, clientIp: '10.1.2.3', deviceHash: 'dh' });
    await repo.upsertTicketsSync(sid, [a]);
    const got = await repo.ticket(sid, a.customerId);
    expect(got).toMatchObject({ seq: null, clientIp: '10.1.2.3', deviceHash: 'dh' });
    expect(await repo.ticket(sid, randomUUID())).toBeNull();
    await repo.upsertTicketsSync(sid, []);
  });

  it('ticketsForRestore streams in batches of 5000', async () => {
    const rows = Array.from({ length: 5200 }, (_, i) => ticket({ seq: i + 1 }));
    await repo.upsertTicketsSync(sid, rows);
    const sizes: number[] = [];
    let total = 0;
    for await (const b of repo.ticketsForRestore(sid)) {
      sizes.push(b.length);
      total += b.length;
    }
    expect(sizes).toEqual([5000, 200]);
    expect(total).toBe(5200);
  });
});

describe('open batch', () => {
  it('reserveOpenBatch twice returns the same base/seed', async () => {
    const seed1 = Buffer.from('aa'.repeat(16), 'hex');
    const seed2 = Buffer.from('bb'.repeat(16), 'hex');
    const r1 = await repo.reserveOpenBatch({ sessionId: sid, batchNo: 1, baseSeq: 100, size: 50, seed: seed1, status: 'RESERVED' });
    const r2 = await repo.reserveOpenBatch({ sessionId: sid, batchNo: 1, baseSeq: 999, size: 7, seed: seed2, status: 'RESERVED' });
    expect(r1.baseSeq).toBe(100);
    expect(r2).toEqual(r1);
    expect(r2.seed.equals(seed1)).toBe(true);
    expect(await repo.openBatch(sid)).toEqual(r1);
    await repo.markOpenBatchAssigned(sid, 1);
    expect((await repo.openBatch(sid))?.status).toBe('ASSIGNED');
  });

  it('openBatch is null when none exist and returns the latest batch_no otherwise', async () => {
    expect(await repo.openBatch(sid)).toBeNull();
    const seed = Buffer.alloc(16, 1);
    await repo.reserveOpenBatch({ sessionId: sid, batchNo: 1, baseSeq: 0, size: 5, seed, status: 'ASSIGNED' });
    await repo.reserveOpenBatch({ sessionId: sid, batchNo: 2, baseSeq: 5, size: 5, seed, status: 'RESERVED' });
    expect((await repo.openBatch(sid))?.batchNo).toBe(2);
  });
});

describe('admissions, revocations, serving log, audit', () => {
  const adm = (over = {}) => ({
    jti: randomUUID(), sessionId: sid, customerId: randomUUID(), seq: 3, kid: 'k1', token: 'jwt',
    redeemedAt: new Date(), expiresAt: new Date(Date.now() + 60_000), holdsUsed: 0,
    releasedAt: null, revokedAt: null, ...over,
  });

  it('insertAdmission, activeAdmissions filters expired/released/revoked, syncHoldsUsed, markReleased', async () => {
    const live = adm();
    const expired = adm({ seq: 4, expiresAt: new Date(Date.now() - 1000) });
    const revoked = adm({ seq: 5, revokedAt: new Date() });
    for (const a of [live, expired, revoked]) await repo.insertAdmission(a);
    let act = await repo.activeAdmissions(sid, new Date());
    expect(act.map((a) => a.jti)).toEqual([live.jti]);
    expect(act[0]).toMatchObject({ seq: 3, kid: 'k1', holdsUsed: 0 });
    await repo.syncHoldsUsed([{ jti: live.jti, holdsUsed: 4 }]);
    await repo.syncHoldsUsed([]);
    act = await repo.activeAdmissions(sid, new Date());
    expect(act[0]!.holdsUsed).toBe(4);
    await repo.markReleased(live.jti);
    expect(await repo.activeAdmissions(sid, new Date())).toEqual([]);
  });

  it('S4: activeAdmissionHolds reads only customer_id, jti and holds_used of the live admissions', async () => {
    const live = adm({ holdsUsed: 2 });
    await repo.insertAdmission(live);
    await repo.insertAdmission(adm({ seq: 4, expiresAt: new Date(Date.now() - 1000) }));
    expect(await repo.activeAdmissionHolds(sid, new Date()))
      .toEqual([{ customerId: live.customerId, jti: live.jti, holdsUsed: 2 }]);
  });

  it('revoke marks admissions and records revocations', async () => {
    const a = adm();
    await repo.insertAdmission(a);
    const by = randomUUID();
    await repo.revoke(sid, [a.customerId, randomUUID()], 'bot', by);
    await repo.revoke(sid, [a.customerId], 'again', by); // idempotent
    expect((await repo.revokedCustomers(sid)).size).toBe(2);
    expect((await repo.revokedCustomers(sid)).has(a.customerId)).toBe(true);
    expect(await repo.activeAdmissions(sid, new Date())).toEqual([]);
    await repo.revoke(sid, [], 'x', by);
  });

  it('serving log append/query/latest', async () => {
    expect(await repo.latestServing(sid)).toBeNull();
    await repo.appendServingLog({ sessionId: sid, activeClockMs: 1000, serving: 10, issued: 20 });
    await repo.appendServingLog({ sessionId: sid, activeClockMs: 2000, serving: 30, issued: 40 });
    await repo.appendServingLog({ sessionId: sid, activeClockMs: 2000, serving: 30, issued: 40 });
    expect(await repo.servingLog(sid, 1500)).toEqual([{ activeClockMs: 2000, serving: 30 }]);
    expect(await repo.servingLog(sid, 0)).toHaveLength(2);
    expect(await repo.latestServing(sid)).toEqual({ serving: 30, issued: 40, activeClockMs: 2000 });
  });

  it('audit inserts a row', async () => {
    const actor = randomUUID();
    await repo.audit(actor, 'wr.pause', `session:${sid}`, { why: 'test' });
    const r = await ctx.pool.query('SELECT * FROM audit_log');
    expect(r.rows).toHaveLength(1);
    expect(r.rows[0]).toMatchObject({ actor, action: 'wr.pause', details: { why: 'test' } });
  });
});

describe('createSession (dev:seed-session)', () => {
  it('creates a SCHEDULED session with the next epoch; refuses a second live one', async () => {
    const prevEpoch = (await repo.liveSession())!.epoch;
    await expect(repo.createSession({ prequeueAt: new Date(), opensAt: new Date(), rate: 70, createdBy: randomUUID() }))
      .rejects.toThrow();
    await repo.updateSessionState(sid, 'ENDED', ['SCHEDULED', 'PREQUEUE', 'OPENING', 'ACTIVE', 'PAUSED', 'DRAINING']);
    const opensAt = new Date(Date.now() + 120_000);
    const s = await repo.createSession({ prequeueAt: new Date(Date.now() - 60_000), opensAt, rate: 50, createdBy: randomUUID() });
    expect(s).toMatchObject({ state: 'SCHEDULED', queueId: 'main', epoch: prevEpoch + 1, rate: 50, opensAt });
    expect((await repo.liveSession())?.id).toBe(s.id);
  });
});
