// The admission the waiting page leaves in this tab's sessionStorage (apps/waiting-page/src/session.ts
// ADMISSION_KEY, same shape), and a per-event memo of the created order.
import { sdel, sget, sset } from './storage.js';

export const ADMISSION_KEY = 'dt_wr_admission';
const ORDER_PREFIX = 'dt_order:';

export interface StoredAdmission { admission: string; expiresAt: string }
export interface StoredOrder { orderId: string; status: string }

/** The live admission, if any; an expired, undated or unreadable one is cleared. */
export function readAdmission(s: Storage, nowMs: number): StoredAdmission | null {
  const raw = sget(s, ADMISSION_KEY);
  if (raw === null) return null;
  try {
    const v = JSON.parse(raw) as Partial<StoredAdmission> | null;
    const exp = typeof v?.expiresAt === 'string' ? Date.parse(v.expiresAt) : Number.NaN;
    if (v && typeof v.admission === 'string' && v.admission && Number.isFinite(exp) && exp > nowMs) {
      return { admission: v.admission, expiresAt: v.expiresAt! };
    }
  } catch {
    // unreadable: drop it
  }
  sdel(s, ADMISSION_KEY);
  return null;
}

/**
 * The admission is kept for the whole checkout: the api guard lets one admission place several orders (its
 * hold budget), so a buyer who cancels can choose again. It is cleared when it is given back (leaving the
 * checkout), when it lapses, when the order is paid, and when the guard says it is spent.
 */
export function clearAdmission(s: Storage): void {
  sdel(s, ADMISSION_KEY);
}

/** The queue an admission belongs to: its JWT `qid` claim ('main' when absent or unreadable). */
export function admissionQid(token: string): string {
  try {
    const p = token.split('.')[1];
    if (!p) return 'main';
    const b64 = p.replace(/-/g, '+').replace(/_/g, '/');
    const v = JSON.parse(atob(b64.padEnd(Math.ceil(b64.length / 4) * 4, '='))) as { qid?: unknown } | null;
    return typeof v?.qid === 'string' && v.qid ? v.qid : 'main';
  } catch {
    return 'main';
  }
}

/**
 * The admission of this checkout (event `eventId`), if any: only the event's own queue's (qid = event id). An
 * event is gated by its own waiting room only; the site-wide `main` queue gates none, so its admissions buy
 * nothing here. dt_wr_admission is one key per tab, so it may hold another event's admission: that one is
 * ignored here, not cleared (its own checkout still uses it). Unknown event (not loaded yet): none.
 */
export function admissionForEvent(s: Storage, nowMs: number, eventId: string | null | undefined): StoredAdmission | null {
  const a = readAdmission(s, nowMs);
  return a && ownsAdmission(a.admission, eventId) ? a : null;
}

/** Clears the stored admission unless it is another event's (kept for that event's checkout); main's goes too. */
export function clearAdmissionForEvent(s: Storage, eventId: string | null | undefined): void {
  try {
    const v = JSON.parse(sget(s, ADMISSION_KEY) ?? 'null') as Partial<StoredAdmission> | null;
    if (v && typeof v.admission === 'string' && v.admission && admissionQid(v.admission) !== 'main'
      && !ownsAdmission(v.admission, eventId)) return;
  } catch {
    // unreadable: drop it
  }
  sdel(s, ADMISSION_KEY);
}

function ownsAdmission(token: string, eventId: string | null | undefined): boolean {
  const q = admissionQid(token);
  return !!eventId && q === eventId.toLowerCase();
}

/** POST here gives the admission's checkout place back to its queue (queue-http, `q` omitted for main). */
export function releasePath(token: string): string {
  const q = admissionQid(token);
  return q === 'main' ? '/wr/v1/release' : `/wr/v1/release?q=${encodeURIComponent(q)}`;
}

/** A fresh Idempotency-Key. */
export function randomKey(): string {
  return crypto.randomUUID();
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

/** True when this tab remembers an order of any event (a memo is kept while the order awaits payment). */
export function hasOrderMemo(s: Storage): boolean {
  try {
    for (let i = 0; i < s.length; i++) if (s.key(i)?.startsWith(ORDER_PREFIX)) return true;
  } catch {
    // storage unavailable: nothing stored either
  }
  return false;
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
