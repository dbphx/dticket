// Spec 06 §8.2: detection rules are pure; they only flag, they never revoke.
import { describe, expect, it } from 'vitest';
import { evaluateFlags, FLAG_SCORES, type JoinEvent, type RecentIndex } from '../../src/controller/flags.js';

const T = Date.UTC(2026, 11, 1, 3, 0, 0);
const HOUR = 3_600_000;

const ev = (o: Partial<JoinEvent> = {}): JoinEvent => ({
  kind: 'join', cid: 'c1', ip: '10.0.0.1', deviceHash: 'd1', at: T, prequeueAt: T - 60_000,
  accountCreatedAt: null, ...o,
});
const recent = (o: Partial<RecentIndex> = {}): RecentIndex => ({
  ipAccounts: 1, deviceAccounts: 1, newAccountsSameSubnet: 0, fastRedeemAccounts: 0, ...o,
});
const rules = (hits: { rule: string }[]) => hits.map((h) => h.rule).sort();

describe('evaluateFlags (§8.2)', () => {
  it('nothing fires for an ordinary join', () => {
    expect(evaluateFlags(ev(), recent())).toEqual([]);
  });

  it('IP_FANOUT: more than 8 accounts on one IP in 10 min (score 30)', () => {
    expect(evaluateFlags(ev(), recent({ ipAccounts: 8 }))).toEqual([]);
    const hits = evaluateFlags(ev(), recent({ ipAccounts: 9 }));
    expect(hits).toEqual([{ rule: 'IP_FANOUT', score: 30, details: { ip: '10.0.0.1', accounts: 9 } }]);
  });

  it('IP_FANOUT needs an IP', () => {
    expect(evaluateFlags(ev({ ip: null }), recent({ ipAccounts: 50 }))).toEqual([]);
  });

  it('DEVICE_FANOUT fires at the 4th account on a device_hash (score 50)', () => {
    expect(evaluateFlags(ev(), recent({ deviceAccounts: 3 }))).toEqual([]);
    const hits = evaluateFlags(ev(), recent({ deviceAccounts: 4 }));
    expect(hits).toEqual([{ rule: 'DEVICE_FANOUT', score: 50, details: { deviceHash: 'd1', accounts: 4 } }]);
    expect(evaluateFlags(ev({ deviceHash: null }), recent({ deviceAccounts: 9 }))).toEqual([]);
  });

  it('NEW_ACCOUNT_BURST: < 24 h old, within the first 2 min of PREQUEUE, > 20 other new accounts in the /24 (score 40)', () => {
    const young = T - HOUR;
    const base = ev({ accountCreatedAt: young, prequeueAt: T - 60_000 });
    expect(evaluateFlags(base, recent({ newAccountsSameSubnet: 21 }))).toEqual([]); // 20 others
    expect(rules(evaluateFlags(base, recent({ newAccountsSameSubnet: 22 })))).toEqual(['NEW_ACCOUNT_BURST']);
    expect(evaluateFlags(base, recent({ newAccountsSameSubnet: 22 }))[0]!.score).toBe(40);
    // old account
    expect(evaluateFlags({ ...base, accountCreatedAt: T - 25 * HOUR }, recent({ newAccountsSameSubnet: 99 }))).toEqual([]);
    // after the first 2 minutes of PREQUEUE, or before it
    expect(evaluateFlags({ ...base, prequeueAt: T - 121_000 }, recent({ newAccountsSameSubnet: 99 }))).toEqual([]);
    expect(evaluateFlags({ ...base, prequeueAt: T + 1 }, recent({ newAccountsSameSubnet: 99 }))).toEqual([]);
    // no account age claim → rule skipped
    expect(evaluateFlags({ ...base, accountCreatedAt: null }, recent({ newAccountsSameSubnet: 99 }))).toEqual([]);
  });

  it('SUPERHUMAN_REDEEM: redeem < 300 ms after the call, repeated on several accounts of the IP/device (score 40)', () => {
    const r = ev({ kind: 'redeem', redeemLatencyMs: 120 });
    expect(evaluateFlags(r, recent({ fastRedeemAccounts: 1 }))).toEqual([]); // once is not a pattern
    const hits = evaluateFlags(r, recent({ fastRedeemAccounts: 2 }));
    expect(hits).toEqual([{ rule: 'SUPERHUMAN_REDEEM', score: 40, details: { latencyMs: 120, accounts: 2 } }]);
    expect(evaluateFlags({ ...r, redeemLatencyMs: 300 }, recent({ fastRedeemAccounts: 5 }))).toEqual([]);
    // fan-out rules belong to join, not redeem
    expect(evaluateFlags({ ...r, redeemLatencyMs: 5000 }, recent({ deviceAccounts: 9, ipAccounts: 99 }))).toEqual([]);
  });

  it('TURNSTILE_LOWSCORE (score 20)', () => {
    expect(evaluateFlags(ev({ turnstileLowScore: true }), recent())).toEqual([
      { rule: 'TURNSTILE_LOWSCORE', score: 20, details: {} },
    ]);
  });

  it('several rules can fire together; scores follow the table', () => {
    const hits = evaluateFlags(ev({ turnstileLowScore: true }), recent({ ipAccounts: 9, deviceAccounts: 4 }));
    expect(rules(hits)).toEqual(['DEVICE_FANOUT', 'IP_FANOUT', 'TURNSTILE_LOWSCORE']);
    expect(hits.reduce((a, h) => a + h.score, 0)).toBe(100);
    expect(FLAG_SCORES).toEqual({
      IP_FANOUT: 30, DEVICE_FANOUT: 50, NEW_ACCOUNT_BURST: 40, SUPERHUMAN_REDEEM: 40, TURNSTILE_LOWSCORE: 20,
    });
  });
});
