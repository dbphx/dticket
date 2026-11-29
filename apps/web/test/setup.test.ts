import { describe, expect, it } from 'vitest';
import { ADMISSION_KEY, saveOrder } from '../src/admission.js';
import { afterSignIn, maySendToSetup, purchasePath, resetUrl, setupUrl } from '../src/setup.js';
import { memoryStorage } from '../src/storage.js';

const NOW = Date.parse('2026-11-29T05:00:00Z');
const incomplete = { profileComplete: false };
const complete = { profileComplete: true };

describe('after a sign-in: the one-time setup page (Review Focus 2)', () => {
  it('an incomplete account is sent to /account?setup=1 with next', () => {
    const s = memoryStorage();
    expect(afterSignIn({ me: incomplete, next: '/events', storage: s, now: NOW })).toBe('/account?setup=1&next=%2Fevents');
    expect(setupUrl('/events/dem-nhac?x=1')).toBe('/account?setup=1&next=%2Fevents%2Fdem-nhac%3Fx%3D1');
  });
  it('a complete account, or an unknown one (old api / unreadable), goes straight to next', () => {
    const s = memoryStorage();
    expect(afterSignIn({ me: complete, next: '/events', storage: s, now: NOW })).toBe('/events');
    expect(afterSignIn({ me: {}, next: '/events', storage: s, now: NOW })).toBe('/events');
    expect(afterSignIn({ me: null, next: '/events', storage: s, now: NOW })).toBe('/events');
  });
  it('never on the way to paying: a checkout, the waiting room in front of it, a payment result', () => {
    const s = memoryStorage();
    for (const next of ['/checkout/dem-nhac', '/checkout/dem-nhac/', '/waiting?return=%2Fcheckout%2Fdem-nhac', '/payment-result?orderId=x']) {
      expect(purchasePath(next), next).toBe(true);
      expect(afterSignIn({ me: incomplete, next, storage: s, now: NOW }), next).toBe(next);
    }
    expect(purchasePath('/events/checkout')).toBe(false);
  });
  it('never while this tab holds an admission', () => {
    const s = memoryStorage();
    s.setItem(ADMISSION_KEY, JSON.stringify({ admission: 'a.b.c', expiresAt: new Date(NOW + 60_000).toISOString() }));
    expect(maySendToSetup(incomplete, '/events', s, NOW)).toBe(false);
    expect(afterSignIn({ me: incomplete, next: '/events', storage: s, now: NOW })).toBe('/events');
    // a lapsed admission no longer counts
    expect(maySendToSetup(incomplete, '/events', s, NOW + 120_000)).toBe(true);
  });
  it('never while this tab remembers an order (awaiting payment)', () => {
    const s = memoryStorage();
    saveOrder(s, 'dem-nhac', { orderId: 'o1', status: 'PENDING_PAYMENT' });
    expect(afterSignIn({ me: incomplete, next: '/events', storage: s, now: NOW })).toBe('/events');
  });
  it('"Quên mật khẩu": the password section, or the setup form when there is no password yet', () => {
    const s = memoryStorage();
    expect(afterSignIn({ me: complete, next: '/events', storage: s, now: NOW, reset: true })).toBe('/account?reset=1&next=%2Fevents#password');
    expect(resetUrl('/x')).toBe('/account?reset=1&next=%2Fx#password');
    expect(afterSignIn({ me: incomplete, next: '/events', storage: s, now: NOW, reset: true })).toBe('/account?setup=1&next=%2Fevents');
  });
});
