// Test fixtures: Ed25519 keys and signed ticket QR texts (spec 03 §3.1), built the way the backend does.
import { encodeBase45 } from '@dticket/qr';
import type { GateRec, TicketRec } from '../src/types.js';

export interface TestKey { kid: number; priv: CryptoKey; pub: Uint8Array }

export async function newKey(kid = 1): Promise<TestKey> {
  const pair = (await crypto.subtle.generateKey('Ed25519', true, ['sign', 'verify'])) as CryptoKeyPair;
  return { kid, priv: pair.privateKey, pub: new Uint8Array(await crypto.subtle.exportKey('raw', pair.publicKey)) };
}

function uuidBytes(u: string): Uint8Array {
  return Uint8Array.from(u.replace(/-/g, '').match(/../g)!, (h) => parseInt(h, 16));
}

export interface QrSpec { kid?: number; ticketId: string; showId: string; typeNo?: number; version?: number; seat?: string }

export async function qrText(key: TestKey, s: QrSpec): Promise<string> {
  const seat = new TextEncoder().encode(s.seat ?? '');
  const head = new Uint8Array(44 + seat.length);
  const dv = new DataView(head.buffer);
  head[0] = 1;
  head[1] = seat.length > 0 ? 1 : 0;
  dv.setUint16(2, s.kid ?? key.kid);
  head.set(uuidBytes(s.ticketId), 4);
  head.set(uuidBytes(s.showId), 20);
  dv.setUint16(36, s.typeNo ?? 1);
  head[38] = s.version ?? 1;
  dv.setUint32(39, 1_800_000_000);
  head[43] = seat.length;
  head.set(seat, 44);
  const domain = new TextEncoder().encode('dticket/qr/v1');
  const msg = new Uint8Array(domain.length + head.length);
  msg.set(domain);
  msg.set(head, domain.length);
  const sig = new Uint8Array(await crypto.subtle.sign('Ed25519', key.priv, msg));
  const all = new Uint8Array(head.length + 64);
  all.set(head);
  all.set(sig, head.length);
  return 'DT1:' + encodeBase45(all);
}

export const SHOW = '11111111-1111-4111-8111-111111111111';
export const OTHER_SHOW = '22222222-2222-4222-8222-222222222222';
export const TYPE_GA = 'aaaaaaaa-0000-4000-8000-000000000001';
export const TYPE_VIP = 'aaaaaaaa-0000-4000-8000-000000000002';

export function tid(n: number): string {
  return `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`;
}

export function ticket(n: number, over: Partial<TicketRec> = {}): TicketRec {
  return {
    id: tid(n), code: `TK${String(n).padStart(8, "0")}`, status: 'VALID', version: 1,
    ticketTypeId: TYPE_GA, ticketTypeNo: 1, ticketTypeName: 'Vé thường', zoneCode: null, seatLabel: null,
    checkedInAt: null, checkedInGateName: null, checkedInDeviceLabel: null, ...over,
  };
}

export const gateA: GateRec = { id: 'g-a', name: 'Cổng A', allowedTicketTypeIds: [], allowedZoneCodes: [] };
