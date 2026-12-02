// The scan decision (spec 03 §4.5): pure and ordered. decide(text, ctx) says what the screen shows and what the
// device records; it never writes. The checks, in order:
//   1 not DT1: / unreadable            VÉ KHÔNG HỢP LỆ  "Không đọc được mã"            (red)
//   2 bad signature / unknown or revoked kid   VÉ KHÔNG HỢP LỆ  "Vé giả hoặc đã bị thay thế"  (red)
//   3 another show                     SAI SUẤT                                         (orange)
//   4 not in the list: online lookup (800 ms), else VÉ KHÔNG HỢP LỆ "Không có trong danh sách"
//   5 VOID / TRANSFERRED / stale QR version   VÉ KHÔNG HỢP LỆ  "Vé đã huỷ" …
//   6 ticket type or zone not at this gate    SAI KHU          (orange)
//   7 already checked in               ĐÃ QUÉT lúc hh:mm ở {cổng} (máy {nhãn})         (red)
//   8 OK                               OK  hạng vé, khu / ghế                          (green)
import { parse, verify } from '@dticket/qr';
import type { DeviceResult, GateRec, TicketRec } from './types.js';

export type Kind = 'OK' | 'INVALID' | 'WRONG_SHOW' | 'WRONG_GATE' | 'ALREADY';
export type Tone = 'green' | 'red' | 'orange';

export interface Result {
  kind: Kind;
  title: string;
  detail: string;
  tone: Tone;
  deviceResult: DeviceResult;
  ticketId: string | null;
  ticketVersion: number | null;
  ticket: TicketRec | null;
  /** The ticket came from an online lookup, not from the local list. */
  fetched?: boolean;
  /** Manual entry: staff must confirm ("Cho vào") before the scan is written. */
  needsConfirm?: boolean;
  /** Manual entry while the data may be stale (offline): "Dữ liệu chưa đồng bộ — kiểm tra kỹ". */
  unsynced?: boolean;
}

export interface Ctx {
  showId: string;
  gate: GateRec | null;
  gates: GateRec[];
  /** kid → raw public key of every ACTIVE and RETIRED key; a REVOKED kid is absent. */
  keys: Map<number, Uint8Array>;
  byId(id: string): TicketRec | null;
  byCode(code: string): TicketRec | null;
  /** Online lookups (GET /v1/checkin/tickets/{id}, 800 ms; /lookup?code=). Absent when offline. */
  fetchTicket?(id: string): Promise<TicketRec | null>;
  fetchByCode?(code: string): Promise<TicketRec | null>;
}

const INVALID = 'VÉ KHÔNG HỢP LỆ';

function res(kind: Kind, title: string, detail: string, tone: Tone, deviceResult: DeviceResult, ticket: TicketRec | null, ticketId: string | null, ticketVersion: number | null): Result {
  return { kind, title, detail, tone, deviceResult, ticketId, ticketVersion, ticket };
}

const invalid = (detail: string, deviceResult: DeviceResult, ticketId: string | null = null, ticketVersion: number | null = null, ticket: TicketRec | null = null) =>
  res('INVALID', INVALID, detail, 'red', deviceResult, ticket, ticketId, ticketVersion);

/** hh:mm in the device's local time. */
export function hhmm(iso: string): string {
  const d = new Date(iso);
  return `${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
}

/** Does the gate take this ticket? Empty allowed lists = every ticket type / zone. */
export function gateAllows(g: GateRec | null, t: TicketRec): boolean {
  if (!g) return true;
  if (g.allowedTicketTypeIds.length > 0 && !(t.ticketTypeId && g.allowedTicketTypeIds.includes(t.ticketTypeId))) return false;
  if (g.allowedZoneCodes.length > 0 && !(t.zoneCode && g.allowedZoneCodes.includes(t.zoneCode))) return false;
  return true;
}

/** Checks 5–8 on a ticket we know (shared by the QR and the manual-code paths). */
export function decideTicket(t: TicketRec, ctx: Ctx, qrVersion: number | null): Result {
  const id = t.id;
  const ver = qrVersion ?? t.version;
  if (t.status === 'VOID') return invalid('Vé đã huỷ', 'VOID', id, ver, t);
  if (t.status === 'TRANSFERRED') return invalid('Vé đã chuyển nhượng', 'TRANSFERRED', id, ver, t);
  if (qrVersion !== null && qrVersion < t.version) return invalid('Vé đã được cấp lại', 'STALE_VERSION', id, ver, t);
  if (!gateAllows(ctx.gate, t)) {
    const names = ctx.gates.filter((g) => gateAllows(g, t)).map((g) => g.name);
    const type = t.ticketTypeName ?? 'này';
    const where = names.length > 0 ? `vui lòng đến ${names.join(', ')}` : 'không có cổng nào nhận vé này';
    return res('WRONG_GATE', 'SAI KHU', `Vé ${type} — ${where}`, 'orange', 'WRONG_GATE', t, id, ver);
  }
  if (t.status === 'CHECKED_IN') {
    let detail = t.checkedInAt ? `lúc ${hhmm(t.checkedInAt)}` : 'trước đó';
    if (t.checkedInGateName) detail += ` ở ${t.checkedInGateName}`;
    if (t.checkedInDeviceLabel) detail += ` (máy ${t.checkedInDeviceLabel})`;
    return res('ALREADY', 'ĐÃ QUÉT', detail, 'red', 'DUPLICATE', t, id, ver);
  }
  const detail = [t.ticketTypeName, t.zoneCode ? `Khu ${t.zoneCode}` : null, t.seatLabel ? `Ghế ${t.seatLabel}` : null].filter(Boolean).join(' · ');
  return res('OK', 'OK', detail, 'green', 'OK', t, id, ver);
}

export async function decide(text: string, ctx: Ctx): Promise<Result> {
  const p = parse(text);
  if (!p.ok) return invalid('Không đọc được mã', 'MALFORMED');
  const keyKnown = ctx.keys.has(p.payload.kid);
  const v = await verify(text, ctx.keys);
  if (!v.ok) {
    const code: DeviceResult = !keyKnown ? 'KEY_REVOKED' : 'INVALID_SIGNATURE';
    return invalid('Vé giả hoặc đã bị thay thế', code, p.payload.ticketId, p.payload.version);
  }
  const { ticketId, showId, version } = v.payload;
  if (showId !== ctx.showId) return res('WRONG_SHOW', 'SAI SUẤT', 'Vé cho suất khác', 'orange', 'WRONG_SHOW', null, ticketId, version);
  let ticket = ctx.byId(ticketId);
  let fetched = false;
  if (!ticket && ctx.fetchTicket) {
    try {
      ticket = await ctx.fetchTicket(ticketId);
      fetched = ticket !== null;
    } catch {
      ticket = null;
    }
  }
  if (!ticket) return invalid('Không có trong danh sách', 'UNKNOWN_TICKET', ticketId, version);
  const r = decideTicket(ticket, ctx, version);
  if (fetched) r.fetched = true;
  return r;
}

const CROCKFORD = '0123456789ABCDEFGHJKMNPQRSTVWXYZ';

/** A typed ticket code the Crockford way: upper-case, spaces and hyphens dropped, O → 0, I / L → 1. */
export function normalizeCode(input: string): string | null {
  let out = '';
  for (const ch of input.toUpperCase()) {
    if (ch === ' ' || ch === '-') continue;
    const c = ch === 'O' ? '0' : ch === 'I' || ch === 'L' ? '1' : ch;
    if (!CROCKFORD.includes(c)) return null;
    out += c;
  }
  return out === '' ? null : out;
}

/** Manual entry (spec 03 §4.7): finds the ticket by code (offline too), shows it and asks for a second confirm. */
export async function decideManual(input: string, ctx: Ctx, opts: { online: boolean }): Promise<Result> {
  const code = normalizeCode(input);
  if (!code) return invalid('Không đọc được mã', 'MALFORMED');
  let ticket = ctx.byCode(code);
  let fetched = false;
  if (!ticket && ctx.fetchByCode) {
    try {
      ticket = await ctx.fetchByCode(code);
      fetched = ticket !== null;
    } catch {
      ticket = null;
    }
  }
  if (!ticket) return invalid('Không có trong danh sách', 'UNKNOWN_TICKET');
  const r = decideTicket(ticket, ctx, null);
  if (fetched) r.fetched = true;
  if (r.kind === 'OK') {
    r.needsConfirm = true;
    r.unsynced = !opts.online;
  }
  return r;
}

/** Same-ticket frames are ignored while they keep coming and for `ms` after the last one (spec 03 §4.5). */
export class Debounce {
  private last = new Map<string, number>();
  constructor(private readonly ms = 3000) {}
  ignore(ticketId: string, now: number): boolean {
    const prev = this.last.get(ticketId);
    const hit = prev !== undefined && now - prev < this.ms;
    this.last.set(ticketId, now);
    if (this.last.size > 500) for (const [k, t] of this.last) if (now - t >= this.ms) this.last.delete(k);
    return hit;
  }
}

/** A UUIDv7 generator: 48-bit ms, a 12-bit counter in rand_a (monotonic inside a millisecond and when the clock steps back). */
export function uuidv7(): (nowMs: number) => string {
  let lastMs = 0;
  let counter = 0;
  return (nowMs) => {
    if (nowMs > lastMs) {
      lastMs = nowMs;
      const r = new Uint8Array(2);
      crypto.getRandomValues(r);
      counter = ((r[0]! << 8) | r[1]!) & 0x3ff; // start low so the counter has room
    } else {
      counter++;
      if (counter > 0xfff) {
        lastMs++;
        counter = 0;
      }
    }
    const b = new Uint8Array(16);
    crypto.getRandomValues(b.subarray(8));
    let ms = lastMs;
    for (let i = 5; i >= 0; i--) {
      b[i] = ms % 256;
      ms = Math.floor(ms / 256);
    }
    b[6] = 0x70 | (counter >> 8);
    b[7] = counter & 0xff;
    b[8] = 0x80 | (b[8]! & 0x3f);
    const h = Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('');
    return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
  };
}
