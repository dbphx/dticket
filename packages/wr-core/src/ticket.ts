import { createHmac, timingSafeEqual } from 'node:crypto';
import { WrError } from './errors.js';

export interface TicketPayload { v: 1; kid: string; qid: string; ep: number; cid: string; seq: number | null; iat: number }
export interface TicketKeyring { activeKid: string; keys: Record<string, Buffer>; compromised: Set<string> }

const mac = (key: Buffer, data: string): Buffer => createHmac('sha256', key).update(data).digest();
const invalid = () => new WrError('WR_TICKET_INVALID');

/** Signs with the key named by `p.kid` (callers normally pass `ring.activeKid`). */
export function signTicket(p: TicketPayload, ring: TicketKeyring): string {
  const key = ring.keys[p.kid];
  if (!key) throw new Error(`unknown ticket kid: ${p.kid}`);
  if (ring.compromised.has(p.kid)) throw new Error(`refusing to sign with compromised kid: ${p.kid}`);
  const body = Buffer.from(JSON.stringify(p)).toString('base64url');
  return `${body}.${mac(key, body).toString('base64url')}`;
}

export function verifyTicket(token: string, ring: TicketKeyring): TicketPayload {
  if (typeof token !== 'string') throw invalid();
  const parts = token.split('.');
  if (parts.length !== 2 || !parts[0] || !parts[1]) throw invalid();
  const [body, sig] = parts as [string, string];
  let p: TicketPayload;
  try {
    p = JSON.parse(Buffer.from(body, 'base64url').toString('utf8'));
  } catch {
    throw invalid();
  }
  if (!p || typeof p !== 'object' || typeof p.kid !== 'string') throw invalid();
  const key = Object.hasOwn(ring.keys, p.kid) ? ring.keys[p.kid] : undefined;
  if (!key || ring.compromised.has(p.kid)) throw invalid();
  const given = Buffer.from(sig, 'base64url');
  const want = mac(key, body);
  if (given.length !== want.length || !timingSafeEqual(given, want)) throw invalid();
  if (
    p.v !== 1 || typeof p.qid !== 'string' || typeof p.cid !== 'string' ||
    !Number.isFinite(p.ep) || !Number.isFinite(p.iat) ||
    !(p.seq === null || Number.isFinite(p.seq))
  ) throw invalid();
  return p;
}
