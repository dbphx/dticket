import { describe, expect, it } from 'vitest';
import { errorMessage, formatVnd, fromVnInput, parseVnd, statusLabel, toVnInput } from '../src/format.js';
import { ApiError } from '../src/api.js';

describe('Vietnam wall-clock inputs', () => {
  it('shows an instant as a datetime-local value in Asia/Ho_Chi_Minh', () => {
    expect(toVnInput('2026-12-01T12:30:00Z')).toBe('2026-12-01T19:30');
    expect(toVnInput(null)).toBe('');
  });
  it('reads a datetime-local value as Vietnam time', () => {
    expect(fromVnInput('2026-12-01T19:30')).toBe('2026-12-01T19:30:00+07:00');
    expect(fromVnInput('')).toBeNull();
    expect(fromVnInput('nope')).toBeNull();
  });
});

describe('money', () => {
  it('formats and parses VND', () => {
    expect(formatVnd(1500000)).toMatch(/1\.500\.000/);
    expect(parseVnd('1.500.000')).toBe(1500000);
    expect(parseVnd(' 300000 ₫')).toBe(300000);
    expect(parseVnd('')).toBeNull();
    expect(parseVnd('abc')).toBeNull();
  });
});

describe('labels and errors', () => {
  it('names every event status', () => {
    for (const s of ['DRAFT', 'PUBLISHED', 'ON_SALE', 'SOLD_OUT', 'ENDED', 'CANCELLED']) {
      expect(statusLabel(s)).not.toBe(s);
    }
  });
  it('explains API errors in Vietnamese, with the field issues', () => {
    expect(errorMessage(new ApiError(409, 'CAPACITY_BELOW_COMMITTED', { committed: 50 }))).toContain('50');
    expect(errorMessage(new ApiError(409, 'PUBLISH_PRECONDITION', { missing: ['SCHEDULED_SHOW', 'SALE_OPENS_AT'] })))
      .toMatch(/suất diễn.*giờ mở bán/s);
    expect(errorMessage(new ApiError(400, 'VALIDATION_FAILED', { issues: ['title: length must be 3..200'] }))).toContain('title');
    expect(errorMessage(new ApiError(500, 'SOMETHING_NEW'))).toContain('SOMETHING_NEW');
    expect(errorMessage(new Error('Failed to fetch'))).toMatch(/kết nối/);
  });
  it('explains ADMIN_BUSY_RETRY (event locked by buyers: retry in a few seconds)', () => {
    const m = errorMessage(new ApiError(503, 'ADMIN_BUSY_RETRY'));
    expect(m).not.toContain('ADMIN_BUSY_RETRY');
    expect(m).toMatch(/vài giây/);
  });
});

describe('overload and rate limits (GO-API-125)', () => {
  it('says how long to wait when the server named it', () => {
    expect(errorMessage(new ApiError(503, 'SERVICE_UNAVAILABLE', {}, 15))).toBe('Hệ thống đang quá tải, thử lại sau 15 giây.');
    expect(errorMessage(new ApiError(503, 'HTTP_503'))).toBe('Hệ thống đang quá tải, thử lại sau ít phút.');
    expect(errorMessage(new ApiError(429, 'HTTP_429', {}, 3))).toBe('Thao tác quá nhanh, thử lại sau 3 giây.');
    expect(errorMessage(new ApiError(429, 'RATE_LIMITED', { retryAfter: 20 }))).toBe('Thao tác quá nhanh, thử lại sau 20 giây.');
  });
});
