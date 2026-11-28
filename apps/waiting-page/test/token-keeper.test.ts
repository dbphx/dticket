import { describe, expect, it, vi } from 'vitest';
import { RENEW_BEFORE_MS, TokenKeeper, refreshAccessToken, tokenExpMs } from '../src/token-keeper.js';

const jwt = (expSec: number) => `h.${btoa(JSON.stringify({ sub: 'c1', exp: expSec })).replace(/=+$/, '')}.s`;

function keeper(start: string | null, refresh: () => Promise<string | null>, now = { t: 1_000_000_000 }) {
  let stored = start;
  const k = new TokenKeeper({ read: () => stored, write: (t) => { stored = t; }, refresh, now: () => now.t });
  return { k, now, stored: () => stored };
}

describe('TokenKeeper: the waiting page renews the 15 min access token with the cookie', () => {
  it('reads exp from the token', () => {
    expect(tokenExpMs(jwt(2_000))).toBe(2_000_000);
    expect(tokenExpMs('nope')).toBeNull();
    expect(tokenExpMs(null)).toBeNull();
  });

  it('a fresh token is used as it is; one about to lapse (or missing) is renewed first', async () => {
    const refresh = vi.fn(async () => jwt(5_000));
    const k1 = keeper(jwt(1_000_000 + 900), refresh); // 900 s left
    expect(await k1.k.get()).toBe(jwt(1_000_000 + 900));
    expect(refresh).not.toHaveBeenCalled();
    const k2 = keeper(jwt(1_000_000 + RENEW_BEFORE_MS / 1000 - 1), refresh); // < 60 s left
    expect(await k2.k.get()).toBe(jwt(5_000));
    const k3 = keeper(null, refresh); // new tab: only the cookie
    expect(await k3.k.get()).toBe(jwt(5_000));
    expect(k3.stored()).toBe(jwt(5_000));
  });

  it('cookie session over: null (the page goes to /login)', async () => {
    const k = keeper(null, async () => null);
    expect(await k.k.get()).toBeNull();
  });

  it('one renewal at a time for concurrent callers', async () => {
    let resolve!: (v: string) => void;
    const refresh = vi.fn(() => new Promise<string | null>((r) => { resolve = r; }));
    const { k } = keeper(null, refresh);
    const a = k.get();
    const b = k.get();
    resolve(jwt(9_000));
    expect(await a).toBe(jwt(9_000));
    expect(await b).toBe(jwt(9_000));
    expect(refresh).toHaveBeenCalledOnce();
  });

  it('after a 401: renew once; refused again right after a renewal → sign in', async () => {
    const refresh = vi.fn(async () => jwt(9_000));
    const { k, now } = keeper(jwt(1_000_000 + 900), refresh);
    expect(await k.recover()).toBe(true);
    expect(await k.recover()).toBe(false); // renewed 0 s ago and still 401: do not loop
    now.t += 11_000;
    expect(await k.recover()).toBe(true);
    expect(refresh).toHaveBeenCalledTimes(2);
  });

  it('refreshAccessToken posts JSON with the cookie and reads accessToken', async () => {
    const f = vi.fn(async () => new Response(JSON.stringify({ accessToken: 'tok' }), { status: 200 }));
    expect(await refreshAccessToken(f as unknown as typeof fetch)).toBe('tok');
    const [url, init] = f.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('/v1/auth/refresh');
    expect(init.method).toBe('POST');
    expect(init.credentials).toBe('same-origin');
    expect((init.headers as Record<string, string>)['content-type']).toBe('application/json');
    const no = vi.fn(async () => new Response('{"error":{"code":"REFRESH_INVALID"}}', { status: 401 }));
    expect(await refreshAccessToken(no as unknown as typeof fetch)).toBeNull();
  });
});
