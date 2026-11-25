// The admission the waiting page leaves in this tab's sessionStorage (apps/waiting-page/src/session.ts
// ADMISSION_KEY, same shape), and a per-event memo of the created order.
import { sdel, sget, sset } from './storage.js';

export const ADMISSION_KEY = 'dt_wr_admission';
const ORDER_PREFIX = 'dt_order:';

/**
 * idemKey is the Idempotency-Key of the order this admission buys (added by the checkout on first use and
 * kept through putBack, so a retry of the same attempt replays instead of ordering twice).
 */
export interface StoredAdmission { admission: string; expiresAt: string; idemKey?: string }
export interface StoredOrder { orderId: string; status: string }

/** The live admission, if any; an expired, undated or unreadable one is cleared. */
export function readAdmission(s: Storage, nowMs: number): StoredAdmission | null {
  const raw = sget(s, ADMISSION_KEY);
  if (raw === null) return null;
  try {
    const v = JSON.parse(raw) as Partial<StoredAdmission> | null;
    const exp = typeof v?.expiresAt === 'string' ? Date.parse(v.expiresAt) : Number.NaN;
    if (v && typeof v.admission === 'string' && v.admission && Number.isFinite(exp) && exp > nowMs) {
      const a: StoredAdmission = { admission: v.admission, expiresAt: v.expiresAt! };
      if (typeof v.idemKey === 'string' && v.idemKey) a.idemKey = v.idemKey;
      return a;
    }
  } catch {
    // unreadable: drop it
  }
  sdel(s, ADMISSION_KEY);
  return null;
}

/**
 * Read and clear: an admission is used for one order attempt. It comes back with an idemKey (newKey() on
 * first use), which putBackAdmission keeps for the retry.
 */
export function takeAdmission(s: Storage, nowMs: number, newKey: () => string = randomKey): StoredAdmission | null {
  const a = readAdmission(s, nowMs);
  sdel(s, ADMISSION_KEY);
  if (a && !a.idemKey) a.idemKey = newKey();
  return a;
}

/** A fresh Idempotency-Key. */
export function randomKey(): string {
  return crypto.randomUUID();
}

/** The attempt never reached the guard (signed out): keep the admission for after login. */
export function putBackAdmission(s: Storage, a: StoredAdmission): void {
  sset(s, ADMISSION_KEY, JSON.stringify(a));
}

export function saveOrder(s: Storage, slug: string, o: StoredOrder): void {
  sset(s, ORDER_PREFIX + slug, JSON.stringify(o));
}

/** The order of this event is settled (paid, cancelled, expired): the next visit chooses again. */
export function clearOrder(s: Storage, slug: string): void {
  sdel(s, ORDER_PREFIX + slug);
}

export function readOrder(s: Storage, slug: string): StoredOrder | null {
  try {
    const v = JSON.parse(sget(s, ORDER_PREFIX + slug) ?? 'null') as Partial<StoredOrder> | null;
    return v && typeof v.orderId === 'string' && typeof v.status === 'string' ? { orderId: v.orderId, status: v.status } : null;
  } catch {
    return null;
  }
}

/** Logout: nothing of this account's purchase state stays in the tab for the next one. */
export function clearBuyerState(s: Storage): void {
  sdel(s, ADMISSION_KEY);
  const keys: string[] = [];
  try {
    for (let i = 0; i < s.length; i++) {
      const k = s.key(i);
      if (k?.startsWith(ORDER_PREFIX)) keys.push(k);
    }
  } catch {
    // storage unavailable: nothing stored either
  }
  for (const k of keys) sdel(s, k);
}
