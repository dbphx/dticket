import { describe, expect, it } from 'vitest';
import { ApiError } from '../src/api.js';
import { checkoutMessage, holdRetryMs, queueNotOpen, spendsAdmission } from '../src/checkout-codes.js';
import { formatDateTime } from '../src/format.js';
import { EN, VI, errorMessage } from '../src/i18n.js';

// M2: HOLD_BUDGET_EXCEEDED with details.retryAfterMs is the guard's spacing refusal (budget left): keep the
// admission and retry after the delay. Only retryAfterMs null (budget spent) sends the buyer back to the queue.
describe('checkout: which refusals spend the admission', () => {
  it('queue codes spend it', () => {
    for (const c of ['ADMISSION_REQUIRED', 'ADMISSION_EXPIRED', 'ADMISSION_INVALID']) {
      expect(spendsAdmission(new ApiError(403, c))).toBe(true);
    }
    expect(spendsAdmission(new ApiError(429, 'HOLD_BUDGET_EXCEEDED', { retryAfterMs: null }))).toBe(true);
    expect(spendsAdmission(new ApiError(429, 'HOLD_BUDGET_EXCEEDED', {}))).toBe(true);
  });

  it('a spacing refusal (retryAfterMs set) keeps it', () => {
    const e = new ApiError(429, 'HOLD_BUDGET_EXCEEDED', { retryAfterMs: 2400 }, 3);
    expect(spendsAdmission(e)).toBe(false);
    expect(holdRetryMs(e)).toBe(2400);
  });

  it('other errors keep it and are not spacing refusals', () => {
    for (const e of [new ApiError(503, 'INVENTORY_BUSY'), new ApiError(0, 'NETWORK'), new Error('x')]) {
      expect(spendsAdmission(e)).toBe(false);
      expect(holdRetryMs(e)).toBeNull();
    }
    expect(holdRetryMs(new ApiError(429, 'HOLD_BUDGET_EXCEEDED', { retryAfterMs: null }))).toBeNull();
  });

  it('says "try again shortly" for a spacing refusal, "queue again" otherwise', () => {
    expect(errorMessage(VI, new ApiError(429, 'HOLD_BUDGET_EXCEEDED', { retryAfterMs: 2400 }, 3))).toBe('Bạn đặt quá nhanh. Thử lại sau 3 giây.');
    expect(errorMessage(EN, new ApiError(429, 'HOLD_BUDGET_EXCEEDED', { retryAfterMs: 2400 }, 3))).toBe('Too many order attempts in a row. Try again in 3 s.');
    expect(errorMessage(VI, new ApiError(429, 'HOLD_BUDGET_EXCEEDED', { retryAfterMs: null }))).toBe('Bạn đã thử đặt quá nhiều lần với lượt vào này. Hãy vào lại hàng chờ.');
  });
});

// GO-API-124 F4 (W5): one admission, one live order. ADMISSION_USED (409) spends the admission: the buyer's
// order is in "Vé của tôi"; another purchase goes through the queue again.
describe('ADMISSION_USED', () => {
  it('spends the admission and points to the existing order', () => {
    const e = new ApiError(409, 'ADMISSION_USED');
    expect(spendsAdmission(e)).toBe(true);
    expect(checkoutMessage(VI, e)).toBe('Lượt vào này đã có một đơn hàng. Xem đơn trong mục Vé của tôi; muốn mua thêm, hãy vào lại hàng chờ.');
    expect(checkoutMessage(EN, e)).toBe('This turn in the queue already has an order. See it in My tickets; to buy more, join the queue again.');
  });
});

describe('SALES_CLOSED reasons', () => {
  it('STOPPED (staff stopped the event sale) names the event, vi and en', () => {
    const e = new ApiError(409, 'SALES_CLOSED', { reason: 'STOPPED' });
    expect(checkoutMessage(VI, e)).toBe('Sự kiện đã ngừng bán.');
    expect(checkoutMessage(EN, e)).toBe('Sales for this event have stopped.');
    expect(checkoutMessage(VI, new ApiError(409, 'SALES_CLOSED', { reason: 'NOT_ON_SALE' }))).toBe('Loại vé này đã ngừng bán.');
  });
  it("QUEUE_NOT_OPEN (the event's queue opens later) names the opening time, vi and en, and keeps the admission", () => {
    const opensAt = '2026-12-01T12:15:00Z';
    const e = new ApiError(409, 'SALES_CLOSED', { reason: 'QUEUE_NOT_OPEN', prequeueAt: '2026-12-01T12:00:00Z', opensAt });
    expect(checkoutMessage(VI, e)).toBe(`Hàng chờ chưa mở. Mở lúc ${formatDateTime(opensAt, 'vi')}.`);
    expect(checkoutMessage(EN, e)).toBe(`The queue is not open yet. Opens at ${formatDateTime(opensAt, 'en')}.`);
    expect(formatDateTime(opensAt, 'vi', -420)).toBe('T3, 01/12/2026 · 19:15');
    expect(queueNotOpen(e)).toBe(true);
    expect(spendsAdmission(e)).toBe(false);
    expect(queueNotOpen(new ApiError(409, 'SALES_CLOSED', { reason: 'STOPPED' }))).toBe(false);
    // no usable opensAt: still says the queue is not open
    expect(checkoutMessage(VI, new ApiError(409, 'SALES_CLOSED', { reason: 'QUEUE_NOT_OPEN' }))).toBe('Hàng chờ chưa mở.');
  });
});
