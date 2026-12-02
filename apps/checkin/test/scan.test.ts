import { describe, expect, it } from 'vitest';
import { Debounce, decide, decideManual, normalizeCode, uuidv7, type Ctx } from '../src/scan.js';
import type { GateRec, TicketRec } from '../src/types.js';
import { OTHER_SHOW, SHOW, TYPE_GA, TYPE_VIP, gateA, newKey, qrText, ticket, tid, type TestKey } from './fixture.js';

let key: TestKey;
let other: TestKey;
const setup = (async () => {
  key = await newKey(1);
  other = await newKey(1); // same kid, a different key: a forged signature
})();

function ctx(tickets: TicketRec[], over: Partial<Ctx> = {}): Ctx {
  return {
    showId: SHOW, gate: gateA, gates: [gateA], keys: new Map([[1, key.pub]]),
    byId: (id) => tickets.find((t) => t.id === id) ?? null,
    byCode: (c) => tickets.find((t) => t.code === c) ?? null,
    ...over,
  };
}

describe('decide: the ordered checks of spec 03 §4.5', () => {
  it('1. not DT1: / not parseable → VÉ KHÔNG HỢP LỆ "Không đọc được mã"', async () => {
    await setup;
    for (const text of ['', 'hello', 'DT1:!!!', 'DT1:ABC']) {
      const r = await decide(text, ctx([]));
      expect(r).toMatchObject({ kind: 'INVALID', title: 'VÉ KHÔNG HỢP LỆ', detail: 'Không đọc được mã', tone: 'red', deviceResult: 'MALFORMED', ticketId: null });
    }
  });

  it('2. wrong signature, unknown kid and revoked kid → "Vé giả hoặc đã bị thay thế"', async () => {
    await setup;
    const t = ticket(1);
    const forged = await qrText(other, { ticketId: t.id, showId: SHOW });
    expect(await decide(forged, ctx([t]))).toMatchObject({ kind: 'INVALID', title: 'VÉ KHÔNG HỢP LỆ', detail: 'Vé giả hoặc đã bị thay thế', deviceResult: 'INVALID_SIGNATURE' });
    const unknownKid = await qrText(key, { kid: 9, ticketId: t.id, showId: SHOW });
    expect(await decide(unknownKid, ctx([t]))).toMatchObject({ kind: 'INVALID', detail: 'Vé giả hoặc đã bị thay thế', deviceResult: 'KEY_REVOKED' });
    // a REVOKED kid is not in the keys map the device builds, however good the signature
    const good = await qrText(key, { ticketId: t.id, showId: SHOW });
    expect(await decide(good, ctx([t], { keys: new Map() }))).toMatchObject({ kind: 'INVALID', detail: 'Vé giả hoặc đã bị thay thế' });
  });

  it('3. another show → SAI SUẤT (orange), before the ticket lookup', async () => {
    await setup;
    const t = ticket(1);
    const r = await decide(await qrText(key, { ticketId: t.id, showId: OTHER_SHOW }), ctx([]));
    expect(r).toMatchObject({ kind: 'WRONG_SHOW', title: 'SAI SUẤT', tone: 'orange', deviceResult: 'WRONG_SHOW' });
  });

  it('4. unknown ticket: offline → "Không có trong danh sách"; online lookup finds it; lookup miss / failure → invalid', async () => {
    await setup;
    const t = ticket(1);
    const text = await qrText(key, { ticketId: t.id, showId: SHOW });
    expect(await decide(text, ctx([]))).toMatchObject({ kind: 'INVALID', detail: 'Không có trong danh sách', deviceResult: 'UNKNOWN_TICKET', ticketId: t.id });
    const asked: string[] = [];
    const found = await decide(text, ctx([], { fetchTicket: async (id) => { asked.push(id); return t; } }));
    expect(asked).toEqual([t.id]);
    expect(found).toMatchObject({ kind: 'OK', title: 'OK', tone: 'green', ticketId: t.id, fetched: true });
    expect(await decide(text, ctx([], { fetchTicket: async () => null }))).toMatchObject({ kind: 'INVALID', detail: 'Không có trong danh sách' });
    expect(await decide(text, ctx([], { fetchTicket: async () => { throw new Error('timeout'); } }))).toMatchObject({ kind: 'INVALID', detail: 'Không có trong danh sách' });
  });

  it('5. VOID, TRANSFERRED, stale version', async () => {
    await setup;
    const v = ticket(1, { status: 'VOID' });
    expect(await decide(await qrText(key, { ticketId: v.id, showId: SHOW }), ctx([v]))).toMatchObject({ kind: 'INVALID', detail: 'Vé đã huỷ', deviceResult: 'VOID', tone: 'red' });
    const tr = ticket(2, { status: 'TRANSFERRED' });
    expect(await decide(await qrText(key, { ticketId: tr.id, showId: SHOW }), ctx([tr]))).toMatchObject({ detail: 'Vé đã chuyển nhượng', deviceResult: 'TRANSFERRED' });
    const re = ticket(3, { version: 2 });
    expect(await decide(await qrText(key, { ticketId: re.id, showId: SHOW, version: 1 }), ctx([re]))).toMatchObject({ detail: 'Vé đã được cấp lại', deviceResult: 'STALE_VERSION', ticketVersion: 1 });
    // a QR of the current version is fine
    expect((await decide(await qrText(key, { ticketId: re.id, showId: SHOW, version: 2 }), ctx([re]))).kind).toBe('OK');
  });

  it('6. ticket type / zone not at this gate → SAI KHU "Vé {hạng} — vui lòng đến {cổng}"', async () => {
    await setup;
    const gB: GateRec = { id: 'g-b', name: 'Cổng B', allowedTicketTypeIds: [TYPE_VIP], allowedZoneCodes: [] };
    const gC: GateRec = { id: 'g-c', name: 'Cổng C', allowedTicketTypeIds: [], allowedZoneCodes: ['A'] };
    const gates = [gateA, gB, gC];
    const vip = ticket(1, { ticketTypeId: TYPE_VIP, ticketTypeName: 'VIP', zoneCode: 'A' });
    const text = await qrText(key, { ticketId: vip.id, showId: SHOW });
    // at gate A (all types) the VIP is fine
    expect((await decide(text, ctx([vip], { gates }))).kind).toBe('OK');
    // at gate B only VIP: the GA ticket is sent to the gates that take it (A and C is zone A only, GA has no zone → A)
    const ga = ticket(2, { zoneCode: 'B' });
    const gaText = await qrText(key, { ticketId: ga.id, showId: SHOW });
    expect(await decide(gaText, ctx([ga], { gate: gB, gates }))).toMatchObject({ kind: 'WRONG_GATE', title: 'SAI KHU', tone: 'orange', detail: 'Vé Vé thường — vui lòng đến Cổng A', deviceResult: 'WRONG_GATE' });
    // at gate C only zone A: a zone-B ticket is sent away; a zone-A one is let in
    expect(await decide(gaText, ctx([ga], { gate: gC, gates }))).toMatchObject({ kind: 'WRONG_GATE', detail: 'Vé Vé thường — vui lòng đến Cổng A' });
    expect((await decide(text, ctx([vip], { gate: gC, gates }))).kind).toBe('OK');
    // no gate accepts it: no list to name
    const lone = ticket(3, { ticketTypeId: TYPE_GA });
    expect(await decide(await qrText(key, { ticketId: lone.id, showId: SHOW }), ctx([lone], { gate: gB, gates: [gB] }))).toMatchObject({ kind: 'WRONG_GATE', detail: 'Vé Vé thường — không có cổng nào nhận vé này' });
  });

  it('7. already checked in → ĐÃ QUÉT "lúc hh:mm ở {cổng} (máy {nhãn})"', async () => {
    await setup;
    const at = new Date(2026, 11, 2, 19, 5, 30);
    const t = ticket(1, { status: 'CHECKED_IN', checkedInAt: at.toISOString(), checkedInGateName: 'Cổng B', checkedInDeviceLabel: 'A-02' });
    const r = await decide(await qrText(key, { ticketId: t.id, showId: SHOW }), ctx([t]));
    expect(r).toMatchObject({ kind: 'ALREADY', title: 'ĐÃ QUÉT', detail: 'lúc 19:05 ở Cổng B (máy A-02)', tone: 'red', deviceResult: 'DUPLICATE' });
    // a check-in without a label or gate still reads
    const bare = ticket(2, { status: 'CHECKED_IN', checkedInAt: at.toISOString() });
    expect((await decide(await qrText(key, { ticketId: bare.id, showId: SHOW }), ctx([bare]))).detail).toBe('lúc 19:05');
  });

  it('8. otherwise OK with ticket type and zone / seat', async () => {
    await setup;
    const seated = ticket(1, { ticketTypeName: 'Ghế VIP', zoneCode: 'A', seatLabel: 'A-12' });
    const r = await decide(await qrText(key, { ticketId: seated.id, showId: SHOW, seat: 'A-12' }), ctx([seated]));
    expect(r).toMatchObject({ kind: 'OK', title: 'OK', detail: 'Ghế VIP · Khu A · Ghế A-12', tone: 'green', deviceResult: 'OK', ticketId: seated.id, ticketVersion: 1 });
    const ga = ticket(2);
    expect((await decide(await qrText(key, { ticketId: ga.id, showId: SHOW }), ctx([ga]))).detail).toBe('Vé thường');
  });

  it('the order: show beats ticket lookup, void beats gate, gate beats already scanned', async () => {
    await setup;
    const gB: GateRec = { id: 'g-b', name: 'Cổng B', allowedTicketTypeIds: [TYPE_VIP], allowedZoneCodes: [] };
    const voidGa = ticket(1, { status: 'VOID' });
    expect((await decide(await qrText(key, { ticketId: voidGa.id, showId: SHOW }), ctx([voidGa], { gate: gB, gates: [gateA, gB] }))).deviceResult).toBe('VOID');
    const doneGa = ticket(2, { status: 'CHECKED_IN', checkedInAt: new Date().toISOString() });
    expect((await decide(await qrText(key, { ticketId: doneGa.id, showId: SHOW }), ctx([doneGa], { gate: gB, gates: [gateA, gB] }))).deviceResult).toBe('WRONG_GATE');
  });
});

describe('Debounce: same ticket_id frames are ignored for 3 s', () => {
  it('ignores a ticket while its frames keep coming and for 3 s after the last one', () => {
    const d = new Debounce(3000);
    expect(d.ignore('a', 0)).toBe(false);
    expect(d.ignore('a', 1000)).toBe(true);
    expect(d.ignore('a', 3500)).toBe(true); // 1000 + 2500: still held in front of the camera
    expect(d.ignore('b', 3600)).toBe(false); // another ticket is never held back
    expect(d.ignore('a', 6499)).toBe(true);
    expect(d.ignore('a', 9500)).toBe(false); // 3 s with no frame of it: a real second scan
  });
  it('is exact at 3000 ms', () => {
    const d = new Debounce(3000);
    d.ignore('a', 0);
    expect(d.ignore('a', 2999)).toBe(true);
    const e = new Debounce(3000);
    e.ignore('a', 0);
    expect(e.ignore('a', 3000)).toBe(false);
  });
});

describe('manual code entry', () => {
  it('normalises O→0, I/L→1, case, spaces and hyphens; refuses characters outside the alphabet', () => {
    expect(normalizeCode(' ab-cO il ')).toBe('ABC011');
    expect(normalizeCode('0123456789')).toBe('0123456789');
    expect(normalizeCode('U')).toBeNull(); // not in the Crockford alphabet
    expect(normalizeCode('a_b')).toBeNull();
    expect(normalizeCode('  ')).toBeNull();
  });

  it('finds the ticket offline by its code, needs the second confirm, warns when not in sync', async () => {
    await setup;
    const t = ticket(7, { code: 'ABC0112345' });
    const r = await decideManual('abc-oil 2345', ctx([t]), { online: false });
    expect(r).toMatchObject({ kind: 'OK', title: 'OK', ticketId: t.id, needsConfirm: true, unsynced: true });
    const on = await decideManual('ABC0112345', ctx([t]), { online: true });
    expect(on).toMatchObject({ kind: 'OK', needsConfirm: true, unsynced: false });
  });

  it('applies the ticket checks (void, gate, already) to a typed code', async () => {
    await setup;
    const v = ticket(1, { code: 'VD00000001', status: 'VOID' });
    expect(await decideManual('VD00000001', ctx([v]), { online: true })).toMatchObject({ kind: 'INVALID', detail: 'Vé đã huỷ' });
    const d = ticket(2, { code: 'DN00000002', status: 'CHECKED_IN', checkedInAt: new Date(2026, 11, 2, 8, 9).toISOString(), checkedInGateName: 'Cổng A', checkedInDeviceLabel: 'A-01' });
    expect(await decideManual('DN00000002', ctx([d]), { online: true })).toMatchObject({ kind: 'ALREADY', detail: 'lúc 08:09 ở Cổng A (máy A-01)' });
  });

  it('unknown code: online lookup (/lookup?code=) or "Không có trong danh sách"', async () => {
    await setup;
    const t = ticket(3, { code: 'FD00000003' });
    const asked: string[] = [];
    const r = await decideManual('fd00000003', ctx([], { fetchByCode: async (c) => { asked.push(c); return t; } }), { online: true });
    expect(asked).toEqual(['FD00000003']);
    expect(r).toMatchObject({ kind: 'OK', ticketId: t.id, fetched: true });
    expect(await decideManual('NP00000000', ctx([]), { online: false })).toMatchObject({ kind: 'INVALID', detail: 'Không có trong danh sách', deviceResult: 'UNKNOWN_TICKET' });
    expect(await decideManual('???', ctx([]), { online: true })).toMatchObject({ kind: 'INVALID', detail: 'Không đọc được mã' });
  });
});

describe('uuidv7', () => {
  it('is a version-7 uuid and sorts in creation order, also inside one millisecond', () => {
    const gen = uuidv7();
    const ids = [gen(1_700_000_000_000), gen(1_700_000_000_000), gen(1_700_000_000_000), gen(1_700_000_000_001), gen(1_700_000_000_000)];
    for (const id of ids) expect(id).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
    expect([...ids].sort()).toEqual(ids);
    expect(new Set(ids).size).toBe(ids.length);
  });
});

void tid;
