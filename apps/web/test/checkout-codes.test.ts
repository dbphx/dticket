import { describe, expect, it } from 'vitest';
import { ApiError } from '../src/api.js';
import { checkoutMessage, holdRetryMs, spendsAdmission } from '../src/checkout-codes.js';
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

describe('SALES_CLOSED reasons', () => {
  it('STOPPED (staff stopped the event sale) names the event, vi and en', () => {
    const e = new ApiError(409, 'SALES_CLOSED', { reason: 'STOPPED' });
    expect(checkoutMessage(VI, e)).toBe('Sự kiện đã ngừng bán.');
    expect(checkoutMessage(EN, e)).toBe('Sales for this event have stopped.');
    expect(checkoutMessage(VI, new ApiError(409, 'SALES_CLOSED', { reason: 'NOT_ON_SALE' }))).toBe('Loại vé này đã ngừng bán.');
  });
});
