import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from '../src/api.js';
import { checkoutMessage } from '../src/checkout-codes.js';
import { EN, errorMessage, VI } from '../src/i18n.js';
import { secondsLeft, showWithCountdown, stopCountdown, waitSeconds, withWait } from '../src/retry-countdown.js';

describe('the wait an error message shows', () => {
  it('reads it like the messages do', () => {
    expect(waitSeconds(new ApiError(429, 'RATE_LIMITED', {}, 12))).toBe(12);
    expect(waitSeconds(new ApiError(429, 'RATE_LIMITED', { retryAfter: 30 }, 12))).toBe(30);
    expect(waitSeconds(new ApiError(429, 'RATE_LIMITED'))).toBe(60);
    expect(waitSeconds(new ApiError(423, 'OTP_LOCKED', { retryAfter: 900 }))).toBe(900);
    expect(waitSeconds(new ApiError(429, 'HOLD_BUDGET_EXCEEDED', { retryAfterMs: 2500 }))).toBe(3);
    expect(waitSeconds(new ApiError(429, 'HOLD_BUDGET_EXCEEDED', { retryAfterMs: null }))).toBeNull(); // budget spent
    expect(waitSeconds(new ApiError(503, 'INVENTORY_BUSY', {}, 2))).toBe(2);
    expect(waitSeconds(new ApiError(409, 'IDEMPOTENCY_IN_PROGRESS'))).toBe(1);
    expect(waitSeconds(new ApiError(409, 'SOLD_OUT'))).toBeNull();
    expect(waitSeconds(new Error('x'))).toBeNull();
  });
  it('503 SERVICE_UNAVAILABLE and bare edge 429 / 503 answers count down their Retry-After', () => {
    expect(waitSeconds(new ApiError(503, 'SERVICE_UNAVAILABLE', {}, 20))).toBe(20);
    expect(waitSeconds(new ApiError(503, 'SERVICE_UNAVAILABLE'))).toBeNull(); // "ít phút": nothing to count
    expect(waitSeconds(new ApiError(503, 'HTTP_503', {}, 9))).toBe(9);
    expect(waitSeconds(new ApiError(429, 'HTTP_429', {}, 4))).toBe(4);
    expect(waitSeconds(new ApiError(429, 'SOMETHING_NEW', {}, 6))).toBe(6);
    expect(errorMessage(VI, withWait(new ApiError(503, 'SERVICE_UNAVAILABLE', {}, 20), 7))).toBe('Hệ thống đang quá tải. Thử lại sau 7 giây.');
    expect(errorMessage(EN, withWait(new ApiError(503, 'HTTP_503', {}, 20), 1))).toBe('We are overloaded right now. Try again in 1 s.');
  });
  it('the same message with fewer seconds, in vi and en', () => {
    const e = new ApiError(429, 'RATE_LIMITED', {}, 12);
    expect(errorMessage(EN, withWait(e, 11))).toBe('Too many attempts. Try again in 11 s.');
    expect(errorMessage(VI, withWait(e, 3))).toBe('Bạn thao tác quá nhanh. Thử lại sau 3 giây.');
    const h = new ApiError(429, 'HOLD_BUDGET_EXCEEDED', { retryAfterMs: 5000 });
    expect(checkoutMessage(VI, withWait(h, 4))).toContain('4 giây');
    expect(checkoutMessage(EN, withWait(new ApiError(409, 'IDEMPOTENCY_IN_PROGRESS', {}, 5), 2))).toContain('2 s');
  });
  it('seconds left round up and stop at 0', () => {
    expect(secondsLeft(10_000, 0)).toBe(10);
    expect(secondsLeft(10_000, 9_001)).toBe(1);
    expect(secondsLeft(10_000, 12_000)).toBe(0);
  });
});

describe('live countdown in an error box', () => {
  let now = 0;
  beforeEach(() => { vi.useFakeTimers(); now = 1_000_000; });
  afterEach(() => vi.useRealTimers());
  const box = () => {
    const b = document.createElement('p');
    b.setAttribute('role', 'alert');
    document.body.replaceChildren(b);
    return b;
  };
  const opts = (onDone = vi.fn()) => ({ render: (e: unknown) => errorMessage(EN, e), doneText: 'You can try again now.', onDone, now: () => now });
  const advance = (ms: number) => { now += ms; vi.advanceTimersByTime(ms); };

  it('counts 12 → 11 → … → done, silently in between, announced at the end', () => {
    const b = box();
    const o = opts();
    const deadline = showWithCountdown(b, new ApiError(429, 'RATE_LIMITED', {}, 12), o);
    expect(deadline).toBe(now + 12_000);
    expect(b.textContent).toBe('Too many attempts. Try again in 12 s.');
    expect(b.getAttribute('aria-live')).toBeNull(); // the first text is announced (role=alert)
    advance(1000);
    expect(b.textContent).toBe('Too many attempts. Try again in 11 s.');
    expect(b.getAttribute('aria-live')).toBe('off');
    advance(10_000);
    expect(b.textContent).toBe('Too many attempts. Try again in 1 s.');
    advance(1000);
    expect(b.textContent).toBe('You can try again now.');
    expect(b.getAttribute('aria-live')).toBeNull();
    expect(o.onDone).toHaveBeenCalledTimes(1);
    advance(5000);
    expect(b.textContent).toBe('You can try again now.');
  });
  it('stops when the box is cleared or another message replaces it', () => {
    const b = box();
    const o = opts();
    showWithCountdown(b, new ApiError(429, 'RATE_LIMITED', {}, 5), o);
    advance(1000);
    b.textContent = 'Another error';
    advance(10_000);
    expect(b.textContent).toBe('Another error');
    expect(o.onDone).not.toHaveBeenCalled();
    showWithCountdown(b, new ApiError(429, 'RATE_LIMITED', {}, 5), o);
    stopCountdown(b);
    advance(10_000);
    expect(b.textContent).toBe('Too many attempts. Try again in 5 s.');
  });
  it('a message without a wait does not tick', () => {
    const b = box();
    expect(showWithCountdown(b, new ApiError(409, 'SOLD_OUT'), opts())).toBeNull();
    expect(vi.getTimerCount()).toBe(0);
  });
});
