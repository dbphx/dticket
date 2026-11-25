import { describe, expect, it } from 'vitest';
import { DEFAULT_NEXT, loginUrl, movedEventPath, safeNext, slugFrom, waitingUrl } from '../src/nav.js';

const O = 'http://localhost:8080';

describe('safeNext (same-origin path only, no open redirect)', () => {
  it('defaults to /events', () => {
    expect(DEFAULT_NEXT).toBe('/events');
    expect(safeNext(null, O)).toBe('/events');
    expect(safeNext(undefined, O)).toBe('/events');
    expect(safeNext('', O)).toBe('/events');
  });

  it('keeps same-origin paths with query and hash, as a path', () => {
    expect(safeNext('/waiting?return=%2Fcheckout%2Fdem-nhac-mua-ha', O)).toBe('/waiting?return=%2Fcheckout%2Fdem-nhac-mua-ha');
    expect(safeNext('/events/abc?x=1#y', O)).toBe('/events/abc?x=1#y');
    expect(safeNext(`${O}/checkout/abc`, O)).toBe('/checkout/abc');
    expect(safeNext('events', O)).toBe('/events');
  });

  it('refuses other origins and protocol tricks', () => {
    for (const bad of ['https://evil.example/', '//evil.example/x', '/\\evil.example', '\\\\evil.example',
      'javascript:alert(1)', 'http://localhost:9999/x', 'data:text/html,x', 'http://127.0.0.1:8080/events']) {
      expect(safeNext(bad, O), bad).toBe('/events');
    }
  });

  it('refuses paths that normalise to "//host" (dot segments, backslashes, encoded dots)', () => {
    for (const bad of ['/.//evil.com', '/..//evil.com', '/%2e//evil.com', '/%2E%2E//evil.com', '/a/..//evil.com',
      '/.\\/evil.com', '/%2e\\/evil.com']) {
      expect(safeNext(bad, O), bad).toBe('/events');
    }
  });

  it('never sends the user back to /login (loop)', () => {
    expect(safeNext('/login', O)).toBe('/events');
    expect(safeNext('/login?next=%2Flogin', O)).toBe('/events');
    expect(safeNext('/login/', O)).toBe('/events');
  });
});

describe('URL builders', () => {
  it('loginUrl encodes next', () => {
    expect(loginUrl('/checkout/abc?x=1')).toBe('/login?next=%2Fcheckout%2Fabc%3Fx%3D1');
  });

  it('waitingUrl returns to the checkout of the event', () => {
    expect(waitingUrl('dem-nhac-mua-ha')).toBe('/waiting?return=/checkout/dem-nhac-mua-ha');
  });

  it('slugFrom reads a valid slug after the prefix, else null', () => {
    expect(slugFrom('/events/dem-nhac-mua-ha', '/events/')).toBe('dem-nhac-mua-ha');
    expect(slugFrom('/events/dem-nhac-mua-ha/', '/events/')).toBe('dem-nhac-mua-ha');
    expect(slugFrom('/checkout/a1-b2', '/checkout/')).toBe('a1-b2');
    expect(slugFrom('/events/', '/events/')).toBeNull();
    expect(slugFrom('/events/Bad_Slug', '/events/')).toBeNull();
    expect(slugFrom('/events/a/b', '/events/')).toBeNull();
    expect(slugFrom('/other/abc', '/events/')).toBeNull();
  });
});

describe('movedEventPath (an old event link followed by a 301)', () => {
  it('gives the new page URL, keeping query and hash', () => {
    expect(movedEventPath('dem-cu', 'dem-moi')).toBe('/events/dem-moi');
    expect(movedEventPath('dem-cu', 'dem-moi', '?ref=fb', '#ve')).toBe('/events/dem-moi?ref=fb#ve');
  });
  it('null when unchanged or the answer is not a slug', () => {
    expect(movedEventPath('dem', 'dem')).toBeNull();
    for (const bad of ['', '../x', '//evil.example', 'Dem', 'a/b']) expect(movedEventPath('dem', bad), bad).toBeNull();
  });
});

import { paymentResultUrl, safePayUrl } from '../src/nav.js';

describe('payment redirect targets', () => {
  const origin = 'http://localhost:8080';
  it('the gateway: https anywhere, http only on this origin (the dev mock page)', () => {
    expect(safePayUrl('https://sandbox.vnpayment.vn/paymentv2/vpcpay.html?a=1', origin)).toBe('https://sandbox.vnpayment.vn/paymentv2/vpcpay.html?a=1');
    expect(safePayUrl('http://localhost:8080/v1/payments/mock/pay?ref=ABC', origin)).toBe('http://localhost:8080/v1/payments/mock/pay?ref=ABC');
    expect(safePayUrl('/v1/payments/mock/pay?ref=ABC', origin)).toBe('http://localhost:8080/v1/payments/mock/pay?ref=ABC');
    for (const bad of ['javascript:alert(1)', 'http://evil.example/pay', 'data:text/html,x', '', null, undefined]) {
      expect(safePayUrl(bad, origin), String(bad)).toBeNull();
    }
  });
  it('the result page of an order', () => {
    expect(paymentResultUrl('0b7c-1')).toBe('/payment-result?orderId=0b7c-1');
    expect(paymentResultUrl('a&b')).toBe('/payment-result?orderId=a%26b');
  });
});
