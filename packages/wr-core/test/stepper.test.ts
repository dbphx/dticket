import { describe, it, expect } from 'vitest';
import fc from 'fast-check';
import { computeStep, computeRedeemRatio, computeBacklog, type StepInput } from '../src/index.js';

const base: StepInput = { rate: 70, brakeFactor: 1, redeemRatio: 0.5, backlog: 0, active: 0, maxActive: 21000, issued: 1e6, serving: 0 };

const arbStepInput = fc.record({
  rate: fc.integer({ min: 0, max: 500 }),
  brakeFactor: fc.double({ min: 0, max: 1, noNaN: true }),
  redeemRatio: fc.double({ min: 0.2, max: 1, noNaN: true }),
  backlog: fc.integer({ min: 0, max: 100000 }),
  active: fc.integer({ min: 0, max: 30000 }),
  maxActive: fc.integer({ min: 1, max: 30000 }),
  issued: fc.integer({ min: 0, max: 2_000_000 }),
  serving: fc.integer({ min: 0, max: 2_000_000 }),
}).filter((i) => i.serving <= i.issued);

describe('computeStep', () => {
  it('step is 0 when backlog > effRate*10', () => {
    expect(computeStep({ ...base, backlog: 701 })).toBe(0);
    expect(computeStep({ ...base, backlog: 700 })).toBe(140);
  });
  it('step is 0 when active >= 0.9*maxActive', () => {
    expect(computeStep({ ...base, active: 18900 })).toBe(0);
    expect(computeStep({ ...base, active: 18899 })).toBe(140);
  });
  it('step is 0 when effRate == 0', () => {
    expect(computeStep({ ...base, brakeFactor: 0 })).toBe(0);
    expect(computeStep({ ...base, rate: 0 })).toBe(0);
  });
  it('never advances past issued', () =>
    fc.assert(fc.property(arbStepInput, (i) => i.serving + computeStep(i) <= i.issued && computeStep(i) >= 0)));
  it('step = ceil(effRate/ratio) in the normal case', () => {
    expect(computeStep(base)).toBe(140);
    expect(computeStep({ ...base, rate: 10, redeemRatio: 0.3 })).toBe(34);
  });
  it('is capped by issued - serving', () => {
    expect(computeStep({ ...base, issued: 100, serving: 90 })).toBe(10);
    expect(computeStep({ ...base, issued: 100, serving: 100 })).toBe(0);
  });
});

describe('computeRedeemRatio', () => {
  it('is 0.8 during first 60s or when nothing called', () => {
    expect(computeRedeemRatio(1, 100, 59)).toBe(0.8);
    expect(computeRedeemRatio(0, 0, 600)).toBe(0.8);
  });
  it('clamps to [0.2,1]', () => {
    expect(computeRedeemRatio(5, 100, 100)).toBe(0.2);
    expect(computeRedeemRatio(150, 100, 100)).toBe(1);
    expect(computeRedeemRatio(60, 100, 60)).toBe(0.6);
  });
});

describe('computeBacklog', () => {
  it('= called*ratio - redeems, floored at 0', () => {
    expect(computeBacklog(100, 30, 0.8)).toBeCloseTo(50);
    expect(computeBacklog(100, 90, 0.8)).toBe(0);
  });
});
