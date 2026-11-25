import { describe, expect, it } from 'vitest';
import { ApiError } from '../src/api.js';
import { INTENT_MAX_AGE_MS, INTENT_PREFIX, bodyHash, discardIntent, intentKey, keepsIntent } from '../src/intent.js';
import { memoryStorage } from '../src/storage.js';

const keys = (...k: string[]) => { let i = 0; return () => k[i++] ?? `k${i}`; };
const body = { showId: 's1', items: [{ ticketTypeId: 'ga', qty: 2 }] };

describe('Idempotency-Key per "Đặt vé" intent (sessionStorage, with the body hash)', () => {
  it('a retry of the same intent after a network error / 5xx / 409 IN_PROGRESS reuses the key', () => {
    const s = memoryStorage();
    const next = keys('key-1', 'key-2');
    const k1 = intentKey(s, 'order:x', body, next);
    expect(k1).toBe('key-1');
    for (const e of [new ApiError(0, 'NETWORK'), new ApiError(503, 'INVENTORY_BUSY'), new ApiError(502, 'HTTP_502'),
      new ApiError(409, 'IDEMPOTENCY_IN_PROGRESS')]) {
      expect(keepsIntent(e), e.code).toBe(true);
      // the caller keeps it: the next click with the same selection replays under the same key
      expect(intentKey(s, 'order:x', { ...body }, next)).toBe('key-1');
    }
  });

  it('a gateway create error (502 PAYMENT_PROVIDER_UNAVAILABLE) settles the intent: the key\'s attempt is FAILED', () => {
    // the server keeps answering for the same key with that FAILED attempt: the next click must be a new intent
    const s = memoryStorage();
    const next = keys('key-1', 'key-2');
    expect(intentKey(s, 'pay:o1', { method: 'MOMO' }, next)).toBe('key-1');
    const e = new ApiError(502, 'PAYMENT_PROVIDER_UNAVAILABLE');
    expect(keepsIntent(e)).toBe(false);
    discardIntent(s, 'pay:o1');
    expect(intentKey(s, 'pay:o1', { method: 'MOMO' }, next)).toBe('key-2');
    // a bare nginx 502 (no JSON) still keeps it: the request may not have reached the api
    expect(keepsIntent(new ApiError(502, 'HTTP_502'))).toBe(true);
  });

  it('the turnstile token is not part of the intent (single-use, fresh on every attempt)', () => {
    const s = memoryStorage();
    const next = keys('key-1', 'key-2');
    expect(intentKey(s, 'order:x', { ...body, turnstileToken: 'a' }, next)).toBe('key-1');
    expect(intentKey(s, 'order:x', { ...body, turnstileToken: 'b' }, next)).toBe('key-1');
    expect(bodyHash({ ...body, turnstileToken: 'a' })).toBe(bodyHash(body));
  });

  it('a definitive answer (2xx / 4xx) discards it: a stored SOLD_OUT is never replayed for a new attempt', () => {
    const s = memoryStorage();
    const next = keys('key-1', 'key-2');
    intentKey(s, 'order:x', body, next);
    for (const e of [new ApiError(409, 'SOLD_OUT'), new ApiError(409, 'SEAT_UNAVAILABLE'), new ApiError(403, 'BOT_CHECK_FAILED'),
      new ApiError(429, 'HOLD_BUDGET_EXCEEDED'), new ApiError(422, 'IDEMPOTENCY_KEY_REUSED'),
      new ApiError(409, 'PAYMENT_ATTEMPT_FAILED')]) {
      expect(keepsIntent(e), e.code).toBe(false);
    }
    discardIntent(s, 'order:x');
    expect([...Array(s.length).keys()].map((i) => s.key(i)).filter((k) => k?.startsWith(INTENT_PREFIX))).toEqual([]);
    expect(intentKey(s, 'order:x', body, next)).toBe('key-2');
  });

  it('another selection is another intent (new key)', () => {
    const s = memoryStorage();
    const next = keys('key-1', 'key-2');
    expect(intentKey(s, 'order:x', body, next)).toBe('key-1');
    expect(intentKey(s, 'order:x', { showId: 's1', items: [{ ticketTypeId: 'ga', qty: 3 }] }, next)).toBe('key-2');
  });

  it('the hash ignores key order and scopes are separate', () => {
    expect(bodyHash({ a: 1, b: [1, { c: 2, d: 3 }] })).toBe(bodyHash({ b: [1, { d: 3, c: 2 }], a: 1 }));
    expect(bodyHash({ a: [1, 2] })).not.toBe(bodyHash({ a: [2, 1] }));
    const s = memoryStorage();
    const next = keys('key-1', 'key-2');
    intentKey(s, 'order:x', body, next);
    expect(intentKey(s, 'pay:o1', { method: 'MOCK' }, next)).toBe('key-2');
  });

  it('a stored intent older than 15 min is a new intent (new key)', () => {
    const s = memoryStorage();
    const next = keys('key-1', 'key-2', 'key-3');
    const t0 = Date.parse('2026-11-25T10:00:00Z');
    expect(intentKey(s, 'order:x', body, next, t0)).toBe('key-1');
    expect(intentKey(s, 'order:x', body, next, t0 + INTENT_MAX_AGE_MS - 1)).toBe('key-1');
    expect(intentKey(s, 'order:x', body, next, t0 + INTENT_MAX_AGE_MS + 1)).toBe('key-2');
  });

  it('unreadable storage: a fresh key every time, never a crash', () => {
    const s = memoryStorage();
    s.setItem(`${INTENT_PREFIX}order:x`, '{nope');
    expect(intentKey(s, 'order:x', body, keys('fresh'))).toBe('fresh');
    expect(keepsIntent(new Error('x'))).toBe(false);
  });
});
