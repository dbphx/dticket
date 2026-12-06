// Leaving the checkout while an order of it still holds tickets (GO-API-143). A PENDING_PAYMENT order holds its
// seats (and, with the event's waiting room on, a checkout place) until its hold expires, ~10 min; a buyer who
// just walks away blocks them all that time. So, while such an order is open on the page:
// - the site's own ways off the page and the browser's Back ask first, in the page ("Huỷ giữ vé?"): give the
//   tickets back now, keep them, or stay. Back works through one extra history entry pushed on top of the page:
//   Back pops it (popstate), the page asks, "Ở lại" pushes it again;
// - closing the tab, reloading or typing a URL only get the browser's own prompt (beforeunload: no text of ours,
//   no request that can be awaited). Nothing is cancelled on unload: an accidental close must not lose the seats.
// Never on the way to the gateway, to the payment result, or once the order is paid / expired / cancelled.

/** The history state key of the entry pushed on top of the checkout while it guards a hold. */
export const HOLD_STATE = 'dtHold';
/** After history.back(): still here (it went nowhere) this long later → the fallback. */
export const BACK_SAFETY_MS = 1_500;

/** Is there a page before this entry in the tab? Navigation API when present, else a same-origin referrer. */
export function pageBehind(win: Window): boolean {
  const nav = (win as Window & { navigation?: { canGoBack?: boolean } }).navigation;
  if (nav && typeof nav.canGoBack === 'boolean') return nav.canGoBack;
  try {
    return !!win.document.referrer && new URL(win.document.referrer).origin === win.location.origin;
  } catch {
    return false;
  }
}

export interface HeldOrder {
  status: string;
  expiresAt: string | null;
}

/** The order open on the page still holds tickets and the page is not on its way out. */
export function holdsTickets(order: HeldOrder | null, leaving: boolean, now: number): boolean {
  if (leaving || !order || order.status !== 'PENDING_PAYMENT') return false;
  const end = order.expiresAt ? Date.parse(order.expiresAt) : Number.NaN;
  return !Number.isFinite(end) || end > now;
}

/** The ms left on the hold (null: no expiry known). */
export function holdLeftMs(order: HeldOrder | null, now: number): number | null {
  const end = order?.expiresAt ? Date.parse(order.expiresAt) : Number.NaN;
  return Number.isFinite(end) ? Math.max(0, end - now) : null;
}

function guardEntry(state: unknown): boolean {
  return !!state && typeof state === 'object' && (state as Record<string, unknown>)[HOLD_STATE] === true;
}

/**
 * The browser side of the guard: the beforeunload prompt and the Back entry. `sync(active)` follows the page's
 * state (call it whenever that may have changed); `onBack` is called when Back popped the guard entry while active.
 */
export class LeaveGuard {
  private active = false;
  /** This document pushed the guard entry (so a Back onto the page's own entry after the hold ended passes on). */
  private armed = false;
  /** The Back-out's safety timer (cleared when the page goes away: a bfcache restore must not fire it). */
  private safety: number | undefined;
  private readonly unload = (ev: BeforeUnloadEvent): void => {
    ev.preventDefault();
    ev.returnValue = ''; // older browsers show the prompt only with returnValue set
  };

  constructor(private readonly win: Window, private readonly onBack: () => void) {
    win.addEventListener('popstate', (ev) => this.popped(ev.state));
    win.addEventListener('pagehide', () => { win.clearTimeout(this.safety); this.safety = undefined; });
  }

  /** Whether the beforeunload prompt is set. */
  get prompting(): boolean {
    return this.active;
  }

  sync(active: boolean): void {
    // the guard entry goes on when the hold starts; after a Back it comes back only with "Ở lại" (arm), never
    // by itself while the dialog asks
    if (active === this.active) return;
    this.active = active;
    if (active) {
      this.win.addEventListener('beforeunload', this.unload);
      this.arm();
    } else {
      this.win.removeEventListener('beforeunload', this.unload);
    }
  }

  /** Puts the guard entry back on top (after "Ở lại" on a Back). */
  arm(): void {
    if (!this.active || guardEntry(this.win.history.state)) return;
    const base = this.win.history.state && typeof this.win.history.state === 'object' ? this.win.history.state as object : {};
    this.win.history.pushState({ ...base, [HOLD_STATE]: true }, '', this.win.location.href);
    this.armed = true;
  }

  /**
   * Leaves by Back (the guard entry is already popped); `fallback` when there is no page to go back to, or when
   * the page is still here BACK_SAFETY_MS after history.back() (it went nowhere).
   */
  back(fallback: () => void): void {
    this.sync(false);
    if (!pageBehind(this.win)) return fallback();
    this.win.clearTimeout(this.safety);
    this.safety = this.win.setTimeout(() => { this.safety = undefined; fallback(); }, BACK_SAFETY_MS);
    this.win.history.back();
  }

  private popped(state: unknown): void {
    if (guardEntry(state)) return; // Forward onto the guard entry: nothing to do
    if (this.active) {
      this.onBack();
      return;
    }
    // the hold ended while the guard entry was on top: this Back only landed on the page's own entry, go on
    if (this.armed) {
      this.armed = false;
      this.win.history.back();
    }
  }
}
