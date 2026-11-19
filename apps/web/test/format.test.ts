import { describe, expect, it } from 'vitest';
import { channelOf, codeDigits, formatDateTime, formatPrice, mmss } from '../src/format.js';

const sp = (s: string) => s.replace(/\s/g, ' ');

describe('formatPrice', () => {
  it('formats VND with dot groups and ₫', () => {
    expect(sp(formatPrice(500000, 'vi'))).toBe('500.000 ₫');
    expect(sp(formatPrice(1500000, 'en'))).toBe('1.500.000 ₫');
    expect(sp(formatPrice(0, 'vi'))).toBe('0 ₫');
  });
});

describe('formatDateTime (always Asia/Ho_Chi_Minh, GMT+7)', () => {
  // 2026-12-19T12:30Z = Sat 19/12/2026 19:30 in Vietnam
  const iso = '2026-12-19T12:30:00Z';
  it('vi: weekday, dd/mm/yyyy · HH:MM', () => {
    expect(formatDateTime(iso, 'vi', -420)).toBe('T7, 19/12/2026 · 19:30');
  });
  it('en', () => {
    expect(formatDateTime(iso, 'en', -420)).toBe('Sat, 19 Dec 2026 · 19:30');
  });
  it('says GMT+7 when the browser is in another time zone', () => {
    expect(formatDateTime(iso, 'vi', 0)).toBe('T7, 19/12/2026 · 19:30 (GMT+7)');
  });
  it('crosses midnight correctly', () => {
    expect(formatDateTime('2026-12-19T17:05:00Z', 'vi', -420)).toBe('CN, 20/12/2026 · 00:05');
  });
});

describe('login helpers', () => {
  it('channelOf: @ → email, otherwise sms', () => {
    expect(channelOf('a@b.vn')).toBe('email');
    expect(channelOf(' 0912 345 678 ')).toBe('sms');
  });
  it('codeDigits keeps at most 6 digits', () => {
    expect(codeDigits('12 34-56')).toBe('123456');
    expect(codeDigits('1234567')).toBe('123456');
    expect(codeDigits('ab')).toBe('');
  });
  it('mmss', () => {
    expect(mmss(60)).toBe('60');
    expect(mmss(5)).toBe('5');
    expect(mmss(0)).toBe('0');
  });
});
