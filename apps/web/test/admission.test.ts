import { describe, expect, it } from 'vitest';
import { ADMISSION_KEY, clearBuyerState, putBackAdmission, readAdmission, readOrder, saveOrder, takeAdmission } from '../src/admission.js';
import { memoryStorage } from '../src/storage.js';

const NOW = Date.parse('2026-11-18T10:00:00Z');
const live = JSON.stringify({ admission: 'adm.jwt', expiresAt: '2026-11-18T10:05:00Z' });

describe('admission handed over by the waiting page (sessionStorage dt_wr_admission)', () => {
  it('uses the waiting page key', () => expect(ADMISSION_KEY).toBe('dt_wr_admission'));

  it('reads a live admission without consuming it', () => {
    const s = memoryStorage();
    s.setItem(ADMISSION_KEY, live);
    expect(readAdmission(s, NOW)).toEqual({ admission: 'adm.jwt', expiresAt: '2026-11-18T10:05:00Z' });
    expect(s.getItem(ADMISSION_KEY)).toBe(live);
  });

  it('drops expired, undated or unreadable ones', () => {
    for (const raw of [JSON.stringify({ admission: 'a', expiresAt: '2026-11-18T09:59:59Z' }), JSON.stringify({ admission: 'a' }), '{nope', 'null']) {
      const s = memoryStorage();
      s.setItem(ADMISSION_KEY, raw);
      expect(readAdmission(s, NOW), raw).toBeNull();
      expect(s.getItem(ADMISSION_KEY)).toBeNull();
    }
  });

  it('take consumes it once; putBack restores it (login round trip)', () => {
    const s = memoryStorage();
    s.setItem(ADMISSION_KEY, live);
    const a = takeAdmission(s, NOW);
    expect(a?.admission).toBe('adm.jwt');
    expect(takeAdmission(s, NOW)).toBeNull();
    putBackAdmission(s, a!);
    expect(readAdmission(s, NOW)?.admission).toBe('adm.jwt');
  });

  it('take gives the admission an Idempotency-Key once; putBack keeps it for the retry', () => {
    const s = memoryStorage();
    s.setItem(ADMISSION_KEY, live);
    let n = 0;
    const a = takeAdmission(s, NOW, () => `key-${++n}`);
    expect(a?.idemKey).toBe('key-1');
    putBackAdmission(s, a!);
    expect(readAdmission(s, NOW)?.idemKey).toBe('key-1');
    expect(takeAdmission(s, NOW, () => `key-${++n}`)?.idemKey).toBe('key-1'); // same attempt, same key
    s.setItem(ADMISSION_KEY, live); // a new admission from the queue: a new order
    expect(takeAdmission(s, NOW, () => `key-${++n}`)?.idemKey).toBe('key-2');
  });
});

describe('order memo per event (a reload shows the order instead of posting again)', () => {
  it('saves and reads per slug', () => {
    const s = memoryStorage();
    expect(readOrder(s, 'a')).toBeNull();
    saveOrder(s, 'a', { orderId: 'o1', status: 'PENDING_PAYMENT' });
    expect(readOrder(s, 'a')).toEqual({ orderId: 'o1', status: 'PENDING_PAYMENT' });
    expect(readOrder(s, 'b')).toBeNull();
    s.setItem('dt_order:c', '{bad');
    expect(readOrder(s, 'c')).toBeNull();
  });
});

describe('clearBuyerState (logout)', () => {
  it('drops the admission and every order memo, keeps the rest', () => {
    const s = memoryStorage();
    s.setItem(ADMISSION_KEY, live);
    saveOrder(s, 'a', { orderId: 'o1', status: 'PENDING_PAYMENT' });
    saveOrder(s, 'b', { orderId: 'o2', status: 'PENDING_PAYMENT' });
    s.setItem('other', 'x');
    clearBuyerState(s);
    expect(s.getItem(ADMISSION_KEY)).toBeNull();
    expect(readOrder(s, 'a')).toBeNull();
    expect(readOrder(s, 'b')).toBeNull();
    expect(s.getItem('other')).toBe('x');
  });
});
