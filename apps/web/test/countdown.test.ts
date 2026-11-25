import { describe, expect, it } from 'vitest';
import { countdown, formatMoney } from '../src/format.js';

describe('countdown to the hold expiry', () => {
  it('mm:ss, rounded up, never negative', () => {
    expect(countdown(600_000)).toBe('10:00');
    expect(countdown(522_001)).toBe('08:43');
    expect(countdown(59_000)).toBe('00:59');
    expect(countdown(1)).toBe('00:01');
    expect(countdown(0)).toBe('00:00');
    expect(countdown(-5_000)).toBe('00:00');
    expect(countdown(Number.NaN)).toBe('00:00');
  });
  it('h:mm:ss past an hour', () => {
    expect(countdown(3_600_000)).toBe('1:00:00');
    expect(countdown(3_725_000)).toBe('1:02:05');
  });
});

describe('money on the wire (string of digits)', () => {
  it('formats strings and numbers as VND', () => {
    expect(formatMoney('1500000').replace(/\s/g, ' ')).toBe(formatMoney(1500000).replace(/\s/g, ' '));
    expect(formatMoney('1500000')).toContain('1.500.000');
    expect(formatMoney('abc')).toBe('—');
  });
});
