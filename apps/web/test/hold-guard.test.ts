// @vitest-environment jsdom
// hold-guard.ts: when the checkout guards a hold, the beforeunload prompt and the Back entry (GO-API-143).
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { BACK_SAFETY_MS, HOLD_STATE, pageBehind, holdLeftMs, holdsTickets, LeaveGuard } from '../src/hold-guard.js';

const NOW = Date.parse('2026-12-06T10:00:00Z');
const at = (ms: number) => new Date(NOW + ms).toISOString();

describe('holdsTickets', () => {
  it('a PENDING_PAYMENT order with time left holds tickets', () => {
    expect(holdsTickets({ status: 'PENDING_PAYMENT', expiresAt: at(60_000) }, false, NOW)).toBe(true);
    expect(holdsTickets({ status: 'PENDING_PAYMENT', expiresAt: null }, false, NOW)).toBe(true); // no expiry known
  });
  it('not: no order, on the way out (gateway, result page, chosen leave), paid / cancelled / expired, hold over', () => {
    expect(holdsTickets(null, false, NOW)).toBe(false);
    expect(holdsTickets({ status: 'PENDING_PAYMENT', expiresAt: at(60_000) }, true, NOW)).toBe(false);
    for (const status of ['PAID', 'CANCELLED', 'EXPIRED', 'REFUNDED']) {
      expect(holdsTickets({ status, expiresAt: at(60_000) }, false, NOW), status).toBe(false);
    }
    expect(holdsTickets({ status: 'PENDING_PAYMENT', expiresAt: at(0) }, false, NOW)).toBe(false);
    expect(holdsTickets({ status: 'PENDING_PAYMENT', expiresAt: at(-1) }, false, NOW)).toBe(false);
  });
  it('holdLeftMs', () => {
    expect(holdLeftMs({ status: 'PENDING_PAYMENT', expiresAt: at(90_000) }, NOW)).toBe(90_000);
    expect(holdLeftMs({ status: 'PENDING_PAYMENT', expiresAt: at(-5) }, NOW)).toBe(0);
    expect(holdLeftMs({ status: 'PENDING_PAYMENT', expiresAt: null }, NOW)).toBeNull();
    expect(holdLeftMs(null, NOW)).toBeNull();
  });
});

describe('LeaveGuard', () => {
  const added: [string, EventListenerOrEventListenerObject][] = [];
  const realAdd = window.addEventListener.bind(window);
  beforeEach(() => {
    vi.useFakeTimers();
    history.replaceState(null, '', location.href);
    window.addEventListener = ((t: string, f: EventListenerOrEventListenerObject, o?: AddEventListenerOptions | boolean) => {
      added.push([t, f]);
      realAdd(t, f, o);
    }) as typeof window.addEventListener;
  });
  afterEach(() => {
    for (const [t, f] of added.splice(0)) window.removeEventListener(t, f);
    window.addEventListener = realAdd;
    vi.useRealTimers();
    vi.restoreAllMocks();
  });
  function unloadAsks(): boolean {
    const ev = new Event('beforeunload', { cancelable: true });
    window.dispatchEvent(ev);
    return ev.defaultPrevented;
  }
  const pop = (state: unknown = null) => window.dispatchEvent(new PopStateEvent('popstate', { state }));

  it('sync(true) sets the browser prompt and pushes one guard entry; sync(false) clears the prompt', () => {
    const push = vi.spyOn(history, 'pushState');
    const g = new LeaveGuard(window, () => {});
    expect(unloadAsks()).toBe(false);
    g.sync(true);
    g.sync(true); // repeated: no second entry
    expect(g.prompting).toBe(true);
    expect(unloadAsks()).toBe(true);
    expect(push).toHaveBeenCalledTimes(1);
    expect(history.state).toEqual({ [HOLD_STATE]: true });
    g.sync(false);
    expect(g.prompting).toBe(false);
    expect(unloadAsks()).toBe(false);
  });

  it('a page loaded on the guard entry (a reload) does not push another', () => {
    history.replaceState({ [HOLD_STATE]: true }, '', location.href);
    const push = vi.spyOn(history, 'pushState');
    new LeaveGuard(window, () => {}).sync(true);
    expect(push).not.toHaveBeenCalled();
  });

  it('Back while active asks (no re-push until arm); Forward onto the guard entry does nothing', () => {
    const asked = vi.fn();
    const g = new LeaveGuard(window, asked);
    g.sync(true);
    const push = vi.spyOn(history, 'pushState');
    history.replaceState(null, '', location.href);
    pop(null);
    expect(asked).toHaveBeenCalledTimes(1);
    g.sync(true); // the page repaints while the dialog asks: the entry is not put back by itself
    expect(push).not.toHaveBeenCalled();
    g.arm(); // "Ở lại"
    expect(push).toHaveBeenCalledTimes(1);
    pop({ [HOLD_STATE]: true });
    expect(asked).toHaveBeenCalledTimes(1);
  });

  it('Back after the hold ended passes through the page\'s own entry; never armed: nothing', () => {
    const back = vi.spyOn(history, 'back').mockImplementation(() => {});
    const asked = vi.fn();
    const g = new LeaveGuard(window, asked);
    pop(null);
    expect(back).not.toHaveBeenCalled();
    g.sync(true);
    g.sync(false);
    pop(null);
    expect(asked).not.toHaveBeenCalled();
    expect(back).toHaveBeenCalledTimes(1);
  });

  const referrer = (v: string) => Object.defineProperty(document, 'referrer', { value: v, configurable: true });
  const navigationApi = (canGoBack: boolean | undefined) => Object.defineProperty(window, 'navigation', { value: canGoBack === undefined ? undefined : { canGoBack }, configurable: true });
  afterEach(() => { referrer(''); navigationApi(undefined); });

  it('pageBehind: the Navigation API wins; else a same-origin referrer; else nothing', () => {
    navigationApi(false);
    referrer(`${location.origin}/events`);
    expect(pageBehind(window)).toBe(false); // e.g. new tab → /events → Back: the checkout is the first entry
    navigationApi(true);
    referrer('');
    expect(pageBehind(window)).toBe(true);
    navigationApi(undefined);
    expect(pageBehind(window)).toBe(false);
    referrer('https://pay.example.com/x');
    expect(pageBehind(window)).toBe(false);
    referrer(`${location.origin}/events`);
    expect(pageBehind(window)).toBe(true);
  });

  it('back(): clears the prompt and goes back when a page is behind; no fallback once the page is gone', () => {
    const back = vi.spyOn(history, 'back').mockImplementation(() => { window.dispatchEvent(new Event('pagehide')); });
    navigationApi(true);
    const fallback = vi.fn();
    const g = new LeaveGuard(window, () => {});
    g.sync(true);
    g.back(fallback);
    expect(unloadAsks()).toBe(false);
    expect(back).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(BACK_SAFETY_MS * 2);
    expect(fallback).not.toHaveBeenCalled(); // a bfcache restore later does not fire it either
  });

  it('back(): history.back() went nowhere (the page is still here after the safety delay): the fallback', () => {
    vi.spyOn(history, 'back').mockImplementation(() => {});
    navigationApi(true);
    const fallback = vi.fn();
    const g = new LeaveGuard(window, () => {});
    g.sync(true);
    g.back(fallback);
    vi.advanceTimersByTime(BACK_SAFETY_MS - 1);
    expect(fallback).not.toHaveBeenCalled(); // a slow previous page gets its time
    vi.advanceTimersByTime(1);
    expect(fallback).toHaveBeenCalledTimes(1);
  });

  it('back(): nothing behind: the fallback at once, no history.back', () => {
    const back = vi.spyOn(history, 'back').mockImplementation(() => {});
    navigationApi(false);
    const fallback = vi.fn();
    const g = new LeaveGuard(window, () => {});
    g.sync(true);
    g.back(fallback);
    expect(back).not.toHaveBeenCalled();
    expect(fallback).toHaveBeenCalledTimes(1);
  });
});
