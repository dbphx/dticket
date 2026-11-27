import { describe, expect, it } from 'vitest';
import { cleanFullName } from '../src/format.js';
import { authMode, isAuthPath, loginUrl, safeNext, signupUrl, waitingUrl } from '../src/nav.js';

const O = 'http://localhost:8080';

describe('signup / login routing', () => {
  it('picks the form from the path', () => {
    expect(authMode('/signup')).toBe('signup');
    expect(authMode('/signup/')).toBe('signup');
    expect(authMode('/login')).toBe('login');
    expect(authMode('/signupx')).toBe('login');
  });

  it('keeps next through both forms', () => {
    const next = waitingUrl('dem-nhac-mua-ha');
    expect(signupUrl(next)).toBe('/signup?next=%2Fwaiting%3Freturn%3D%2Fcheckout%2Fdem-nhac-mua-ha');
    expect(safeNext(new URL(signupUrl(next), O).searchParams.get('next'), O)).toBe(next);
    expect(safeNext(new URL(loginUrl(next), O).searchParams.get('next'), O)).toBe(next);
  });

  it('never sends the buyer back to /signup (loop)', () => {
    expect(isAuthPath('/signup')).toBe(true);
    expect(isAuthPath('/login/x')).toBe(true);
    expect(isAuthPath('/signups')).toBe(false);
    expect(safeNext('/signup', O)).toBe('/events');
    expect(safeNext('/signup?next=%2Fsignup', O)).toBe('/events');
  });
});

describe('cleanFullName (same rules as PATCH /v1/me)', () => {
  it('trims and folds whitespace', () => {
    expect(cleanFullName('  Nguyễn \t Văn   An ')).toBe('Nguyễn Văn An');
  });
  it('needs 2..100 characters', () => {
    expect(cleanFullName('A')).toBeNull();
    expect(cleanFullName('   ')).toBeNull();
    expect(cleanFullName('Ân')).toBe('Ân');
    expect(cleanFullName('a'.repeat(100))).toHaveLength(100);
    expect(cleanFullName('a'.repeat(101))).toBeNull();
  });
});
