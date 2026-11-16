// Spec 06 §8.2: bot detection rules. Pure: they only produce flags, never revoke. The recent-activity
// counts come from the Redis index the http role keeps (http/flag-recorder.ts).

export type FlagRule = 'IP_FANOUT' | 'DEVICE_FANOUT' | 'NEW_ACCOUNT_BURST' | 'SUPERHUMAN_REDEEM' | 'TURNSTILE_LOWSCORE';

export const FLAG_SCORES: Record<FlagRule, number> = {
  IP_FANOUT: 30, DEVICE_FANOUT: 50, NEW_ACCOUNT_BURST: 40, SUPERHUMAN_REDEEM: 40, TURNSTILE_LOWSCORE: 20,
};

/** Total score at or above which a customer is listed first (§8.2). */
export const FLAG_PRIORITY_SCORE = 60;

export const IP_WINDOW_MS = 10 * 60_000;
const IP_MAX_ACCOUNTS = 8;               // more than 8 accounts on one IP in 10 min
const DEVICE_MAX_ACCOUNTS = 3;           // more than 3 accounts on one device_hash
export const NEW_ACCOUNT_AGE_MS = 24 * 3_600_000;
export const NEW_ACCOUNT_WINDOW_MS = 2 * 60_000; // first 2 minutes of PREQUEUE
const SUBNET_MAX_OTHERS = 20;            // more than 20 other new accounts in the /24
export const SUPERHUMAN_MS = 300;
const SUPERHUMAN_MIN_ACCOUNTS = 2;       // "repeated across several accounts of the IP or device"

/** A join or a successful redeem, as seen by the rules. */
export interface JoinEvent {
  kind: 'join' | 'redeem';
  cid: string;
  ip: string | null;
  deviceHash: string | null;
  /** Wall clock ms. */
  at: number;
  prequeueAt: number;
  /** From the access-token claim `account_created_at`; null = unknown → NEW_ACCOUNT_BURST is skipped. */
  accountCreatedAt: number | null;
  /** redeem only: activeClock ms between the call of the number and the redeem. */
  redeemLatencyMs?: number;
  /** Turnstile reported unusual interaction (no verifier reports it yet). */
  turnstileLowScore?: boolean;
}

/** Counts from the recent-activity index, each including the current customer. */
export interface RecentIndex {
  /** Distinct accounts that joined from this IP in the last 10 min. */
  ipAccounts: number;
  /** Distinct accounts seen on this device_hash. */
  deviceAccounts: number;
  /** New accounts (< 24 h) that joined from this /24 in the first 2 min of PREQUEUE. */
  newAccountsSameSubnet: number;
  /** Accounts on this IP or device that redeemed in < 300 ms. */
  fastRedeemAccounts: number;
}

export interface FlagHit { rule: FlagRule; score: number; details: Record<string, unknown> }

const hit = (rule: FlagRule, details: Record<string, unknown>): FlagHit => ({ rule, score: FLAG_SCORES[rule], details });

/** True when the account is < 24 h old and joined within the first 2 min of PREQUEUE. */
export function isNewAccountBurstCandidate(ev: Pick<JoinEvent, 'accountCreatedAt' | 'at' | 'prequeueAt'>): boolean {
  if (ev.accountCreatedAt === null) return false;
  if (ev.at - ev.accountCreatedAt >= NEW_ACCOUNT_AGE_MS) return false;
  return ev.at >= ev.prequeueAt && ev.at - ev.prequeueAt <= NEW_ACCOUNT_WINDOW_MS;
}

export function evaluateFlags(ev: JoinEvent, recent: RecentIndex): FlagHit[] {
  const out: FlagHit[] = [];
  if (ev.kind === 'join') {
    if (ev.ip && recent.ipAccounts > IP_MAX_ACCOUNTS) out.push(hit('IP_FANOUT', { ip: ev.ip, accounts: recent.ipAccounts }));
    if (ev.deviceHash && recent.deviceAccounts > DEVICE_MAX_ACCOUNTS) {
      out.push(hit('DEVICE_FANOUT', { deviceHash: ev.deviceHash, accounts: recent.deviceAccounts }));
    }
    if (isNewAccountBurstCandidate(ev) && recent.newAccountsSameSubnet - 1 > SUBNET_MAX_OTHERS) {
      out.push(hit('NEW_ACCOUNT_BURST', { ip: ev.ip, accounts: recent.newAccountsSameSubnet }));
    }
  } else if (ev.redeemLatencyMs !== undefined && ev.redeemLatencyMs < SUPERHUMAN_MS
    && recent.fastRedeemAccounts >= SUPERHUMAN_MIN_ACCOUNTS) {
    out.push(hit('SUPERHUMAN_REDEEM', { latencyMs: ev.redeemLatencyMs, accounts: recent.fastRedeemAccounts }));
  }
  if (ev.turnstileLowScore) out.push(hit('TURNSTILE_LOWSCORE', {}));
  return out;
}

/** The /24 of an IPv4 address ("a.b.c"), or the /48 of an IPv6 one; null when not an IP. */
export function subnetOf(ip: string | null): string | null {
  if (!ip) return null;
  const v4 = /^(?:::ffff:)?(\d{1,3}\.\d{1,3}\.\d{1,3})\.\d{1,3}$/i.exec(ip);
  if (v4) return v4[1]!;
  if (ip.includes(':')) return ip.toLowerCase().split(':').slice(0, 3).join(':');
  return null;
}
