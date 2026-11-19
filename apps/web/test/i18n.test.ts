import { describe, expect, it } from 'vitest';
import { ApiError } from '../src/api.js';
import { EN, VI, errorMessage, pickStrings } from '../src/i18n.js';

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

  it('unknown codes and network errors get the generic message with a reference', () => {
    expect(errorMessage(VI, new ApiError(500, 'INTERNAL'))).toBe('Đã có lỗi xảy ra. Mã tham chiếu: INTERNAL.');
    expect(errorMessage(VI, new ApiError(0, 'NETWORK'))).toBe('Mất kết nối. Kiểm tra mạng rồi thử lại.');
    expect(errorMessage(VI, new Error('x'))).toBe('Đã có lỗi xảy ra. Mã tham chiếu: UNKNOWN.');
  });
});
