import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ApiError } from '../src/api.js';
import { POLL_EVERY_MS, POLL_MAX_MS, pollOrder, resultState, type ResultOrder } from '../src/result-state.js';

const order = (status: string, o: Partial<ResultOrder> = {}): ResultOrder => ({ orderId: 'o1', status, eventSlug: 'ev', payments: [], refunds: [], ...o });

describe('payment result: the state per order status', () => {
  it('PAID → success, final', () => {
    expect(resultState(order('PAID'), 0)).toEqual({ kind: 'paid', final: true, refund: null });
    expect(resultState(order('FULFILLED'), 0).kind).toBe('paid');
  });
  it('EXPIRED / CANCELLED → message, final; with a refund → "đã hoàn tiền" / being refunded', () => {
    expect(resultState(order('EXPIRED'), 0)).toEqual({ kind: 'expired', final: true, refund: null });
    expect(resultState(order('CANCELLED'), 0)).toEqual({ kind: 'cancelled', final: true, refund: null });
    expect(resultState(order('CANCELLED', { refunds: [{ kind: 'LATE_PAYMENT', status: 'SUCCEEDED' }] }), 0).refund).toBe('done');
    expect(resultState(order('EXPIRED', { refunds: [{ kind: 'LATE_PAYMENT', status: 'APPROVED' }] }), 0).refund).toBe('pending');
    expect(resultState(order('EXPIRED', { refunds: [{ kind: 'LATE_PAYMENT', status: 'REJECTED' }] }), 0).refund).toBeNull();
  });
  it('REFUNDED / PARTIALLY_REFUNDED → refunded, final', () => {
    expect(resultState(order('REFUNDED'), 0)).toEqual({ kind: 'refunded', final: true, refund: 'done' });
    expect(resultState(order('PARTIALLY_REFUNDED'), 0).kind).toBe('refunded');
  });
  it('PENDING_PAYMENT → waiting; the last attempt FAILED → failed (pay again), still polled', () => {
    expect(resultState(order('PENDING_PAYMENT'), 0)).toEqual({ kind: 'pending', final: false, refund: null });
    const failed = order('PENDING_PAYMENT', { payments: [{ status: 'SUCCEEDED' }, { status: 'FAILED' }] });
    expect(resultState(failed, 0)).toEqual({ kind: 'failed', final: false, refund: null });
    expect(resultState(order('PENDING_PAYMENT', { payments: [{ status: 'EXPIRED' }] }), 0).kind).toBe('failed');
  });
  it('a FAILED last attempt stays "failed" (pay again) past the 2-minute mark, and polling stops there', () => {
    const failed = order('PENDING_PAYMENT', { payments: [{ status: 'FAILED' }] });
    expect(resultState(failed, POLL_MAX_MS)).toEqual({ kind: 'failed', final: true, refund: null });
    expect(resultState(failed, POLL_MAX_MS + 60_000).kind).toBe('failed');
  });
  it('still pending after 2 minutes → "waiting for the gateway", final (polling stops)', () => {
    expect(resultState(order('PENDING_PAYMENT'), POLL_MAX_MS)).toEqual({ kind: 'slow', final: true, refund: null });
  });
});

describe('payment result: polling', () => {
  beforeEach(() => { vi.useFakeTimers(); });
  afterEach(() => { vi.useRealTimers(); });

  it('every 2 s until a final status', async () => {
    const seq = ['PENDING_PAYMENT', 'PENDING_PAYMENT', 'PAID'];
    const get = vi.fn(async () => order(seq.shift() ?? 'PAID'));
    const seen: string[] = [];
    const done = pollOrder({ get, onState: (s) => seen.push(s.kind) });
    await vi.advanceTimersByTimeAsync(0);
    expect(get).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(POLL_EVERY_MS);
    expect(get).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(POLL_EVERY_MS);
    expect(get).toHaveBeenCalledTimes(3);
    await done;
    await vi.advanceTimersByTimeAsync(10 * POLL_EVERY_MS);
    expect(get).toHaveBeenCalledTimes(3);
    expect(seen).toEqual(['pending', 'pending', 'paid']);
  });

  it('stops after 2 minutes (slow)', async () => {
    const get = vi.fn(async () => order('PENDING_PAYMENT'));
    const seen: string[] = [];
    const done = pollOrder({ get, onState: (s) => seen.push(s.kind) });
    await vi.advanceTimersByTimeAsync(POLL_MAX_MS + 5 * POLL_EVERY_MS);
    await done;
    expect(seen.at(-1)).toBe('slow');
    expect(get.mock.calls.length).toBeLessThanOrEqual(POLL_MAX_MS / POLL_EVERY_MS + 2);
  });

  it('a failed attempt polled to the end: the last state is "failed", final', async () => {
    const get = vi.fn(async () => order('PENDING_PAYMENT', { payments: [{ status: 'FAILED' }] }));
    const seen: { kind: string; final: boolean }[] = [];
    const done = pollOrder({ get, onState: (s) => seen.push(s) });
    await vi.advanceTimersByTimeAsync(POLL_MAX_MS + 5 * POLL_EVERY_MS);
    await done;
    expect(seen.at(-1)).toEqual({ kind: 'failed', final: true, refund: null });
    const calls = get.mock.calls.length;
    await vi.advanceTimersByTimeAsync(10 * POLL_EVERY_MS);
    expect(get.mock.calls.length).toBe(calls); // stopped
  });

  it('2 minutes without one answer: onNoAnswer, then stop', async () => {
    const get = vi.fn(async () => { throw new ApiError(0, 'NETWORK'); });
    const none = vi.fn();
    const done = pollOrder({ get, onState: () => {}, onNoAnswer: none });
    await vi.advanceTimersByTimeAsync(POLL_MAX_MS + 5 * POLL_EVERY_MS);
    await done;
    expect(none).toHaveBeenCalledTimes(1);
  });

  it('honours 429 Retry-After, keeps going on network errors, stops on 404', async () => {
    const answers: Array<() => ResultOrder> = [
      () => { throw new ApiError(429, 'RATE_LIMITED', {}, 7); },
      () => { throw new ApiError(0, 'NETWORK'); },
      () => order('PAID'),
    ];
    const get = vi.fn(async () => answers.shift()!());
    const errors: string[] = [];
    const done = pollOrder({ get, onState: () => {}, onError: (e) => errors.push((e as ApiError).code) });
    await vi.advanceTimersByTimeAsync(0);
    expect(get).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(6_900);
    expect(get).toHaveBeenCalledTimes(1); // waited Retry-After (7 s), not 2 s
    await vi.advanceTimersByTimeAsync(200);
    expect(get).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(POLL_EVERY_MS);
    expect(get).toHaveBeenCalledTimes(3);
    await done;
    expect(errors).toEqual(['RATE_LIMITED', 'NETWORK']);

    const gone = vi.fn(async () => { throw new ApiError(404, 'ORDER_NOT_FOUND'); });
    const fatal: string[] = [];
    await pollOrder({ get: gone, onState: () => {}, onError: (e) => fatal.push((e as ApiError).code) });
    expect(gone).toHaveBeenCalledTimes(1);
    expect(fatal).toEqual(['ORDER_NOT_FOUND']);
  });
});
