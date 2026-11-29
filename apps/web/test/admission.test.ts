import { describe, expect, it } from 'vitest';
import { ADMISSION_KEY, admissionForEvent, admissionQid, clearAdmission, clearAdmissionForEvent, clearBuyerState, readAdmission, readOrder, releasePath, saveOrder } from '../src/admission.js';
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

  it('clearAdmission drops it', () => {
    const s = memoryStorage();
    s.setItem(ADMISSION_KEY, live);
    clearAdmission(s);
    expect(readAdmission(s, NOW)).toBeNull();
  });
});

describe('the admission\'s queue (JWT qid) and where to give the place back', () => {
  const jwt = (claims: unknown) => `h.${btoa(JSON.stringify(claims)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')}.sig`;
  const EV = '0b8f1c2e-6a3d-4f5e-9c7b-1a2b3c4d5e6f';

  it('reads qid; main when absent or unreadable', () => {
    expect(admissionQid(jwt({ qid: EV, sub: 'x' }))).toBe(EV);
    expect(admissionQid(jwt({ qid: 'main' }))).toBe('main');
    expect(admissionQid(jwt({ sub: 'x' }))).toBe('main');
    expect(admissionQid('adm.jwt')).toBe('main');
    expect(admissionQid('')).toBe('main');
  });

  it('admissionForEvent: only this event\'s own counts; main\'s, a legacy one or another event\'s is ignored', () => {
    const OTHER = '9d1e2f3a-4b5c-4d6e-8f70-112233445566';
    const put = (token: string) => {
      const s = memoryStorage();
      s.setItem(ADMISSION_KEY, JSON.stringify({ admission: token, expiresAt: '2026-11-18T10:05:00Z' }));
      return s;
    };
    expect(admissionForEvent(put(jwt({ qid: EV })), NOW, EV)?.admission).toBe(jwt({ qid: EV }));
    for (const token of [jwt({ qid: 'main' }), jwt({ sub: 'x' }), 'adm.jwt']) {
      expect(admissionForEvent(put(token), NOW, EV), token).toBeNull(); // main gates no event
    }
    expect(admissionForEvent(put(jwt({ qid: EV })), NOW, undefined)).toBeNull(); // event not known yet
    const s = put(jwt({ qid: OTHER }));
    expect(admissionForEvent(s, NOW, EV)).toBeNull();
    expect(s.getItem(ADMISSION_KEY)).toContain(jwt({ qid: OTHER }));
    clearAdmissionForEvent(s, EV);
    expect(s.getItem(ADMISSION_KEY)).toContain(jwt({ qid: OTHER })); // kept for its own checkout
    clearAdmissionForEvent(s, OTHER);
    expect(s.getItem(ADMISSION_KEY)).toBeNull();
    const m = put(jwt({ qid: 'main' }));
    clearAdmissionForEvent(m, EV);
    expect(m.getItem(ADMISSION_KEY)).toBeNull();
    const bad = memoryStorage();
    bad.setItem(ADMISSION_KEY, '{nope');
    clearAdmissionForEvent(bad, EV);
    expect(bad.getItem(ADMISSION_KEY)).toBeNull();
  });

  it('release goes to the admission\'s own queue (q omitted for main)', () => {
    expect(releasePath(jwt({ qid: EV }))).toBe(`/wr/v1/release?q=${EV}`);
    expect(releasePath(jwt({ qid: 'main' }))).toBe('/wr/v1/release');
    expect(releasePath('adm.jwt')).toBe('/wr/v1/release');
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
