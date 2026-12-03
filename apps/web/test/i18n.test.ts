import { describe, expect, it } from 'vitest';
import { ApiError } from '../src/api.js';
import { EN, VI, errorMessage, pickStrings, canonicalCode } from '../src/i18n.js';

describe('i18n', () => {
  it('Vietnamese by default, English for en-*', () => {
    expect(pickStrings('vi-VN')).toBe(VI);
    expect(pickStrings(undefined)).toBe(VI);
    expect(pickStrings('en-US')).toBe(EN);
  });

  it('maps spec 04 §3.3 codes with their details', () => {
    expect(errorMessage(VI, new ApiError(400, 'OTP_INVALID', { attemptsLeft: 2 }))).toBe('Mã không đúng. Còn 2 lần thử.');
    expect(errorMessage(VI, new ApiError(400, 'OTP_EXPIRED'))).toBe('Mã đã hết hạn. Hãy gửi lại mã mới.');
    expect(errorMessage(VI, new ApiError(429, 'OTP_LOCKED', { retryAfter: 900 }, 900))).toBe('Bạn nhập sai quá nhiều lần. Thử lại sau 15 phút.');
    expect(errorMessage(VI, new ApiError(429, 'RATE_LIMITED', { retryAfter: 42 }, 42))).toBe('Bạn thao tác quá nhanh. Thử lại sau 42 giây.');
    expect(errorMessage(VI, new ApiError(403, 'ADMISSION_REQUIRED'))).toBe('Sự kiện đang đông, bạn cần vào hàng chờ.');
    expect(errorMessage(VI, new ApiError(403, 'ADMISSION_EXPIRED'))).toBe('Sự kiện đang đông, bạn cần vào hàng chờ.');
    expect(errorMessage(EN, new ApiError(400, 'OTP_INVALID', { attemptsLeft: 1 }))).toBe('Wrong code. 1 attempt left.');
  });

  it('unknown codes and network errors get a plain message with a reference', () => {
    expect(errorMessage(VI, new ApiError(500, 'INTERNAL'))).toBe('Hệ thống đang gặp sự cố tạm thời. Vui lòng thử lại sau ít phút (mã tham chiếu INTERNAL).');
    expect(errorMessage(VI, new ApiError(400, 'WEIRD'))).toBe('Đã có lỗi xảy ra. Vui lòng thử lại; nếu vẫn lỗi, hãy liên hệ hỗ trợ kèm mã tham chiếu WEIRD.');
    expect(errorMessage(VI, new ApiError(0, 'NETWORK'))).toBe('Mất kết nối. Kiểm tra mạng rồi thử lại.');
    expect(errorMessage(VI, new Error('x'))).toBe('Đã có lỗi xảy ra. Vui lòng thử lại; nếu vẫn lỗi, hãy liên hệ hỗ trợ kèm mã tham chiếu UNKNOWN.');
  });

  it('503 SERVICE_UNAVAILABLE names the Retry-After wait; without one it says "ít phút"', () => {
    expect(errorMessage(VI, new ApiError(503, 'SERVICE_UNAVAILABLE', {}, 12))).toBe('Hệ thống đang quá tải. Thử lại sau 12 giây.');
    expect(errorMessage(VI, new ApiError(503, 'SERVICE_UNAVAILABLE'))).toBe('Hệ thống đang quá tải. Vui lòng thử lại sau ít phút.');
    expect(errorMessage(EN, new ApiError(503, 'SERVICE_UNAVAILABLE', {}, 5))).toBe('We are overloaded right now. Try again in 5 s.');
  });

  it('an edge answer without a JSON body reads by its status (429, 503), never as a raw HTTP code', () => {
    expect(canonicalCode(new ApiError(429, 'HTTP_429'))).toBe('RATE_LIMITED');
    expect(canonicalCode(new ApiError(503, 'HTTP_503'))).toBe('SERVICE_UNAVAILABLE');
    expect(canonicalCode(new ApiError(409, 'ACTIVE_ORDER_EXISTS'))).toBe('ACTIVE_ORDER_EXISTS');
    expect(errorMessage(VI, new ApiError(429, 'HTTP_429', {}, 7))).toBe('Bạn thao tác quá nhanh. Thử lại sau 7 giây.');
    expect(errorMessage(VI, new ApiError(503, 'HTTP_503', {}, 30))).toBe('Hệ thống đang quá tải. Thử lại sau 30 giây.');
    expect(errorMessage(VI, new ApiError(429, 'SOMETHING_NEW', {}, 3))).toBe('Bạn thao tác quá nhanh. Thử lại sau 3 giây.');
    expect(errorMessage(VI, new ApiError(502, 'HTTP_502'))).toMatch(/^Hệ thống đang gặp sự cố tạm thời/);
  });

  it('409 ADMISSION_USED (one admission → one order): the same words as the checkout, in both languages', () => {
    expect(errorMessage(VI, new ApiError(409, 'ADMISSION_USED'))).toBe('Lượt vào này đã có một đơn hàng. Xem đơn trong mục Vé của tôi; muốn mua thêm, hãy vào lại hàng chờ.');
    expect(errorMessage(EN, new ApiError(409, 'ADMISSION_USED'))).toBe('This turn in the queue already has an order. See it in My tickets; to buy more, join the queue again.');
  });
});
