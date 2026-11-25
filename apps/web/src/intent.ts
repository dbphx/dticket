// Idempotency-Key per buyer intent (ruling: one "Đặt vé" / "Thanh toán" click = one intent). The key is kept in
// this tab's sessionStorage with a hash of the request body, and reused only when the same intent is sent again
// after an answer that did not settle it (network error, 5xx other than PAYMENT_PROVIDER_UNAVAILABLE, 409
// IDEMPOTENCY_IN_PROGRESS). Any definitive
// answer (2xx, other 4xx) discards it, so a stored refusal (SOLD_OUT …) is never replayed for a new attempt.
// The single-use turnstileToken is not part of the intent (the api's hash ignores it too).
import { randomKey } from './admission.js';
import { ApiError } from './api.js';
import { sdel, sget, sset } from './storage.js';

export const INTENT_PREFIX = 'dt_intent:';
/** A stored intent older than this is not retried: the buyer's next click is a new intent. */
export const INTENT_MAX_AGE_MS = 15 * 60_000;
const IGNORED = new Set(['turnstileToken']);

function canonical(v: unknown, top = true): string {
  if (Array.isArray(v)) return `[${v.map((x) => canonical(x, false)).join(',')}]`;
  if (v && typeof v === 'object') {
    const keys = Object.keys(v).filter((k) => !(top && IGNORED.has(k))).sort();
    return `{${keys.map((k) => `${JSON.stringify(k)}:${canonical((v as Record<string, unknown>)[k], false)}`).join(',')}}`;
  }
  return JSON.stringify(v ?? null);
}

/** A 53-bit hash (cyrb53) of the canonical body, hex: enough to tell two selections apart. */
export function bodyHash(body: unknown): string {
  const str = canonical(body);
  let h1 = 0xdeadbeef;
  let h2 = 0x41c6ce57;
  for (let i = 0; i < str.length; i++) {
    const c = str.charCodeAt(i);
    h1 = Math.imul(h1 ^ c, 2654435761);
    h2 = Math.imul(h2 ^ c, 1597334677);
  }
  h1 = Math.imul(h1 ^ (h1 >>> 16), 2246822507) ^ Math.imul(h2 ^ (h2 >>> 13), 3266489909);
  h2 = Math.imul(h2 ^ (h2 >>> 16), 2246822507) ^ Math.imul(h1 ^ (h1 >>> 13), 3266489909);
  return (4294967296 * (2097151 & h2) + (h1 >>> 0)).toString(16);
}

/** The key for this intent: the stored one when the body is the same (and it is < 15 min old), else a new one. */
export function intentKey(s: Storage, scope: string, body: unknown, newKey: () => string = randomKey, nowMs: number = Date.now()): string {
  const hash = bodyHash(body);
  try {
    const v = JSON.parse(sget(s, INTENT_PREFIX + scope) ?? 'null') as { key?: unknown; hash?: unknown; at?: unknown } | null;
    if (v && typeof v.key === 'string' && v.key && v.hash === hash && typeof v.at === 'number' && nowMs - v.at >= 0 && nowMs - v.at < INTENT_MAX_AGE_MS) {
      return v.key;
    }
  } catch {
    // unreadable: a new intent
  }
  const key = newKey();
  sset(s, INTENT_PREFIX + scope, JSON.stringify({ key, hash, at: nowMs }));
  return key;
}

/** The answer settled the intent: forget its key. */
export function discardIntent(s: Storage, scope: string): void {
  sdel(s, INTENT_PREFIX + scope);
}

/**
 * 5xx answers that still settle the intent: the api decided, and the same key can only get the same refusal.
 * PAYMENT_PROVIDER_UNAVAILABLE (502): the gateway refused to create the payment; the key's attempt is FAILED
 * (CREATE_ERROR), so the buyer's next click must be a new attempt (new key).
 */
const SETTLING_5XX = new Set(['PAYMENT_PROVIDER_UNAVAILABLE']);

/** True when the answer leaves the intent open: retrying it must use the same key. */
export function keepsIntent(e: unknown): boolean {
  if (!(e instanceof ApiError)) return false;
  if (SETTLING_5XX.has(e.code)) return false;
  return e.status === 0 || e.status >= 500 || (e.status === 409 && e.code === 'IDEMPOTENCY_IN_PROGRESS');
}
