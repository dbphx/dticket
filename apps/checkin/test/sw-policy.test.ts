import { describe, expect, it } from 'vitest';
import { cacheName, staleCaches, swRoute, useCachedShell } from '../src/sw-policy.js';

const o = 'https://x.test';
const u = (p: string) => new URL(p, o);

describe('swRoute', () => {
  it('the shell is the navigation to /checkin/; assets under /checkin/assets/; everything else passes', () => {
    expect(swRoute(u('/checkin/'), 'GET', o, 'navigate')).toBe('shell');
    expect(swRoute(u('/checkin'), 'GET', o, 'navigate')).toBe('shell');
    expect(swRoute(u('/checkin/assets/index-abc.js'), 'GET', o, 'cors')).toBe('asset');
    expect(swRoute(u('/checkin/manifest.webmanifest'), 'GET', o, 'cors')).toBe('asset');
    expect(swRoute(u('/v1/checkin/sync?since=1'), 'GET', o, 'cors')).toBe('pass');
    expect(swRoute(u('/v1/checkin/scans'), 'POST', o, 'cors')).toBe('pass');
    expect(swRoute(u('/checkin/sw.js'), 'GET', o, 'cors')).toBe('pass');
    expect(swRoute(new URL('https://other.test/checkin/assets/a.js'), 'GET', o, 'cors')).toBe('pass');
    expect(swRoute(u('/tickets'), 'GET', o, 'navigate')).toBe('pass');
  });
  it('the cached shell answers with no network or a 5xx', () => {
    expect(useCachedShell(null)).toBe(true);
    expect(useCachedShell(502)).toBe(true);
    expect(useCachedShell(200)).toBe(false);
    expect(useCachedShell(404)).toBe(false);
  });
  it('old caches go, the web app’s do not', () => {
    expect(staleCaches([cacheName('a'), cacheName('b'), 'dt-tickets-x'], 'b')).toEqual([cacheName('a')]);
  });
});
