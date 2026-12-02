import { describe, expect, it } from 'vitest';
import { ADMISSION_KEY, DEFAULT_RETURN, eventPageOf, handoffToken, loginTarget, memoryStorage, purgeExpiredAdmission, readAdmission, safeReturn, sget, sset, takeAdmission, tokenSubject } from '../src/session.js';

const O = 'http://localhost:8080';
const DEF = `${O}${DEFAULT_RETURN}`;

describe('safeReturn (absolute same-origin URL, never protocol-relative)', () => {
  it('defaults to the events list (the web app)', () => {
    expect(DEFAULT_RETURN).toBe('/events');
    expect(safeReturn(null, O)).toBe(DEF);
    expect(safeReturn('', O)).toBe(DEF);
  });

  it('keeps same-origin paths with query and hash, as an absolute URL', () => {
    expect(safeReturn('/events/abc?x=1#y', O)).toBe(`${O}/events/abc?x=1#y`);
    expect(safeReturn(`${O}/checkout`, O)).toBe(`${O}/checkout`);
  });

  it('refuses other origins and protocol tricks', () => {
    for (const bad of ['https://evil.example/', '//evil.example/x', '/\\evil.example', '\\\\evil.example',
      'javascript:alert(1)', 'http://localhost:9999/x', 'data:text/html,x']) {
      expect(safeReturn(bad, O), bad).toBe(DEF);
    }
  });

  it('refuses paths that normalise to "//host" (dot segments, backslashes, encoded dots)', () => {
    for (const bad of [
      '/.//evil.com', '/..//evil.com', '/%2e//evil.com', '/%2E%2E//evil.com', '/./..//evil.com',
      '/.\\/evil.com', '/..\\\\evil.com', '/%2e\\/evil.com', '/a/..//evil.com',
    ]) {
      const r = safeReturn(bad, O);
      expect(r, bad).toBe(DEF);
    }
  });

  it('whatever comes in, the result is on our origin', () => {
    for (const raw of ['/%2f%2fevil.com', '/ok', '/.//x', '///evil.com', '/%5c%5cevil.com']) {
      expect(new URL(safeReturn(raw, O)).origin, raw).toBe(O);
    }
  });
});

describe('tokenSubject', () => {
  const jwt = (p: object) => `e30.${btoa(JSON.stringify(p)).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')}.sig`;
  it('reads sub from the access token payload (no verification)', () => {
    expect(tokenSubject(jwt({ sub: 'c-1' }))).toBe('c-1');
    expect(tokenSubject(jwt({}))).toBeNull();
    expect(tokenSubject('garbage')).toBeNull();
    expect(tokenSubject(null)).toBeNull();
  });
});

describe('guarded storage', () => {
  it('never throws', () => {
    const broken = memoryStorage();
    broken.getItem = () => { throw new Error('denied'); };
    broken.setItem = () => { throw new Error('quota'); };
    expect(sget(broken, 'k')).toBeNull();
    expect(() => sset(broken, 'k', 'v')).not.toThrow();
  });
});

describe('stored admission (sessionStorage dt_wr_admission)', () => {
  const NOW = Date.parse('2026-12-01T10:00:00Z');
  it('is read while live, cleared once expired or unreadable', () => {
    const s = memoryStorage();
    sset(s, ADMISSION_KEY, JSON.stringify({ admission: 'a', expiresAt: '2026-12-01T10:10:00Z' }));
    expect(readAdmission(s, NOW)).toEqual({ admission: 'a', expiresAt: '2026-12-01T10:10:00Z' });
    expect(readAdmission(s, Date.parse('2026-12-01T10:10:00Z'))).toBeNull();
    expect(sget(s, ADMISSION_KEY)).toBeNull();
    sset(s, ADMISSION_KEY, '{bad');
    expect(readAdmission(s, NOW)).toBeNull();
    expect(sget(s, ADMISSION_KEY)).toBeNull();
  });
  it('without expiresAt it is not trusted', () => {
    const s = memoryStorage();
    sset(s, ADMISSION_KEY, JSON.stringify({ admission: 'a', expiresAt: null }));
    expect(readAdmission(s, NOW)).toBeNull();
  });
  it('takeAdmission returns it once and clears it (used)', () => {
    const s = memoryStorage();
    sset(s, ADMISSION_KEY, JSON.stringify({ admission: 'a', expiresAt: '2026-12-01T10:10:00Z' }));
    expect(takeAdmission(s, NOW)?.admission).toBe('a');
    expect(takeAdmission(s, NOW)).toBeNull();
  });
  it('purgeExpiredAdmission keeps a live one and drops an expired one', () => {
    const s = memoryStorage();
    sset(s, ADMISSION_KEY, JSON.stringify({ admission: 'a', expiresAt: '2026-12-01T10:10:00Z' }));
    purgeExpiredAdmission(s, NOW);
    expect(sget(s, ADMISSION_KEY)).not.toBeNull();
    purgeExpiredAdmission(s, NOW + 3_600_000);
    expect(sget(s, ADMISSION_KEY)).toBeNull();
  });
});

describe('loginTarget (web /login?next=, Plan 2 Task 6)', () => {
  it('sends the waiting page path and query as next', () => {
    expect(loginTarget('/login', '/waiting', '?return=/checkout/abc&fastgen=1'))
      .toBe('/login?next=%2Fwaiting%3Freturn%3D%2Fcheckout%2Fabc%26fastgen%3D1');
    expect(loginTarget('/login', '/waiting', '')).toBe('/login?next=%2Fwaiting');
  });

  it('never sends the buyer to /login from /login itself (no nested next loop)', () => {
    expect(loginTarget('/login', '/login', '?next=%2Fevents')).toBeNull();
    expect(loginTarget('/login', '/login/', '')).toBeNull();
    expect(loginTarget('/login', '/signup', '?next=%2Fevents')).toBeNull();
  });
});

describe('handoffToken (#token= fragment, dev/e2e only: VITE_DEV_TOKEN_FRAGMENT=1)', () => {
  it('dev build: takes the token and strips the fragment', () => {
    expect(handoffToken('#token=abc.def', true)).toEqual({ token: 'abc.def', strip: true });
  });
  it('production build: ignores the token (no login fixation) but still strips it from the URL', () => {
    expect(handoffToken('#token=abc.def', false)).toEqual({ token: null, strip: true });
  });
  it('no token in the fragment: nothing to take or strip', () => {
    expect(handoffToken('', true)).toEqual({ token: null, strip: false });
    expect(handoffToken('#', false)).toEqual({ token: null, strip: false });
    expect(handoffToken('#other=1', true)).toEqual({ token: null, strip: false });
  });
});

describe('eventPageOf', () => {
  it('maps a checkout return to its event page', () => {
    expect(eventPageOf(`${O}/checkout/dem-nhac-mua-ha`)).toBe(`${O}/events/dem-nhac-mua-ha`);
    expect(eventPageOf(`${O}/checkout/dem-nhac-mua-ha?x=1`)).toBe(`${O}/events/dem-nhac-mua-ha`);
  });
  it('null for any other return', () => {
    expect(eventPageOf(`${O}/events`)).toBeNull();
    expect(eventPageOf(`${O}/checkout/`)).toBeNull();
    expect(eventPageOf(`${O}/checkout/a/b`)).toBeNull();
    expect(eventPageOf('not a url')).toBeNull();
  });
});
