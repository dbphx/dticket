// What the /tickets service worker (src/tickets-sw.ts) answers from its cache: the page shell and the built
// assets only; the api (JSON lives in localStorage, never in the SW cache), other origins and writes go to the
// network untouched. The cache name carries the build's version, so a deploy installs a new one.
import { describe, expect, it } from 'vitest';
import { CACHE_PREFIX, cacheName, staleCaches, swRoute, useCachedShell } from '../src/sw-policy.js';

const O = 'http://localhost:8080';
const r = (path: string, o: { method?: string; mode?: RequestMode; origin?: string } = {}) =>
  swRoute(new URL(path, o.origin ?? O), o.method ?? 'GET', O, o.mode ?? 'no-cors');

describe('tickets service worker policy', () => {
  it('the page itself (a navigation to /tickets) → the shell', () => {
    expect(r('/tickets', { mode: 'navigate' })).toBe('shell');
    expect(r('/tickets?x=1', { mode: 'navigate' })).toBe('shell');
    expect(r('/tickets/', { mode: 'navigate' })).toBe('shell');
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
    expect(cacheName('abc123')).toBe(`${CACHE_PREFIX}abc123`);
    expect(staleCaches([cacheName('old'), cacheName('abc123'), 'other-app'], 'abc123')).toEqual([cacheName('old')]);
  });
});
