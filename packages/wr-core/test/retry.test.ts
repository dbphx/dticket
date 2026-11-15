import { describe, it, expect } from 'vitest';
import { retryAfterMs } from '../src/index.js';

describe('retryAfterMs', () => {
  it('clamps to [500,5000] with +-30% jitter', () => {
    expect(retryAfterMs(0, 100, () => 0.5)).toBe(500);
    expect(retryAfterMs(1_000_000, 10, () => 0.5)).toBe(5000);
    expect(retryAfterMs(1_000_000, 10, () => 0)).toBe(3500);
    expect(retryAfterMs(1_000_000, 10, () => 1)).toBe(6500);
    expect(retryAfterMs(0, 100, () => 0)).toBe(350);
    expect(retryAfterMs(2000, 1000, () => 0.5)).toBe(2000);
  });
  it('handles effRate=0 (divides by max(effRate,1))', () => {
    expect(retryAfterMs(3, 0, () => 0.5)).toBe(3000);
    expect(retryAfterMs(100, 0, () => 0.5)).toBe(5000);
  });
});
