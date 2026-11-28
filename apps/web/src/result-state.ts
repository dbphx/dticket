// /payment-result?orderId=: what the page says for an order, and the polling of GET /v1/me/orders/{id}
// (ruling: every 2 s, at most 2 min, stop on PAID / EXPIRED / CANCELLED / REFUNDED, honour 429 Retry-After).
import { ApiError } from './api.js';

export const POLL_EVERY_MS = 2_000;
export const POLL_MAX_MS = 120_000;

export interface ResultOrder {
  orderId: string;
  status: string;
  eventSlug: string;
  payments: { status: string }[];
  refunds: { kind: string; status: string }[];
  pricing?: { total: string };
  buyerEmail?: string | null;
}

export type ResultKind = 'paid' | 'pending' | 'failed' | 'slow' | 'expired' | 'cancelled' | 'refunded';
/** done: the money went back; pending: a refund is under way; null: none (or rejected). */
export type RefundState = 'done' | 'pending' | null;
export interface ResultState { kind: ResultKind; final: boolean; refund: RefundState }

const FAILED_ATTEMPT = new Set(['FAILED', 'EXPIRED', 'AMOUNT_MISMATCH']);

function refundOf(o: ResultOrder): RefundState {
  const live = (o.refunds ?? []).filter((r) => r.status !== 'REJECTED');
  if (live.length === 0) return null;
  return live.every((r) => r.status === 'SUCCEEDED') ? 'done' : 'pending';
}

/** The page state for `o`, polled for `elapsedMs` so far. */
export function resultState(o: ResultOrder, elapsedMs: number): ResultState {
  switch (o.status) {
    case 'PAID':
    case 'FULFILLED':
      return { kind: 'paid', final: true, refund: null };
    case 'EXPIRED':
      return { kind: 'expired', final: true, refund: refundOf(o) };
    case 'CANCELLED':
      return { kind: 'cancelled', final: true, refund: refundOf(o) };
    case 'REFUNDED':
    case 'PARTIALLY_REFUNDED':
      return { kind: 'refunded', final: true, refund: 'done' };
  }
  const timedOut = elapsedMs >= POLL_MAX_MS;
  // a failed last attempt stays "failed" (pay again) after the 2-minute mark too: it is not a slow gateway
  const last = o.payments?.at(-1);
  if (last && FAILED_ATTEMPT.has(last.status)) return { kind: 'failed', final: timedOut, refund: null };
  return timedOut ? { kind: 'slow', final: true, refund: null } : { kind: 'pending', final: false, refund: null };
}

export interface PollOptions {
  get: () => Promise<ResultOrder>;
  onState: (s: ResultState, o: ResultOrder) => void;
  /** Every failed GET; 404 / 401 / 403 also end the polling. */
  onError?: (e: unknown) => void;
  /** 2 minutes passed and no GET ever answered (network down, 5xx, 429 throughout). */
  onNoAnswer?: () => void;
  now?: () => number;
}

const FATAL = new Set([401, 403, 404]);

/** Polls until a final state, a fatal error or 2 minutes; resolves then. */
export function pollOrder(o: PollOptions): Promise<void> {
  const now = o.now ?? (() => Date.now());
  const t0 = now();
  let last: ResultOrder | null = null;
  return new Promise((resolve) => {
    const tick = async (): Promise<void> => {
      let wait = POLL_EVERY_MS;
      try {
        const order = await o.get();
        last = order;
        const s = resultState(order, now() - t0);
        o.onState(s, order);
        if (s.final) return resolve();
      } catch (e) {
        o.onError?.(e);
        if (e instanceof ApiError && FATAL.has(e.status)) return resolve();
        if (e instanceof ApiError && e.status === 429 && e.retryAfterS) wait = Math.max(wait, e.retryAfterS * 1000);
      }
      if (now() - t0 + wait > POLL_MAX_MS + POLL_EVERY_MS) {
        // the last look happens at the 2-minute mark: still pending then → "slow"
        const left = Math.max(0, POLL_MAX_MS - (now() - t0));
        if (left === 0) {
          if (last) o.onState(resultState(last, POLL_MAX_MS), last);
          else o.onNoAnswer?.();
          return resolve();
        }
        wait = left;
      }
      setTimeout(() => void tick(), wait);
    };
    void tick();
  });
}
