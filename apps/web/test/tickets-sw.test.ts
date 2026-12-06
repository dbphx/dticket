// What the /tickets service worker (src/tickets-sw.ts) answers from its cache: the page shell and the built
// assets only; the api (JSON lives in localStorage, never in the SW cache), other origins and writes go to the
// network untouched. The cache name carries the build's version, so a deploy installs a new one.
import { describe, expect, it } from 'vitest';
import { CACHE_PREFIX, cacheName, scopeTag, shellAnswer, staleCaches, swRoute, useCachedShell } from '../src/sw-policy.js';

const O = 'http://localhost:8080';
const r = (path: string, o: { method?: string; mode?: RequestMode; origin?: string } = {}) =>
  swRoute(new URL(path, o.origin ?? O), o.method ?? 'GET', O, o.mode ?? 'no-cors');

describe('tickets service worker policy', () => {
  it('the page itself (a navigation to /tickets) → the shell', () => {
    expect(r('/tickets', { mode: 'navigate' })).toBe('shell');
    expect(r('/tickets?x=1', { mode: 'navigate' })).toBe('shell');
    expect(r('/tickets/', { mode: 'navigate' })).toBe('shell');
  });
  it('"Quản lý vé" (/me/tickets) is the same page: the same cached shell, offline too', () => {
    expect(r('/me/tickets', { mode: 'navigate' })).toBe('shell');
    expect(r('/me/tickets?tab=orders', { mode: 'navigate' })).toBe('shell');
    expect(r('/me/tickets/', { mode: 'navigate' })).toBe('shell');
    expect(r('/me/tickets')).toBe('pass'); // not a navigation
    expect(r('/me', { mode: 'navigate' })).toBe('pass');
    expect(r('/v1/me/orders', { mode: 'cors' })).toBe('pass');
  });
  it('built assets → the precache', () => {
    expect(r('/_web/tickets-Ab12.js')).toBe('asset');
    expect(r('/_web/style-Cd34.css')).toBe('asset');
  });
  it('never the api, other paths, other origins or non-GET', () => {
    expect(r('/v1/me/tickets?upcoming=true')).toBe('pass');
    expect(r('/v1/me/tickets?upcoming=true', { mode: 'cors' })).toBe('pass');
    expect(r('/v1/auth/refresh', { method: 'POST' })).toBe('pass');
    expect(r('/tickets-sw.js')).toBe('pass');
    expect(r('/events', { mode: 'navigate' })).toBe('pass');
    expect(r('/_web/x.js', { origin: 'https://cdn.example' })).toBe('pass');
    expect(r('/_web/x.js', { method: 'POST' })).toBe('pass');
  });
  it('the shell falls back to the cache with no network and on a 5xx, never on 2xx/3xx/4xx', () => {
    expect(useCachedShell(null)).toBe(true);
    for (const s of [500, 502, 503, 504]) expect(useCachedShell(s), String(s)).toBe(true);
    for (const s of [200, 304, 404, 429]) expect(useCachedShell(s), String(s)).toBe(false);
  });
  it('one cache per version; older ones are stale, foreign caches are left alone', () => {
    expect(cacheName('abc123')).toBe(`${CACHE_PREFIX}tickets-abc123`);
    expect(staleCaches([cacheName('old'), cacheName('abc123'), 'other-app'], 'abc123')).toEqual([cacheName('old')]);
  });
  it('two registrations (/tickets, /me/tickets): each its own cache; an activate never deletes the other\'s', () => {
    expect(scopeTag('http://localhost:8080/tickets')).toBe('tickets');
    expect(scopeTag('http://localhost:8080/me/tickets')).toBe('me-tickets');
    expect(scopeTag('http://localhost:8080/me/tickets/')).toBe('me-tickets');
    expect(cacheName('v2', 'me-tickets')).toBe(`${CACHE_PREFIX}me-tickets-v2`);
    // a deploy: /tickets activates v2 while /me/tickets still serves v1 (and the reverse)
    const all = [cacheName('v1', 'tickets'), cacheName('v1', 'me-tickets'), cacheName('v2', 'tickets'), 'dt-tickets-0123456789abcdef', 'other-app'];
    expect(staleCaches(all, 'v2', 'tickets')).toEqual([cacheName('v1', 'tickets'), 'dt-tickets-0123456789abcdef']);
    expect(staleCaches(all, 'v2', 'me-tickets')).toEqual([cacheName('v1', 'me-tickets')]);
    expect(staleCaches([...all, cacheName('v2', 'me-tickets')], 'v2', 'me-tickets')).toEqual([cacheName('v1', 'me-tickets')]);
  });
});

describe('shellAnswer (network-first with a timeout)', () => {
  const page = (body: string, status = 200) => new Response(body, { status });
  const never = () => new Promise<Response>(() => undefined);
  it('the network answer when it comes in time', async () => {
    const r = await shellAnswer(async () => page('net'), async () => page('cache'), 50);
    expect(await r.text()).toBe('net');
  });
  it('the cached shell after the timeout (lie-fi), on no network, and on a 5xx', async () => {
    expect(await (await shellAnswer(never, async () => page('cache'), 20)).text()).toBe('cache');
    expect(await (await shellAnswer(async () => { throw new TypeError('offline'); }, async () => page('cache'), 50)).text()).toBe('cache');
    expect(await (await shellAnswer(async () => page('err', 502), async () => page('cache'), 50)).text()).toBe('cache');
  });
  it('no cached shell: waits for the slow network, else the 5xx, else fails', async () => {
    const slow = () => new Promise<Response>((res) => setTimeout(() => res(page('slow')), 40));
    expect(await (await shellAnswer(slow, async () => undefined, 10)).text()).toBe('slow');
    expect((await shellAnswer(async () => page('err', 503), async () => undefined, 50)).status).toBe(503);
    await expect(shellAnswer(async () => { throw new TypeError('offline'); }, async () => undefined, 50)).rejects.toThrow(TypeError);
  });
});
