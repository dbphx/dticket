import { describe, expect, it } from 'vitest';
import { cacheName, shellAnswer, staleCaches, swRoute, useCachedShell } from '../src/sw-policy.js';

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
