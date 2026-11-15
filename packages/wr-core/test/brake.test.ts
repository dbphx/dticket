import { describe, it, expect } from 'vitest';
import { nextBrake, type BrakeState, type Health } from '../src/index.js';

const T = 1_000_000;
const st = (o: Partial<BrakeState> = {}): BrakeState => ({ factor: 1, lastChangeMs: T - 100_000, zeroSinceMs: null, okSinceMs: null, ...o });
const h = (o: Partial<Health> = {}, ts = T): Health => ({ holdP95Ms: 100, pgCpu: 40, api5xxPct: 0, ts, ...o });

describe('nextBrake', () => {
  it('drops to 0 when api5xx > 2%', () => {
    const n = nextBrake(st(), h({ api5xxPct: 2.5 }), T);
    expect(n.factor).toBe(0);
    expect(n.zeroSinceMs).toBe(T);
    expect(n.lastChangeMs).toBe(T);
  });
  it('x0.7 floored at 0.2 on hold p95 > 500 or pgCpu > 75', () => {
    expect(nextBrake(st(), h({ holdP95Ms: 501 }), T).factor).toBeCloseTo(0.7);
    expect(nextBrake(st(), h({ pgCpu: 76 }), T).factor).toBeCloseTo(0.7);
    expect(nextBrake(st({ factor: 0.25 }), h({ pgCpu: 76 }), T).factor).toBe(0.2);
    expect(nextBrake(st({ factor: 0.2 }), h({ pgCpu: 76 }), T).factor).toBe(0.2);
    expect(nextBrake(st(), h({ holdP95Ms: 500, pgCpu: 75 }), T).factor).toBe(1);
  });
  it('multiplies once per call (per evaluation)', () => {
    let s = st();
    s = nextBrake(s, h({ pgCpu: 90 }, T), T);
    s = nextBrake(s, h({ pgCpu: 90 }, T + 5000), T + 5000);
    expect(s.factor).toBeCloseTo(0.49);
  });
  it('recovers +0.1 per 30s up to 1.0', () => {
    let s = st({ factor: 0.5, lastChangeMs: T });
    s = nextBrake(s, h({}, T + 29_000), T + 29_000);
    expect(s.factor).toBe(0.5);
    s = nextBrake(s, h({}, T + 30_000), T + 30_000);
    expect(s.factor).toBeCloseTo(0.6);
    s = nextBrake(s, h({}, T + 35_000), T + 35_000);
    expect(s.factor).toBeCloseTo(0.6);
    s = nextBrake(s, h({}, T + 60_000), T + 60_000);
    expect(s.factor).toBeCloseTo(0.7);
    const top = nextBrake(st({ factor: 0.95, lastChangeMs: 0 }), h(), T);
    expect(top.factor).toBe(1);
  });
  it('after 0, stays 0 until 5xx < 1% for 60s, then restarts at 0.2', () => {
    let s = nextBrake(st(), h({ api5xxPct: 5 }), T);
    expect(s.factor).toBe(0);
    let t = T + 5000;
    s = nextBrake(s, h({ api5xxPct: 0.5 }, t), t); // ok starts
    expect(s.factor).toBe(0);
    expect(s.okSinceMs).toBe(t);
    const okStart = t;
    for (t += 5000; t < okStart + 60_000; t += 5000) {
      s = nextBrake(s, h({ api5xxPct: 0.5 }, t), t);
      expect(s.factor).toBe(0);
    }
    // a blip in 1..2% resets the ok window and keeps 0
    s = nextBrake(s, h({ api5xxPct: 1.5 }, t), t);
    expect(s.factor).toBe(0);
    expect(s.okSinceMs).toBeNull();
    const ok2 = t + 5000;
    s = nextBrake(s, h({ api5xxPct: 0.1 }, ok2), ok2);
    s = nextBrake(s, h({ api5xxPct: 0.1 }, ok2 + 60_000), ok2 + 60_000);
    expect(s.factor).toBe(0.2);
    expect(s.zeroSinceMs).toBeNull();
    expect(s.lastChangeMs).toBe(ok2 + 60_000);
  });
  it('holds factor when health is older than 30s or null', () => {
    const s = st({ factor: 0.4 });
    expect(nextBrake(s, h({ api5xxPct: 9 }, T - 30_001), T)).toEqual(s);
    expect(nextBrake(s, null, T)).toEqual(s);
  });
});
