import { describe, it, expect } from 'vitest';
import fc from 'fast-check';
import { seededShuffle } from '../src/index.js';

const seed = (n: number) => Buffer.alloc(32, n);

describe('seededShuffle', () => {
  it('same seed -> same permutation; different seed -> different', () => {
    const items = Array.from({ length: 50 }, (_, i) => i);
    expect(seededShuffle(items, seed(1))).toEqual(seededShuffle(items, seed(1)));
    expect(seededShuffle(items, seed(1))).not.toEqual(seededShuffle(items, seed(2)));
  });
  it('is a permutation and does not mutate input', () =>
    fc.assert(
      fc.property(fc.array(fc.integer(), { maxLength: 200 }), fc.integer({ min: 0, max: 255 }), (arr, s) => {
        const copy = [...arr];
        const out = seededShuffle(arr, seed(s));
        expect(arr).toEqual(copy);
        expect([...out].sort((a, b) => a - b)).toEqual([...arr].sort((a, b) => a - b));
      }),
    ));
  it('rejects a seed that is not 32 bytes', () => {
    expect(() => seededShuffle([1, 2], Buffer.alloc(8))).toThrow();
  });
  // Chi-square on all 5! = 120 permutations, 20k runs, df = 119, critical (p=0.01) ~ 157.8.
  // Seeds are fixed (run i uses seed bytes derived from i), so the result is deterministic.
  it('is close to uniform (chi-square p > 0.01 over 20k runs of 5 items)', () => {
    const runs = 20_000;
    const counts = new Map<string, number>();
    for (let i = 0; i < runs; i++) {
      const s = Buffer.alloc(32);
      s.writeUInt32BE(i, 0);
      const key = seededShuffle([0, 1, 2, 3, 4], s).join('');
      counts.set(key, (counts.get(key) ?? 0) + 1);
    }
    expect(counts.size).toBe(120);
    const expected = runs / 120;
    let chi = 0;
    for (const c of counts.values()) chi += (c - expected) ** 2 / expected;
    expect(chi).toBeLessThan(157.8);
  });
});
