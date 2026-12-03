import { describe, expect, it } from 'vitest';
import { RETRY_AFTER_MAX_S, parseRetryAfter } from '../src/queue-client.js';

// Retry-After (RFC 9110 §10.2.3): delta-seconds or an HTTP-date; anything else means "no wait named".
describe('parseRetryAfter', () => {
  const NOW = Date.parse('2026-12-03T15:00:00Z');
  it('delta-seconds', () => {
    expect(parseRetryAfter('12', NOW)).toBe(12);
    expect(parseRetryAfter(' 7 ', NOW)).toBe(7);
    expect(parseRetryAfter('2.4', NOW)).toBe(3);
  });
  it('an HTTP-date, counted from now', () => {
    expect(parseRetryAfter('Thu, 03 Dec 2026 15:00:30 GMT', NOW)).toBe(30);
    expect(parseRetryAfter('Thu, 03 Dec 2026 14:59:00 GMT', NOW)).toBeNull(); // already past
  });
  it('garbage, empty or missing → no wait', () => {
    for (const v of ['soon', 'abc123', '1e9', '0x10', '', '   ', null, undefined]) expect(parseRetryAfter(v, NOW), String(v)).toBeNull();
  });
  it('negative or zero → no wait', () => {
    expect(parseRetryAfter('-5', NOW)).toBeNull();
    expect(parseRetryAfter('0', NOW)).toBeNull();
  });
  it('a huge value is cut to 300 s (never locks a button or stalls a poll)', () => {
    expect(RETRY_AFTER_MAX_S).toBe(300);
    expect(parseRetryAfter('86400', NOW)).toBe(300);
    expect(parseRetryAfter('99999999999999999999', NOW)).toBe(300);
    expect(parseRetryAfter('Fri, 01 Jan 2100 00:00:00 GMT', NOW)).toBe(300);
    expect(parseRetryAfter('301', NOW)).toBe(300);
    expect(parseRetryAfter('300', NOW)).toBe(300);
  });
});
