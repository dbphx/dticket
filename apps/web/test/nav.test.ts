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
    expect(waitingUrl('dem-nhac-mua-ha', '01900000-0000-7000-8000-000000000011')).toBe(
      '/waiting?return=/checkout/dem-nhac-mua-ha&event=01900000-0000-7000-8000-000000000011');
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

import { parseHosts, sandboxBuild } from '../src/config.js';
import { isSlug, paymentResultUrl, safePayUrl } from '../src/nav.js';

describe('payment redirect targets', () => {
  const origin = 'http://localhost:8080';
  const hosts = ['sandbox.vnpayment.vn', 'payment.momo.vn'];
  it('the gateway: this origin (mock page) or https on a configured host only', () => {
    expect(safePayUrl('https://sandbox.vnpayment.vn/paymentv2/vpcpay.html?a=1', origin, hosts)).toBe('https://sandbox.vnpayment.vn/paymentv2/vpcpay.html?a=1');
    expect(safePayUrl('https://payment.momo.vn/v2/gateway/pay?t=x', origin, hosts)).toBe('https://payment.momo.vn/v2/gateway/pay?t=x');
    expect(safePayUrl('http://localhost:8080/v1/payments/mock/pay?ref=ABC', origin, hosts)).toBe('http://localhost:8080/v1/payments/mock/pay?ref=ABC');
    expect(safePayUrl('/v1/payments/mock/pay?ref=ABC', origin, hosts)).toBe('http://localhost:8080/v1/payments/mock/pay?ref=ABC');
    for (const bad of ['javascript:alert(1)', 'http://evil.example/pay', 'https://evil.example/pay', 'http://sandbox.vnpayment.vn/x',
      'https://sandbox.vnpayment.vn.evil.example/x', 'https://u:p@payment.momo.vn/x', 'data:text/html,x', '', null, undefined]) {
      expect(safePayUrl(bad, origin, hosts), String(bad)).toBeNull();
    }
  });
  it('default hosts: production only in a production build; sandbox hosts too in dev / local images', () => {
    // GO-API-127 review: a production bundle never redirects to a sandbox host by default
    expect(parseHosts(undefined, false)).toEqual(['pay.vnpay.vn', 'payment.momo.vn']);
    expect(safePayUrl('https://sandbox.vnpaytest.vn/paymentv2/vpcpay.html?a=1', origin, parseHosts(undefined, false))).toBeNull();
    // sandbox.vnpaytest.vn: the host VNPay's sandbox sends buyers to today (sandbox report B6)
    expect(parseHosts(undefined, true)).toEqual(['pay.vnpay.vn', 'payment.momo.vn', 'sandbox.vnpayment.vn', 'sandbox.vnpaytest.vn', 'test-payment.momo.vn']);
    expect(safePayUrl('https://sandbox.vnpaytest.vn/paymentv2/vpcpay.html?a=1', origin, parseHosts(undefined, true)))
      .toBe('https://sandbox.vnpaytest.vn/paymentv2/vpcpay.html?a=1');
  });
  it('VITE_PAYMENT_HOSTS overrides the defaults in every build mode', () => {
    for (const sandbox of [true, false]) {
      expect(parseHosts(' Pay.Example.vn , bad host!, x.vn:8443', sandbox)).toEqual(['pay.example.vn', 'x.vn:8443']);
    }
  });
  it('sandbox defaults: dev server, or a local image (VITE_PAYMENT_SANDBOX=1)', () => {
    expect(sandboxBuild({ DEV: true })).toBe(true);
    expect(sandboxBuild({ DEV: false, VITE_PAYMENT_SANDBOX: '1' })).toBe(true);
    expect(sandboxBuild({ DEV: false })).toBe(false);
    expect(sandboxBuild({ DEV: false, VITE_PAYMENT_SANDBOX: '0' })).toBe(false);
  });
  it('the result page of an order', () => {
    expect(paymentResultUrl('0b7c-1')).toBe('/payment-result?orderId=0b7c-1');
    expect(paymentResultUrl('a&b')).toBe('/payment-result?orderId=a%26b');
  });
});

describe('isSlug', () => {
  it('accepts slugs only', () => {
    expect(isSlug('dem-nhac-mua-ha')).toBe(true);
    for (const bad of ['', 'A', '../x', 'a/b', 'a--b', '-a', 'x?y', null, 3]) expect(isSlug(bad), String(bad)).toBe(false);
  });
});
