import { describe, expect, it } from 'vitest';
import { ApiError, NetworkError } from '../src/api.js';
import { memStore } from '../src/store.js';
import { Clock, Syncer, TicketIndex, type ApiLike } from '../src/sync.js';
import type { OutScan, TicketRec } from '../src/types.js';
import { SHOW, gateA, ticket, tid } from './fixture.js';

type Handler = (method: string, target: string, body?: unknown) => { status?: number; json?: unknown } | Promise<{ status?: number; json?: unknown }>;

function fakeApi(handler: Handler): ApiLike & { calls: { method: string; target: string; body?: unknown }[] } {
  const calls: { method: string; target: string; body?: unknown }[] = [];
  return {
    calls,
    async request(method, target, body) {
      calls.push({ method, target, body });
      const a = await handler(method, target, body);
      const status = a.status ?? 200;
      if (status >= 400) throw new ApiError(status, (a.json as { error?: { code?: string } })?.error?.code ?? 'ERR', 'x');
      return { status, json: a.json };
    },
  } as ApiLike & { calls: { method: string; target: string; body?: unknown }[] };
}

const wire = (t: TicketRec) => ({ ...t });
const bootstrapAnswer = (tickets: TicketRec[], syncSeq = 100) => ({
  show: { id: SHOW }, gate: gateA, gates: [gateA], keys: [{ kid: 1, publicKey: 'AAAA', status: 'ACTIVE' }, { kid: 2, publicKey: 'BBBB', status: 'REVOKED' }],
  tickets: tickets.map(wire), syncSeq, serverTime: new Date(1_700_000_000_000 + 5_000).toISOString(),
});

function scan(n: number, over: Partial<OutScan> = {}): OutScan {
  return {
    id: `0192a000-0000-7000-8000-${String(n).padStart(12, '0')}`, ticketId: tid(n), ticketVersion: 1, rawHash: 'ab'.repeat(32), method: 'QR', direction: 'IN',
    deviceResult: 'OK', scannedAt: new Date(1_700_000_000_000 + n).toISOString(), clockOffsetMs: 0, wasOffline: false, operatorLabel: null, gateId: gateA.id, ...over,
  };
}

async function rig(handler: Handler, nowMs = 1_700_000_000_000) {
  const store = memStore();
  const index = new TicketIndex();
  const clock = new Clock(() => nowMs);
  const api = fakeApi(handler);
  const events: string[] = [];
  let revoked = 0;
  const pendingRevoked: number[] = [];
  const s = new Syncer({ api, store, index, clock, appVersion: '1.0.0', battery: async () => 77, onRevoked: () => { revoked++; },
    onRevokedPending: (n) => { pendingRevoked.push(n); }, onChange: (e) => events.push(e) });
  return { store, index, clock, api, s, events, revoked: () => revoked, pendingRevoked };
}

describe('bootstrap', () => {
  it('stores every ticket, the keys, the gates, syncSeq and the clock offset; no PII fields are kept', async () => {
    const tickets = [ticket(1), ticket(2, { status: 'VOID' }), ticket(3, { status: 'CHECKED_IN', checkedInAt: '2026-12-02T10:00:00Z', checkedInGateName: 'Cổng B', checkedInDeviceLabel: 'A-02' })];
    const r = await rig(() => ({ json: { ...bootstrapAnswer(tickets), tickets: tickets.map((t) => ({ ...t, buyerEmail: 'x@y.z', name: 'N' })) } }));
    await r.s.bootstrap();
    expect(r.api.calls[0]).toMatchObject({ method: 'GET', target: '/v1/checkin/bootstrap' });
    expect((await r.store.allTickets()).map((t) => t.id).sort()).toEqual(tickets.map((t) => t.id).sort());
    expect(JSON.stringify(await r.store.allTickets())).not.toMatch(/x@y\.z|buyerEmail|"name"/);
    expect(r.index.byId(tid(3))?.checkedInGateName).toBe('Cổng B');
    expect(r.index.byCode(tickets[0]!.code)?.id).toBe(tid(1));
    expect(await r.store.getMeta('syncSeq')).toBe(100);
    expect((await r.store.getKeys()).map((k) => [k.kid, k.status])).toEqual([[1, 'ACTIVE'], [2, 'REVOKED']]);
    expect(await r.store.getMeta('gates')).toEqual([gateA]);
    // the server clock was 5 s ahead of the (instant) request: the device learns the offset
    expect(r.clock.offsetMs).toBe(5000);
    expect(await r.store.getMeta('offsetMs')).toBe(5000);
  });
});

describe('delta sync', () => {
  it('echoes the opaque syncSeq, overwrites tickets by id (also repeats), stores the new cursor', async () => {
    let n = 0;
    const r = await rig((_m, target) => {
      n++;
      if (target === '/v1/checkin/bootstrap') return { json: bootstrapAnswer([ticket(1), ticket(2)], 777) };
      return { json: { gate: gateA, gates: [gateA], keys: [], tickets: [wire(ticket(1, { status: 'VOID' })), wire(ticket(1, { status: 'VOID' }))], deviceRevoked: false, syncSeq: 'opaque-9', serverTime: new Date(1_700_000_000_000).toISOString() } };
    });
    await r.s.bootstrap();
    expect(await r.s.syncOnce()).toBe(true);
    expect(r.api.calls[1]!.target).toBe('/v1/checkin/sync?since=777');
    expect(r.index.byId(tid(1))?.status).toBe('VOID');
    expect(r.index.byId(tid(2))?.status).toBe('VALID');
    expect(await r.store.getMeta('syncSeq')).toBe('opaque-9');
    await r.s.syncOnce();
    expect(r.api.calls[2]!.target).toBe('/v1/checkin/sync?since=opaque-9');
    expect(n).toBe(3);
    expect(r.s.state.lastSyncAt).toBe(1_700_000_000_000);
    expect(r.s.state.online).toBe(true);
  });

  it('a sync answer that still shows VALID never undoes a local check-in whose scan is not uploaded yet', async () => {
    const r = await rig((_m, target) => {
      if (target === '/v1/checkin/bootstrap') return { json: bootstrapAnswer([ticket(1)], 1) };
      if (target.startsWith('/v1/checkin/scans')) throw new NetworkError('down');
      return { json: { gate: gateA, gates: [gateA], keys: [], tickets: [wire(ticket(1))], deviceRevoked: false, syncSeq: 2, serverTime: new Date(1_700_000_000_000).toISOString() } };
    });
    await r.s.bootstrap();
    const checked = { ...ticket(1), status: 'CHECKED_IN' as const, checkedInAt: new Date(1_700_000_000_001).toISOString(), checkedInGateName: 'Cổng A', checkedInDeviceLabel: 'A-01' };
    await r.store.recordScan(scan(1), null, checked);
    r.index.put(checked);
    await r.s.syncOnce();
    expect(r.index.byId(tid(1))?.status).toBe('CHECKED_IN');
    expect((await r.store.allTickets()).find((t) => t.id === tid(1))?.status).toBe('CHECKED_IN');
    // but a VOID from the server wins (the ticket is gone), and another device's earlier check-in wins
    const voidApi = await rig((_m, target) => (target.startsWith('/v1/checkin/scans') ? { json: { results: [] } } : { json: { gate: gateA, gates: [gateA], keys: [], tickets: [wire(ticket(1, { status: 'VOID' }))], deviceRevoked: false, syncSeq: 3, serverTime: new Date(1_700_000_000_000).toISOString() } }));
    voidApi.index.put(checked);
    await voidApi.store.recordScan(scan(1), null, checked);
    await voidApi.s.syncOnce();
    expect(voidApi.index.byId(tid(1))?.status).toBe('VOID');
  });

  it('deviceRevoked, or 401 DEVICE_REVOKED, wipes the device and tells the app', async () => {
    const r = await rig((_m, target) => (target === '/v1/checkin/bootstrap' ? { json: bootstrapAnswer([ticket(1)]) } : { json: { gate: gateA, gates: [], keys: [], tickets: [], deviceRevoked: true, syncSeq: 5, serverTime: new Date(1_700_000_000_000).toISOString() } }));
    await r.s.bootstrap();
    await r.s.syncOnce();
    expect(r.revoked()).toBe(1);
    expect(await r.store.allTickets()).toEqual([]);
    expect(await r.store.getMeta('syncSeq')).toBeUndefined();

    const r2 = await rig((_m, target) => (target === '/v1/checkin/bootstrap' ? { json: bootstrapAnswer([ticket(1)]) } : { status: 401, json: { error: { code: 'DEVICE_REVOKED' } } }));
    await r2.s.bootstrap();
    await r2.s.syncOnce();
    expect(r2.revoked()).toBe(1);
    expect(await r2.store.allTickets()).toEqual([]);
  });

  it('a failed poll marks the device offline and keeps the data', async () => {
    let fail = false;
    const r = await rig((_m, target) => {
      if (fail) throw new NetworkError('down');
      return target === '/v1/checkin/bootstrap' ? { json: bootstrapAnswer([ticket(1)]) } : { json: { gate: gateA, gates: [gateA], keys: [], tickets: [], deviceRevoked: false, syncSeq: 6, serverTime: new Date(1_700_000_000_000).toISOString() } };
    });
    await r.s.bootstrap();
    await r.s.syncOnce();
    fail = true;
    expect(await r.s.syncOnce()).toBe(false);
    expect(r.s.state.online).toBe(false);
    expect(r.index.size).toBe(1);
  });
});

describe('scan upload', () => {
  const okAnswer = (ids: string[], over: Record<string, unknown> = {}) => ({ results: ids.map((id) => ({ id, serverResult: 'OK', conflict: false, ...(over[id] as object | undefined) })) });
  const deltaEmpty = { gate: gateA, gates: [gateA], keys: [], tickets: [], deviceRevoked: false, syncSeq: 1, serverTime: new Date(1_700_000_000_000).toISOString() };

  it('uploads the outbox oldest first in batches of at most 200 and clears what the server answered', async () => {
    const r = await rig((_m, target, body) => {
      if (target === '/v1/checkin/scans') return { json: okAnswer((body as { scans: OutScan[] }).scans.map((s) => s.id)) };
      return { json: deltaEmpty };
    });
    const all = Array.from({ length: 450 }, (_, i) => scan(i + 1));
    for (const s of [...all].reverse()) await r.store.recordScan(s, null, null); // stored in any order, sent in id order
    await r.s.upload();
    const posts = r.api.calls.filter((c) => c.target === '/v1/checkin/scans');
    expect(posts.map((p) => (p.body as { scans: unknown[] }).scans.length)).toEqual([200, 200, 50]);
    expect((posts[0]!.body as { scans: OutScan[] }).scans[0]!.id).toBe(all[0]!.id);
    expect((posts[2]!.body as { scans: OutScan[] }).scans[49]!.id).toBe(all[449]!.id);
    expect(await r.store.outbox()).toEqual([]);
    expect(r.s.state.pending).toBe(0);
  });

  it('REJECTED scans leave the outbox for the rejected list (never retried); conflicts are reported', async () => {
    const r = await rig((_m, target, body) => {
      if (target === '/v1/checkin/scans') {
        const ids = (body as { scans: OutScan[] }).scans.map((s) => s.id);
        return { json: { results: [{ id: ids[0], serverResult: 'REJECTED', conflict: false, reason: 'scannedAt must be RFC 3339 within the accepted window' }, { id: ids[1], serverResult: 'DUPLICATE', conflict: true }] } };
      }
      return { json: deltaEmpty };
    });
    await r.store.recordScan(scan(1), null, null);
    await r.store.recordScan(scan(2), null, null);
    await r.s.upload();
    expect(await r.store.outbox()).toEqual([]);
    const rej = await r.store.rejected();
    expect(rej).toHaveLength(1);
    expect(rej[0]).toMatchObject({ id: scan(1).id, reason: expect.stringContaining('scannedAt') });
    expect(r.s.state.conflicts.map((c) => c.ticketId)).toEqual([tid(2)]);
    await r.s.upload();
    expect(r.api.calls.filter((c) => c.target === '/v1/checkin/scans')).toHaveLength(1); // nothing left to send
  });

  it('a network failure keeps every scan in the outbox and marks offline', async () => {
    const r = await rig((_m, target) => { if (target === '/v1/checkin/scans') throw new NetworkError('down'); return { json: deltaEmpty }; });
    await r.store.recordScan(scan(1), null, null);
    await r.store.recordScan(scan(2), null, null);
    await r.s.upload();
    expect((await r.store.outbox()).map((s) => s.id)).toEqual([scan(1).id, scan(2).id]);
    expect(r.s.state.online).toBe(false);
    expect(r.s.state.pending).toBe(2);
  });

  it('an upload is followed by a delta sync in the same round (so other devices’ check-ins and the winner of a conflict arrive)', async () => {
    const r = await rig((_m, target, body) => (target === '/v1/checkin/scans' ? { json: okAnswer((body as { scans: OutScan[] }).scans.map((s) => s.id)) } : { json: deltaEmpty }));
    await r.store.recordScan(scan(1), null, null);
    await r.s.syncOnce();
    expect(r.api.calls.map((c) => c.target.split('?')[0])).toEqual(['/v1/checkin/scans', '/v1/checkin/sync']);
  });
});

describe('upload errors that are not "no network"', () => {
  const deltaEmpty = { gate: gateA, gates: [gateA], keys: [], tickets: [], deviceRevoked: false, syncSeq: 1, serverTime: new Date(1_700_000_000_000).toISOString() };

  it('a 400 batch is retried one scan at a time: the bad one is rejected, the others go through', async () => {
    const bad = scan(2).id;
    const r = await rig((_m, target, body) => {
      if (target !== '/v1/checkin/scans') return { json: deltaEmpty };
      const scans = (body as { scans: OutScan[] }).scans;
      if (scans.length > 1 || scans[0]!.id === bad) return { status: 400, json: { error: { code: 'VALIDATION_FAILED' } } };
      return { json: { results: [{ id: scans[0]!.id, serverResult: 'OK', conflict: false }] } };
    });
    for (const n of [1, 2, 3]) await r.store.recordScan(scan(n), null, null);
    await r.s.upload();
    expect(await r.store.outbox()).toEqual([]);
    expect((await r.store.rejected()).map((x) => [x.id, x.reason])).toEqual([[bad, 'VALIDATION_FAILED']]);
    expect(r.s.state.unsent).toBe(1);
  });

  it('a 500 backs off (no retry at the next 5 s tick), counts the scans as unsent, and recovers', async () => {
    let now = 1_700_000_000_000;
    let fail = true;
    const store = memStore();
    const index = new TicketIndex();
    const clock = new Clock(() => now);
    const api = fakeApi((_m, target, body) => {
      if (target !== '/v1/checkin/scans') return { json: deltaEmpty };
      if (fail) return { status: 500, json: { error: { code: 'INTERNAL' } } };
      return { json: { results: (body as { scans: OutScan[] }).scans.map((s) => ({ id: s.id, serverResult: 'OK', conflict: false })) } };
    });
    const s = new Syncer({ api, store, index, clock, appVersion: '1', onRevoked: () => {} });
    await store.recordScan(scan(1), null, null);
    await store.recordScan(scan(2), null, null);
    await s.upload();
    expect(api.calls.filter((c) => c.target === '/v1/checkin/scans')).toHaveLength(1);
    expect(s.state.unsent).toBe(2);
    now += 5_000;
    await s.upload();
    expect(api.calls.filter((c) => c.target === '/v1/checkin/scans')).toHaveLength(1); // still backing off
    now += 60_000;
    fail = false;
    await s.upload();
    expect(await store.outbox()).toEqual([]);
    expect(s.state.unsent).toBe(0);
  });
});

describe('offline after an error never rejects good scans', () => {
  const deltaEmpty = { gate: gateA, gates: [gateA], keys: [], tickets: [], deviceRevoked: false, syncSeq: 1, serverTime: new Date(1_700_000_000_000).toISOString() };

  it('batch 400, then the single calls lose the network: nothing rejected, everything stays in the outbox', async () => {
    let singles = 0;
    const r = await rig((_m, target, body) => {
      if (target !== '/v1/checkin/scans') return { json: deltaEmpty };
      if ((body as { scans: OutScan[] }).scans.length > 1) return { status: 400, json: { error: { code: 'VALIDATION_FAILED' } } };
      singles++;
      throw new NetworkError('down');
    });
    for (const n of [1, 2, 3]) await r.store.recordScan(scan(n), null, null);
    await r.s.upload();
    expect(singles).toBe(1);
    expect(await r.store.rejected()).toEqual([]);
    expect((await r.store.outbox()).map((s) => s.id)).toEqual([scan(1).id, scan(2).id, scan(3).id]);
    expect(r.s.state.unsent).toBe(0); // a dropped network is not a failure of the scans
  });

  it('an earlier heartbeat 400, then an upload with no network: nothing rejected, no false backoff', async () => {
    let offline = false;
    const r = await rig((_m, target) => {
      if (offline && target === '/v1/checkin/scans') throw new NetworkError('down');
      if (target === '/v1/checkin/heartbeat') return { status: 400, json: { error: { code: 'VALIDATION_FAILED' } } };
      return { json: deltaEmpty };
    });
    await r.s.heartbeat();
    offline = true;
    await r.store.recordScan(scan(1), null, null);
    await r.s.upload();
    expect(await r.store.rejected()).toEqual([]);
    expect(await r.store.outbox()).toHaveLength(1);
    expect(r.s.state.unsent).toBe(0);
    offline = false;
    await r.s.upload(); // no backoff was set by the offline failure: it is tried at once and (here) answered
    expect(r.api.calls.filter((c) => c.target === '/v1/checkin/scans')).toHaveLength(2);
  });

  it('rejected scans from before a reload count as unsent at boot', async () => {
    const r = await rig(() => ({ json: deltaEmpty }));
    await r.store.addRejected({ id: scan(1).id, at: 1, reason: 'x', code: null, scan: scan(1) });
    await r.s.loadUnsent();
    expect(r.s.state.unsent).toBe(1);
  });
});

describe('revoked with scans not uploaded yet (the server quarantines them)', () => {
  const revokedAnswer = { status: 401, json: { error: { code: 'DEVICE_REVOKED' } } };
  const sent = (r: Awaited<ReturnType<typeof rig>>) => r.api.calls.filter((c) => c.target === '/v1/checkin/scans')
    .flatMap((c) => (c.body as { scans: OutScan[] }).scans.map((x) => x.id));

  it('a revoked heartbeat hands the whole outbox over in batches of ≤ 200, then wipes', async () => {
    const r = await rig(() => revokedAnswer);
    const all = Array.from({ length: 250 }, (_, i) => scan(i + 1));
    for (const s of all) await r.store.recordScan(s, null, null);
    await r.store.putTickets([ticket(1)]);
    await r.s.heartbeat();
    const posts = r.api.calls.filter((c) => c.target === '/v1/checkin/scans');
    expect(posts.map((p) => (p.body as { scans: unknown[] }).scans.length)).toEqual([200, 50]);
    expect(sent(r)).toEqual(all.map((s) => s.id));
    expect(r.revoked()).toBe(1);
    expect(r.pendingRevoked).toEqual([]);
    expect(await r.store.outbox()).toEqual([]);
    expect(await r.store.allTickets()).toEqual([]);
  });

  it('revoked mid-upload: the batch the server took is quarantined, the rest follows; a dropped network keeps the rest and wipes nothing', async () => {
    let calls = 0;
    const r = await rig((_m, target, body) => {
      if (target !== '/v1/checkin/scans') return revokedAnswer;
      calls++;
      if (calls === 1) return { json: { results: (body as { scans: OutScan[] }).scans.map((x) => ({ id: x.id, serverResult: 'OK', conflict: false })) } };
      if (calls === 3) throw new NetworkError('down'); // the 2nd batch is quarantined (401), the 3rd call has no network
      return revokedAnswer;
    });
    const all = Array.from({ length: 450 }, (_, i) => scan(i + 1));
    for (const s of all) await r.store.recordScan(s, null, null);
    await r.store.putTickets([ticket(1)]);
    await r.s.syncOnce();
    // batch 1 accepted, batch 2 answered DEVICE_REVOKED (quarantined), batch 3 lost the network
    expect((await r.store.outbox()).map((s) => s.id)).toEqual(all.slice(400).map((s) => s.id));
    expect(r.revoked()).toBe(0);
    expect(r.pendingRevoked).toEqual([50]);
    expect(r.s.state.revokedUnsent).toBe(50);
    expect(await r.store.allTickets()).toHaveLength(1);
    expect(r.api.calls.some((c) => c.target.startsWith('/v1/checkin/sync'))).toBe(false);

    // nothing else runs while revoked: no delta, no heartbeat, no normal upload
    const before = r.api.calls.length;
    await r.s.syncOnce();
    await r.s.heartbeat();
    expect(r.api.calls.length).toBe(before);

    // the network is back: the retry hands the last 50 over, then wipes
    await r.s.revoke();
    expect(sent(r).slice(-50)).toEqual(all.slice(400).map((s) => s.id));
    expect(r.revoked()).toBe(1);
    expect(await r.store.outbox()).toEqual([]);
    expect(await r.store.allTickets()).toEqual([]);
    await r.s.revoke();
    expect(r.revoked()).toBe(1);
  });

  it('deviceRevoked in a delta with scans the server cannot take (5xx): blocking, nothing wiped', async () => {
    const r = await rig((_m, target) => {
      if (target === '/v1/checkin/scans') return { status: 503, json: { error: { code: 'SERVICE_UNAVAILABLE' } } };
      return { json: { gate: gateA, gates: [], keys: [], tickets: [], deviceRevoked: true, syncSeq: 5, serverTime: new Date(1_700_000_000_000).toISOString() } };
    });
    await r.store.recordScan(scan(1), null, null);
    await r.store.setMeta('syncSeq', 4);
    r.s.state.pending = 1;
    // the normal upload backs off on the 503, the delta says revoked: the hand-over also meets the 503
    await r.s.syncOnce();
    expect(r.revoked()).toBe(0);
    expect(r.pendingRevoked).toEqual([1]);
    expect(await r.store.outbox()).toHaveLength(1);
    expect(await r.store.getMeta('syncSeq')).toBe(4);
  });
});

describe('heartbeat', () => {
  it('sends battery, pending scans and the app version', async () => {
    const r = await rig(() => ({ json: { serverTime: new Date(1_700_000_000_000).toISOString(), deviceRevoked: false } }));
    await r.store.recordScan(scan(1), null, null);
    await r.s.heartbeat();
    expect(r.api.calls[0]).toMatchObject({ method: 'POST', target: '/v1/checkin/heartbeat', body: { battery: 77, pendingScans: 1, appVersion: '1.0.0' } });
  });
});

describe('Clock', () => {
  it('corrects the device clock with the server offset', () => {
    const c = new Clock(() => 1000);
    expect(c.now()).toBe(1000);
    c.offsetMs = 250;
    expect(c.now()).toBe(1250);
  });
});
