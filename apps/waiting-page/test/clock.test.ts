import { describe, expect, it } from 'vitest';
import { ServerClock } from '../src/clock.js';
import { formatCountdown } from '../src/view.js';

const iso = (ms: number) => new Date(ms).toISOString();

describe('ServerClock', () => {
  it('Review#1: ServerClock corrects a client 5 minutes slow: countdown to opensAt matches server time ±1s', () => {
    const serverNow = Date.parse('2026-12-01T09:55:00.000+07:00');
    const opensAt = Date.parse('2026-12-01T10:00:00+07:00');
    const slow = 5 * 60_000;
    let local = serverNow - slow; // the device clock runs 5 minutes behind
    const clock = new ServerClock(() => local);
    // five status responses, 3 s apart, each received ~80 ms after the server stamped it
    for (let i = 0; i < 5; i++) {
      const server = serverNow + i * 3000;
      local = server - slow + 80;
      clock.observe(iso(server), local);
    }
    const trueRemaining = opensAt - (serverNow + 4 * 3000 + 80);
    const shown = opensAt - clock.now();
    expect(Math.abs(shown - trueRemaining)).toBeLessThanOrEqual(1000);
    // the naive client countdown would be 5 minutes off
    expect(Math.abs(opensAt - local - trueRemaining)).toBeGreaterThan(299_000);
    expect(formatCountdown(shown)).toBe(formatCountdown(trueRemaining));
  });

  it('uses the median of the last 5 offsets, so one outlier does not move it', () => {
    let local = 1_000_000;
    const clock = new ServerClock(() => local);
    const offsets = [100, 120, 110, 60_000 /* outlier */, 90];
    offsets.forEach((o, i) => {
      local = 1_000_000 + i * 3000;
      clock.observe(iso(local + o), local);
    });
    expect(clock.offsetMs()).toBe(110);
    expect(clock.now()).toBe(local + 110);
  });

  it('keeps only the last 5 samples', () => {
    let local = 0;
    const clock = new ServerClock(() => local);
    for (let i = 0; i < 5; i++) { local = 10_000 + i * 3000; clock.observe(iso(local + 50_000), local); }
    for (let i = 0; i < 3; i++) { local = 40_000 + i * 3000; clock.observe(iso(local - 2_000), local); }
    // samples now: 50000, 50000, -2000, -2000, -2000 → median -2000
    expect(clock.offsetMs()).toBe(-2000);
  });

  it('with no samples, now() is the local clock', () => {
    const clock = new ServerClock(() => 42);
    expect(clock.now()).toBe(42);
  });

  it('ignores a re-served body (same updatedAt): a stale CDN copy must not re-anchor the clock', () => {
    let local = 100_000;
    const clock = new ServerClock(() => local);
    clock.observe(iso(100_000), 100_000);
    // the same cached body served for the next 30 s (origin down, stale-if-error)
    for (let t = 3000; t <= 30_000; t += 3000) clock.observe(iso(100_000), 100_000 + t);
    local = 130_000;
    expect(clock.offsetMs()).toBe(0);
    expect(clock.now() - 100_000).toBe(30_000); // staleness stays visible
  });

  it('ignores unparsable timestamps', () => {
    const clock = new ServerClock(() => 5);
    clock.observe('not a date', 5);
    expect(clock.now()).toBe(5);
  });
});
