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
    // origin responses (join/me/redeem) carry serverTime; 80–400 ms round trips, server stamps mid-flight
    const rtts = [80, 400, 120, 90, 250];
    rtts.forEach((rtt, i) => {
      const server = serverNow + i * 3000;
      const sent = server - slow - rtt / 2;
      local = sent + rtt;
      clock.observeServerTime(server, sent, local);
    });
    const trueNow = serverNow + 4 * 3000 + rtts[4]! / 2;
    const trueRemaining = opensAt - trueNow;
    const shown = opensAt - clock.now();
    expect(Math.abs(shown - trueRemaining)).toBeLessThanOrEqual(1000);
    // the naive client countdown would be 5 minutes off
    expect(Math.abs(opensAt - local - trueRemaining)).toBeGreaterThan(299_000);
    expect(formatCountdown(shown)).toBe(formatCountdown(trueRemaining));
  });

  it('serverTime offset uses the midpoint of request start and response receipt', () => {
    const clock = new ServerClock(() => 10_000);
    clock.observeServerTime(50_000, 9_000, 10_000); // midpoint 9_500
    expect(clock.offsetMs()).toBe(40_500);
  });

  it('CDN-stale /status samples are a fallback only, discarded at the first serverTime sample', () => {
    let local = 100_000;
    const clock = new ServerClock(() => local);
    // the edge serves a body 60 s old: as a sample it would make the clock 60 s slow
    clock.observe(iso(local - 60_000), local);
    expect(clock.offsetMs()).toBe(-60_000);
    expect(clock.confident()).toBe(false);
    clock.observeServerTime(local + 200, local - 50, local + 50);
    expect(clock.offsetMs()).toBe(200);
    expect(clock.confident()).toBe(true);
    // later /status samples no longer move it
    local = 103_000;
    clock.observe(iso(local - 30_000), local);
    expect(clock.offsetMs()).toBe(200);
  });

  it('uses the median of the last 5 offsets, so one outlier does not move it', () => {
    let local = 1_000_000;
    const clock = new ServerClock(() => local);
    const offsets = [100, 120, 110, 60_000 /* outlier */, 90];
    offsets.forEach((o, i) => {
      local = 1_000_000 + i * 3000;
      clock.observeServerTime(local + o, local, local);
    });
    expect(clock.offsetMs()).toBe(110);
    expect(clock.now()).toBe(local + 110);
  });

  it('keeps only the last 5 samples', () => {
    let local = 0;
    const clock = new ServerClock(() => local);
    for (let i = 0; i < 5; i++) { local = 10_000 + i * 3000; clock.observeServerTime(local + 50_000, local, local); }
    for (let i = 0; i < 3; i++) { local = 40_000 + i * 3000; clock.observeServerTime(local - 2_000, local, local); }
    expect(clock.offsetMs()).toBe(-2000);
  });

  it('with no samples, now() is the local clock', () => {
    const clock = new ServerClock(() => 42);
    expect(clock.now()).toBe(42);
  });

  it('fallback: ignores a re-served body (same updatedAt), so a stale CDN copy does not re-anchor the clock', () => {
    let local = 100_000;
    const clock = new ServerClock(() => local);
    clock.observe(iso(100_000), 100_000);
    for (let t = 3000; t <= 30_000; t += 3000) clock.observe(iso(100_000), 100_000 + t);
    local = 130_000;
    expect(clock.offsetMs()).toBe(0);
    expect(clock.now() - 100_000).toBe(30_000);
  });

  it('ignores unparsable or non-finite samples', () => {
    const clock = new ServerClock(() => 5);
    clock.observe('not a date', 5);
    clock.observeServerTime(Number.NaN, 1, 2);
    expect(clock.now()).toBe(5);
    expect(clock.confident()).toBe(false);
  });
});
