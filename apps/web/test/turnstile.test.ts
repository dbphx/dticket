import { describe, expect, it, vi } from 'vitest';
import { loadTurnstile, TurnstileWidget, type TurnstileApi, type TurnstileOptions } from '../src/turnstile.js';

function fakeApi() {
  let opts: TurnstileOptions | null = null;
  const api: TurnstileApi & { opts: () => TurnstileOptions } = {
    render: vi.fn((_el: HTMLElement, o: TurnstileOptions) => { opts = o; return 'w1'; }),
    reset: vi.fn(),
    opts: () => opts!,
  };
  return api;
}

describe('Turnstile on the checkout (managed widget, action "checkout", single-use tokens)', () => {
  it('no site key: off, no token, nothing loaded', async () => {
    const load = vi.fn();
    const w = new TurnstileWidget(null, document.createElement('div'), load);
    expect(w.enabled).toBe(false);
    expect(await w.token()).toBeUndefined();
    expect(load).not.toHaveBeenCalled();
  });

  it('renders once with the site key and action, hands each token out once, resets for a fresh one', async () => {
    const api = fakeApi();
    const box = document.createElement('div');
    const w = new TurnstileWidget('0xKEY', box, async () => api);
    await w.ready();
    expect(api.render).toHaveBeenCalledTimes(1);
    expect(api.opts()).toMatchObject({ sitekey: '0xKEY', action: 'checkout' });
    api.opts().callback!('tok-1');
    expect(await w.token()).toBe('tok-1');
    expect(api.reset).toHaveBeenCalledWith('w1'); // used: the widget fetches a new one
    // the next attempt waits for the fresh token, never the used one
    const next = w.token();
    api.opts().callback!('tok-2');
    expect(await next).toBe('tok-2');
  });

  it('an expired token is not handed out; reset() after BOT_CHECK_FAILED drops the current one', async () => {
    const api = fakeApi();
    const w = new TurnstileWidget('0xKEY', document.createElement('div'), async () => api);
    await w.ready();
    api.opts().callback!('old');
    api.opts()['expired-callback']!();
    const p = w.token();
    api.opts().callback!('new');
    expect(await p).toBe('new');
    api.opts().callback!('unused');
    w.reset();
    expect(api.reset).toHaveBeenLastCalledWith('w1');
    const q = w.token();
    api.opts().callback!('after-reset');
    expect(await q).toBe('after-reset');
  });

  it('times out with BOT_CHECK_PENDING when no token comes', async () => {
    vi.useFakeTimers();
    try {
      const api = fakeApi();
      const w = new TurnstileWidget('0xKEY', document.createElement('div'), async () => api);
      await w.ready();
      const p = w.token(5_000).catch((e: Error) => e.message);
      await vi.advanceTimersByTimeAsync(5_001);
      expect(await p).toBe('BOT_CHECK_PENDING');
    } finally {
      vi.useRealTimers();
    }
  });

  it('script failed to load: BOT_CHECK_UNAVAILABLE', async () => {
    const w = new TurnstileWidget('0xKEY', document.createElement('div'), async () => { throw new Error('blocked'); });
    await expect(w.token()).rejects.toThrow('BOT_CHECK_UNAVAILABLE');
  });
});

describe('Turnstile widget callbacks (GO-API-132, shared with the waiting page)', () => {
  it('error-callback rejects a waiting attempt with BOT_CHECK_UNAVAILABLE at once (not after the 30 s wait)', async () => {
    const api = fakeApi();
    const w = new TurnstileWidget('0xKEY', document.createElement('div'), async () => api);
    await w.ready();
    const p = w.token();
    await new Promise((r) => setTimeout(r, 0)); // the attempt is waiting for a token
    expect(api.opts()['error-callback']!('300030')).toBe(true);
    await expect(p).rejects.toThrow('BOT_CHECK_UNAVAILABLE');
  });

  it('an error before the attempt is reported to it at once, and the widget starts over', async () => {
    const api = fakeApi();
    const w = new TurnstileWidget('0xKEY', document.createElement('div'), async () => api);
    await w.ready();
    api.opts()['error-callback']!();
    await expect(w.token()).rejects.toThrow('BOT_CHECK_UNAVAILABLE');
    expect(api.reset).toHaveBeenCalledWith('w1');
    const next = w.token(); // the error is reported once; the next attempt waits for a token
    api.opts().callback!('fresh');
    expect(await next).toBe('fresh');
  });

  it('timeout-callback (interactive challenge unsolved) resets the widget and rejects BOT_CHECK_PENDING', async () => {
    const api = fakeApi();
    const w = new TurnstileWidget('0xKEY', document.createElement('div'), async () => api);
    await w.ready();
    const p = w.token();
    await new Promise((r) => setTimeout(r, 0));
    api.opts()['timeout-callback']!();
    await expect(p).rejects.toThrow('BOT_CHECK_PENDING');
    expect(api.reset).toHaveBeenCalledWith('w1');
  });

  it('a load failure can be retried: the next attempt loads again', async () => {
    const api = fakeApi();
    let fail = true;
    const load = vi.fn(async () => { if (fail) throw new Error('blocked'); return api; });
    const w = new TurnstileWidget('0xKEY', document.createElement('div'), load);
    await expect(w.ready()).rejects.toThrow('BOT_CHECK_UNAVAILABLE');
    fail = false;
    await w.ready();
    expect(load).toHaveBeenCalledTimes(2);
    expect(api.render).toHaveBeenCalledTimes(1);
  });

  it('the checkout keeps its defaults: action checkout, no appearance / theme / size set', async () => {
    const api = fakeApi();
    await new TurnstileWidget('0xKEY', document.createElement('div'), async () => api, 'en').ready();
    expect(api.opts()).toMatchObject({ action: 'checkout', language: 'en' });
    expect(api.opts().appearance).toBeUndefined();
    expect(api.opts().theme).toBeUndefined();
  });
});

describe('loadTurnstile: an element with id="turnstile" is not the api', () => {
  it('window.turnstile being the widget box (named access) still loads the script', async () => {
    const g = globalThis as unknown as { turnstile?: unknown };
    g.turnstile = document.createElement('div'); // what a browser's named access gives for <div id="turnstile">
    try {
      const doc = document.implementation.createHTMLDocument('t');
      const p = loadTurnstile(doc, 1_000);
      const s = doc.head.querySelector('script');
      expect(s?.src).toContain('challenges.cloudflare.com/turnstile');
      s!.onerror!(new Event('error'));
      await expect(p).rejects.toThrow('turnstile: load failed');
    } finally {
      delete g.turnstile;
    }
  });
});
