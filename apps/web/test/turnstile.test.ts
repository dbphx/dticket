import { describe, expect, it, vi } from 'vitest';
import { TurnstileWidget, type TurnstileApi, type TurnstileOptions } from '../src/turnstile.js';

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
