// Which order refusals spend the admission (checkout.ts). The guard judged it on the queue codes; a
// HOLD_BUDGET_EXCEEDED with details.retryAfterMs is only the spacing between holds (budget left), so the
// admission is kept and the buyer may retry after the delay. retryAfterMs null = the budget is spent.
import { ApiError } from './api.js';

const QUEUE_CODES = new Set(['ADMISSION_REQUIRED', 'ADMISSION_EXPIRED', 'ADMISSION_INVALID', 'HOLD_BUDGET_EXCEEDED']);

/** The spacing delay of a retriable HOLD_BUDGET_EXCEEDED, else null. */
export function holdRetryMs(e: unknown): number | null {
  if (!(e instanceof ApiError) || e.code !== 'HOLD_BUDGET_EXCEEDED') return null;
  const ms = e.details.retryAfterMs;
  return typeof ms === 'number' && Number.isFinite(ms) && ms >= 0 ? ms : null;
}

/** True when the refusal used the admission up: the buyer goes back through the queue. */
export function spendsAdmission(e: unknown): boolean {
  return e instanceof ApiError && QUEUE_CODES.has(e.code) && holdRetryMs(e) === null;
}
