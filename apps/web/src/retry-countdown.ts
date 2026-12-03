// Error messages that carry a wait ("Thử lại sau 12 giây") count down live: 12 → 11 → … → "Bạn có thể thử lại."
// The text is always built by the page's own message function (errorMessage / checkoutMessage, vi and en) from a
// copy of the error whose wait is the seconds left, so the wording stays in one place. The box is announced once
// (when the error appears) and once more when the wait is over; the seconds in between are not read out.
import { ApiError } from './api.js';
import { canonicalCode } from './i18n.js';

const COUNTED = new Set(['OTP_LOCKED', 'RATE_LIMITED', 'HOLD_BUDGET_EXCEEDED', 'INVENTORY_BUSY', 'IDEMPOTENCY_IN_PROGRESS', 'SERVICE_UNAVAILABLE']);

/** The wait (seconds) an error's message shows, as the messages compute it; null when it shows none. */
export function waitSeconds(e: unknown): number | null {
  if (!(e instanceof ApiError)) return null;
  const r = e.retryAfterS && e.retryAfterS > 0 ? e.retryAfterS : null;
  const d = e.details;
  // an unknown code at 429 reads as RATE_LIMITED (errorMessage), so it counts the same way
  const code = canonicalCode(e);
  switch (e.status === 429 && !COUNTED.has(code) ? 'RATE_LIMITED' : code) {
    case 'SERVICE_UNAVAILABLE': {
      const v = typeof d.retryAfter === 'number' ? d.retryAfter : r;
      return v && v > 0 ? Math.ceil(v) : null; // no wait named: "thử lại sau ít phút", nothing to count
    }
    case 'OTP_LOCKED':
    case 'RATE_LIMITED': {
      const v = typeof d.retryAfter === 'number' ? d.retryAfter : r;
      return v && v > 0 ? Math.ceil(v) : 60;
    }
    case 'HOLD_BUDGET_EXCEEDED':
      if (typeof d.retryAfterMs !== 'number') return null; // the budget is spent: back to the queue, no wait
      return r ?? Math.max(1, Math.ceil(d.retryAfterMs / 1000));
    case 'INVENTORY_BUSY':
    case 'IDEMPOTENCY_IN_PROGRESS':
      return r ?? 1;
    default:
      return null;
  }
}

/** The same error, telling `left` seconds (what its message builder reads: details and Retry-After). */
export function withWait(e: ApiError, left: number): ApiError {
  const d: Record<string, unknown> = { ...e.details };
  if (typeof d.retryAfter === 'number') d.retryAfter = left;
  if (typeof d.retryAfterMs === 'number') d.retryAfterMs = left * 1000;
  return new ApiError(e.status, e.code, d, left);
}

/** Seconds left until `deadline` (ms), rounded up, never negative. */
export function secondsLeft(deadline: number, now: number): number {
  return Math.max(0, Math.ceil((deadline - now) / 1000));
}

export interface CountdownOptions {
  /** The page's message for an error (errorMessage / checkoutMessage bound to its strings). */
  render: (e: unknown) => string;
  /** Text once the wait is over ("Bạn có thể thử lại."). */
  doneText: string;
  /** Called once at zero (re-enable the action). */
  onDone?: () => void;
  /** When the wait ends (ms since epoch); default now + waitSeconds(e). */
  deadline?: number;
  now?: () => number;
}

const running = new WeakMap<HTMLElement, () => void>();

/** Stops the countdown in `box`, if any. */
export function stopCountdown(box: HTMLElement): void {
  running.get(box)?.();
}

/**
 * Shows `e` in `box` and, when its message carries a wait, re-renders it every second with the seconds left.
 * It stops by itself when the box is cleared, hidden or given another text (another error replaced it), and at
 * zero shows doneText and calls onDone. Returns the deadline (ms) or null when the error has no wait.
 */
export function showWithCountdown(box: HTMLElement, e: unknown, o: CountdownOptions): number | null {
  stopCountdown(box);
  const now = o.now ?? Date.now;
  const wait = waitSeconds(e);
  box.textContent = o.render(e);
  if (wait === null || !(e instanceof ApiError)) return null;
  const deadline = o.deadline ?? now() + wait * 1000;
  let written = box.textContent;
  // announced once (the text above); the per-second updates are silent
  const hadLive = box.getAttribute('aria-live');
  const restore = () => {
    if (hadLive === null) box.removeAttribute('aria-live');
    else box.setAttribute('aria-live', hadLive);
  };
  const timer = setInterval(() => step(), 1000);
  const stop = () => {
    clearInterval(timer);
    restore();
    running.delete(box);
  };
  running.set(box, stop);
  const step = () => {
    if (box.textContent !== written || box.hidden || !box.isConnected) return stop(); // cleared or replaced
    const left = secondsLeft(deadline, now());
    if (left <= 0) {
      stop();
      box.textContent = o.doneText; // announced: the live region is back on
      o.onDone?.();
      return;
    }
    box.setAttribute('aria-live', 'off');
    box.textContent = o.render(withWait(e, left));
    written = box.textContent;
  };
  return deadline;
}
