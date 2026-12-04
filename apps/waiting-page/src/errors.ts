// What the waiting page says when a queue call is refused, and how long the buyer should wait before trying
// again. 429 (RATE_LIMITED, or an edge 429 without a JSON body) and 503 (SERVICE_UNAVAILABLE: the brake, an
// overloaded or failing-over backend) name their wait in Retry-After; the page counts it down and keeps
// "Vào hàng chờ" off until it is over, so nobody hammers a struggling queue by pressing again.
import type { Strings } from './i18n.js';
import { RETRY_AFTER_MAX_S, WrApiError } from './queue-client.js';

/** The code the messages know an error by (an edge answer without a JSON error body reads by its status). */
export function canonicalCode(e: WrApiError): string {
  if (e.code === `HTTP_${e.status}` || (e.status === 429 && !(e.code in KNOWN_429))) {
    if (e.status === 429) return 'RATE_LIMITED';
    if (e.status === 503) return 'SERVICE_UNAVAILABLE';
  }
  return e.code;
}

/** 429 codes with their own meaning (not "too fast"). */
const KNOWN_429: Record<string, true> = { RATE_LIMITED: true, WR_BUSY: true };

/** Seconds to wait before trying again, or null when the answer names no wait. */
export function waitSeconds(e: unknown): number | null {
  if (!(e instanceof WrApiError)) return null;
  const code = canonicalCode(e);
  const ra = e.retryAfterS && e.retryAfterS > 0 ? e.retryAfterS : null;
  const ms = typeof e.details.retryAfterMs === 'number' && e.details.retryAfterMs > 0 ? Math.ceil(e.details.retryAfterMs / 1000) : null;
  const s = typeof e.details.retryAfter === 'number' && e.details.retryAfter > 0 ? Math.ceil(e.details.retryAfter) : null;
  const cap = (n: number | null) => (n === null ? null : Math.min(RETRY_AFTER_MAX_S, n));
  if (code === 'RATE_LIMITED') return cap(ra ?? s ?? ms ?? 60);
  if (code === 'SERVICE_UNAVAILABLE') return cap(ra ?? s ?? ms);
  return null;
}

/** The buyer's message for a refused call; `left` overrides the wait (the live countdown). */
export function errorText(t: Strings, e: unknown, left?: number): string {
  if (!(e instanceof WrApiError)) return t.genericError;
  const code = canonicalCode(e);
  const wait = left ?? waitSeconds(e);
  if (code === 'RATE_LIMITED') return t.rateLimited(wait ?? 60);
  if (code === 'SERVICE_UNAVAILABLE') return t.overloaded(wait);
  // a 503 BOT_CHECK_UNAVAILABLE is Cloudflare's side; the 403 / browser one is the buyer's blocker (GO-API-132)
  if (code === 'BOT_CHECK_UNAVAILABLE' && e.status >= 500) return t.errors.BOT_CHECK_DOWN!;
  return t.errors[code] ?? (e.status >= 500 ? t.overloaded(null) : t.genericError);
}

/** Seconds left until `deadline` (ms), rounded up, never negative. */
export function secondsLeft(deadline: number, now: number): number {
  return Math.max(0, Math.ceil((deadline - now) / 1000));
}
