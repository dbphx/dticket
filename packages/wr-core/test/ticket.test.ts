import { describe, it, expect } from 'vitest';
import { signTicket, verifyTicket, type TicketKeyring, type TicketPayload } from '../src/index.js';

const b64 = (s: string) => Buffer.from(s).toString('base64url');
const unb64 = (s: string) => Buffer.from(s, 'base64url').toString();
const ring = (): TicketKeyring => ({
  activeKid: 'k1',
  keys: { k1: Buffer.alloc(32, 1), k0: Buffer.alloc(32, 2) },
  compromised: new Set(),
});
const payload = (kid = 'k1'): TicketPayload => ({ v: 1, kid, qid: 'main', ep: 7, cid: 'c1', seq: 10, iat: 1 });

describe('ticket', () => {
  it('round-trips and rejects tampered seq', () => {
    const t = signTicket(payload(), ring());
    expect(verifyTicket(t, ring()).seq).toBe(10);
    const [p, s] = t.split('.');
    const forged = b64(JSON.stringify({ ...JSON.parse(unb64(p!)), seq: 1 })) + '.' + s;
    expect(() => verifyTicket(forged, ring())).toThrow(expect.objectContaining({ code: 'WR_TICKET_INVALID' }));
  });
  it('rejects ticket signed by compromised kid', () => {
    const r = ring();
    const t = signTicket(payload('k0'), r);
    r.compromised.add('k0');
    expect(() => verifyTicket(t, r)).toThrow(expect.objectContaining({ code: 'WR_TICKET_INVALID' }));
  });
  it('accepts ticket signed by non-active but known kid', () => {
    const t = signTicket(payload('k0'), ring());
    expect(verifyTicket(t, ring()).kid).toBe('k0');
  });
  it('rejects unknown kid, garbage and malformed tokens', () => {
    const r = ring();
    expect(() => signTicket(payload('nope'), r)).toThrow();
    for (const bad of ['', 'abc', 'a.b.c', '.', 'x.y']) {
      expect(() => verifyTicket(bad, r)).toThrow(expect.objectContaining({ code: 'WR_TICKET_INVALID' }));
    }
  });
  it('allows seq null (pre-queue group)', () => {
    const t = signTicket({ ...payload(), seq: null }, ring());
    expect(verifyTicket(t, ring()).seq).toBeNull();
  });
  it('WrError carries httpStatus per §7.8', async () => {
    const { WrError, HTTP_STATUS, toWrState } = await import('../src/index.js');
    expect(new WrError('WR_TICKET_EXPIRED').httpStatus).toBe(410);
    expect(HTTP_STATUS.WR_TICKET_INVALID).toBe(400);
    expect(HTTP_STATUS.WR_BUSY).toBe(429);
    expect(HTTP_STATUS.INVENTORY_BUSY).toBe(503);
    expect(HTTP_STATUS.ADMISSION_EXPIRED).toBe(403);
    expect(toWrState('SCHEDULED')).toBe('OFF');
    expect(toWrState('ENDED')).toBe('OFF');
    expect(toWrState('ACTIVE')).toBe('ACTIVE');
  });
});
