import { describe, expect, it } from 'vitest';
import { DEFAULT_RETURN, memoryStorage, safeReturn, sget, sset } from '../src/session.js';

const O = 'http://localhost:8080';

describe('safeReturn', () => {
  it('defaults to the demo checkout', () => {
    expect(DEFAULT_RETURN).toBe('/demo-checkout.html');
    expect(safeReturn(null, O)).toBe('/demo-checkout.html');
    expect(safeReturn('', O)).toBe('/demo-checkout.html');
  });
  it('keeps same-origin paths with query and hash', () => {
    expect(safeReturn('/events/abc?x=1#y', O)).toBe('/events/abc?x=1#y');
    expect(safeReturn(`${O}/checkout`, O)).toBe('/checkout');
  });
  it('refuses other origins and protocol tricks (no open redirect)', () => {
    for (const bad of ['https://evil.example/', '//evil.example/x', '/\\evil.example', 'javascript:alert(1)', 'http://localhost:9999/x']) {
      expect(safeReturn(bad, O)).toBe('/demo-checkout.html');
    }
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
