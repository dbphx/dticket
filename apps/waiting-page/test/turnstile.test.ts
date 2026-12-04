// @vitest-environment jsdom
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it, vi } from 'vitest';
import { TurnstileWidget, type TurnstileApi, type TurnstileOptions, type TurnstileState } from '../src/turnstile.js';

function fakeApi() {
  let opts: TurnstileOptions | null = null;
  const api: TurnstileApi & { opts: () => TurnstileOptions } = {
    render: vi.fn((_el: HTMLElement, o: TurnstileOptions) => { opts = o; return 'w1'; }),
    reset: vi.fn(),
    opts: () => opts!,
  };
  return api;
}
const tick = () => new Promise((r) => setTimeout(r, 0));

describe('turnstile.ts is shared with apps/web (GO-API-132)', () => {
  it('apps/web and apps/waiting-page have the same turnstile.ts', () => {
    const web = readFileSync(resolve(process.cwd(), '../web/src/turnstile.ts'), 'utf8');
    const waiting = readFileSync(resolve(process.cwd(), 'src/turnstile.ts'), 'utf8');
    expect(waiting).toBe(web);
  });
});

describe('the waiting page widget (managed, wr-join / wr-redeem)', () => {
  it('renders with the action, interaction-only appearance, auto (dark) theme, compact size and the language', async () => {
    const api = fakeApi();
    const w = new TurnstileWidget('0xKEY', document.createElement('div'), async () => api, 'en',
      { action: 'wr-join', appearance: 'interaction-only', theme: 'auto', size: 'compact' });
    await w.ready();
    expect(api.opts()).toMatchObject({ sitekey: '0xKEY', action: 'wr-join', appearance: 'interaction-only', theme: 'auto', size: 'compact', language: 'en' });
  });

  it('reports its state: interactive when Cloudflare asks the buyer, solved, expired, error, timeout', async () => {
    const api = fakeApi();
    const states: TurnstileState[] = [];
    const w = new TurnstileWidget('0xKEY', document.createElement('div'), async () => api, 'vi', { action: 'wr-join', onState: (s) => states.push(s) });
    await w.ready();
    const o = api.opts();
    o['before-interactive-callback']!();
    o.callback!('t1');
    o['expired-callback']!();
    o['error-callback']!();
    o['timeout-callback']!();
    expect(states).toEqual(['interactive', 'solved', 'expired', 'error', 'timeout']);
  });

  it('an expired token is never handed out; the next one is', async () => {
    const api = fakeApi();
    const w = new TurnstileWidget('0xKEY', document.createElement('div'), async () => api, 'vi', { action: 'wr-join' });
    await w.ready();
    api.opts().callback!('old');
    api.opts()['expired-callback']!();
    const p = w.token();
    await tick();
    api.opts().callback!('new');
    expect(await p).toBe('new');
  });

  it('error-callback / timeout-callback reject the attempt at once', async () => {
    const api = fakeApi();
    const w = new TurnstileWidget('0xKEY', document.createElement('div'), async () => api, 'vi', { action: 'wr-redeem' });
    await w.ready();
    let p = w.token();
    await tick();
    api.opts()['error-callback']!('110200');
    await expect(p).rejects.toThrow('BOT_CHECK_UNAVAILABLE');
    p = w.token();
    await tick();
    api.opts()['timeout-callback']!();
    await expect(p).rejects.toThrow('BOT_CHECK_PENDING');
  });

  it('script blocked: BOT_CHECK_UNAVAILABLE, and a retry loads it again', async () => {
    const api = fakeApi();
    let blocked = true;
    const load = vi.fn(async () => { if (blocked) throw new Error('blocked'); return api; });
    const w = new TurnstileWidget('0xKEY', document.createElement('div'), load, 'vi', { action: 'wr-join' });
    await expect(w.token()).rejects.toThrow('BOT_CHECK_UNAVAILABLE');
    blocked = false;
    const p = w.token();
    await tick();
    api.opts().callback!('t');
    expect(await p).toBe('t');
    expect(load).toHaveBeenCalledTimes(2);
  });
});
