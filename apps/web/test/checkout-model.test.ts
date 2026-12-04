import { describe, expect, it } from 'vitest';
import { ApiError } from '../src/api.js';
import { CHECKOUT_VI, checkoutMessage, holdRetryMs, spendsAdmission, unavailableSeatIds } from '../src/checkout-codes.js';
import { orderBody, selectionTotal, validBuyerEmail, type CatalogShow } from '../src/checkout-model.js';
import { EN, VI } from '../src/i18n.js';

const show: CatalogShow = {
  id: 'show-1', name: null, startsAt: '2026-12-01T12:00:00Z', venueName: 'V',
  ticketTypes: [
    { id: 'ga', code: 'GA', name: 'Vé thường', mode: 'GA', onSale: true, price: 500000, available: 10 },
    { id: 'vip', code: 'VIP', name: 'VIP', mode: 'SEATED', onSale: true, price: 1500000, available: null },
  ],
};

describe('checkout: the order body and total', () => {
  it('GA quantities → items (zero quantities dropped), seats → seats', () => {
    expect(orderBody('show-1', new Map([['ga', 2], ['x', 0]]), [])).toEqual({ showId: 'show-1', items: [{ ticketTypeId: 'ga', qty: 2 }] });
    expect(orderBody('show-1', new Map(), ['s2', 's1'])).toEqual({ showId: 'show-1', seats: ['s2', 's1'] });
    expect(orderBody('show-1', new Map([['ga', 1]]), ['s1'])).toEqual({ showId: 'show-1', items: [{ ticketTypeId: 'ga', qty: 1 }], seats: ['s1'] });
    expect(orderBody('show-1', new Map(), [])).toBeNull();
  });
  it('total = Σ qty × price + seat prices by their ticket type', () => {
    expect(selectionTotal(show, new Map([['ga', 2]]), [{ ticketTypeId: 'vip' }, { ticketTypeId: 'vip' }])).toBe(4_000_000);
    expect(selectionTotal(show, new Map(), [{ ticketTypeId: null }])).toBe(0);
  });
});

describe('checkout codes', () => {
  it('every buyer-facing order / payment code has a Vietnamese message', () => {
    const codes = ['SOLD_OUT', 'INSUFFICIENT_QUANTITY', 'SEAT_UNAVAILABLE', 'SEATS_NOT_AVAILABLE_TOGETHER', 'QUANTITY_LIMIT_EXCEEDED',
      'ACTIVE_ORDER_EXISTS', 'SALES_CLOSED', 'PHONE_NOT_VERIFIED', 'BOT_CHECK_FAILED', 'BOT_CHECK_UNAVAILABLE', 'BOT_CHECK_PENDING',
      'INVALID_SEAT_SELECTION', 'TICKET_TYPE_NOT_FOUND', 'IDEMPOTENCY_KEY_REQUIRED', 'IDEMPOTENCY_KEY_REUSED', 'IDEMPOTENCY_IN_PROGRESS',
      'ORDER_NOT_FOUND', 'ORDER_NOT_PENDING', 'PAYMENT_ATTEMPT_FAILED', 'PAYMENT_METHOD_UNAVAILABLE', 'HOLD_ABOUT_TO_EXPIRE',
      'PAYMENT_PROVIDER_UNAVAILABLE', 'TOO_MANY_ATTEMPTS', 'HOLD_EXPIRED', 'SHOW_CANCELLED', 'ACCOUNT_BLOCKED', 'VALIDATION_FAILED',
      'PAYMENT_FAILED', 'SHOW_NOT_FOUND'];
    for (const c of codes) {
      expect(CHECKOUT_VI[c], c).toBeTypeOf('function');
      const m = checkoutMessage(VI, new ApiError(409, c, {}));
      expect(m, c).not.toMatch(/Mã tham chiếu/);
      expect(checkoutMessage(EN, new ApiError(409, c, {})), c).not.toMatch(/Reference:/);
    }
  });
  it('a server-side 503 BOT_CHECK_UNAVAILABLE does not blame the ad-blocker; the browser-side one does (GO-API-132)', () => {
    const down = checkoutMessage(VI, new ApiError(503, 'BOT_CHECK_UNAVAILABLE', {}));
    expect(down).toBe(CHECKOUT_VI.BOT_CHECK_DOWN!({}, null));
    expect(down).not.toMatch(/quảng cáo/);
    expect(checkoutMessage(EN, new ApiError(503, 'BOT_CHECK_UNAVAILABLE', {}))).not.toMatch(/ad blocker/);
    expect(checkoutMessage(VI, new Error('BOT_CHECK_UNAVAILABLE'))).toMatch(/quảng cáo/);
  });
  it('details make the message precise', () => {
    expect(checkoutMessage(VI, new ApiError(422, 'QUANTITY_LIMIT_EXCEEDED', { scope: 'ORDER_MAX', limit: 4 }))).toBe('Mỗi đơn tối đa 4 vé.');
    // 01 §5.4: details.remaining (only when ≤ max_per_order)
    expect(checkoutMessage(VI, new ApiError(409, 'INSUFFICIENT_QUANTITY', { remaining: 3 }))).toBe('Chỉ còn 3 vé cho loại này.');
    expect(checkoutMessage(EN, new ApiError(409, 'INSUFFICIENT_QUANTITY', { remaining: 3 }))).toBe('Only 3 tickets left of this type.');
    expect(checkoutMessage(VI, new ApiError(409, 'INSUFFICIENT_QUANTITY', {}))).toBe('Không còn đủ vé cho số lượng bạn chọn.');
    expect(checkoutMessage(VI, new ApiError(409, 'INSUFFICIENT_QUANTITY', { available: 3 }))).toBe('Không còn đủ vé cho số lượng bạn chọn.');
    expect(checkoutMessage(VI, new ApiError(409, 'SEAT_UNAVAILABLE', { unavailableSeatIds: ['a'] }))).toBe('Một số ghế vừa có người chọn. Vui lòng chọn ghế khác.');
  });
  it('falls back to the shared messages (queue codes, network, unknown)', () => {
    expect(checkoutMessage(VI, new ApiError(0, 'NETWORK'))).toBe(VI.network);
    expect(checkoutMessage(VI, new ApiError(403, 'ADMISSION_EXPIRED'))).toBe('Sự kiện đang đông, bạn cần vào hàng chờ.');
    expect(checkoutMessage(VI, new ApiError(500, 'WHAT'))).toBe('Hệ thống đang gặp sự cố tạm thời. Vui lòng thử lại sau ít phút (mã tham chiếu WHAT).');
  });
  it('unavailableSeatIds reads details.unavailableSeatIds (strings only)', () => {
    expect(unavailableSeatIds(new ApiError(409, 'SEAT_UNAVAILABLE', { unavailableSeatIds: ['a', 2, 'b'] }))).toEqual(['a', 'b']);
    expect(unavailableSeatIds(new ApiError(409, 'SOLD_OUT'))).toEqual([]);
  });
  it('the admission rules are unchanged', () => {
    expect(spendsAdmission(new ApiError(403, 'ADMISSION_EXPIRED'))).toBe(true);
    expect(spendsAdmission(new ApiError(409, 'ACTIVE_ORDER_EXISTS', { orderId: 'o' }))).toBe(false);
    expect(holdRetryMs(new ApiError(429, 'HOLD_BUDGET_EXCEEDED', { retryAfterMs: 10 }))).toBe(10);
  });
});

describe('validBuyerEmail', () => {
  it('accepts a basic address, trims spaces, refuses the rest (control characters included)', () => {
    expect(validBuyerEmail(' a.b+c@sub.example.com ')).toBe('a.b+c@sub.example.com');
    for (const bad of ['', 'x', 'a@b', '@c.com', 'a@.com', 'a@c.', 'a@@c.com', 'a b@c.com', 'a@c.com\r\nBcc: x@y.z', 'a@c.com\n', 'a\t@c.com', 'a@c..com', 'a\u0085@c.com', 'a@c.com\u2028', 'a\u2029@c.com', 'é@c.com', 'a@c.com\ufffd', 'a＠c.com', `${'a'.repeat(250)}@c.com`]) {
      expect(validBuyerEmail(bad), JSON.stringify(bad)).toBeNull();
    }
  });
});
