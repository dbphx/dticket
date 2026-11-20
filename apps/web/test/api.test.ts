import { describe, expect, it, vi } from 'vitest';
import { ACCESS_KEY, Api, ApiError } from '../src/api.js';
import { memoryStorage } from '../src/storage.js';

type Call = { url: string; init: RequestInit };

function json(status: number, body: unknown, headers: Record<string, string> = {}): Response {
  return new Response(body === undefined ? null : JSON.stringify(body), {
    status, headers: { 'content-type': 'application/json', ...headers },
  });
}

function fake(...answers: Array<Response | Error>) {
  const calls: Call[] = [];
  const fn = vi.fn(async (url: string | URL | Request, init?: RequestInit) => {
    calls.push({ url: String(url), init: init ?? {} });
    const a = answers.shift();
    if (!a) throw new Error(`unexpected fetch ${String(url)}`);
    if (a instanceof Error) throw a;
    return a;
  });
  return { fn: fn as unknown as typeof fetch, calls };
}

const hdr = (c: Call, k: string) => new Headers(c.init.headers).get(k);

describe('Api', () => {
  it('uses ACCESS_KEY dt_access, the waiting page key', () => {
    expect(ACCESS_KEY).toBe('dt_access');
  });

  it('sends the bearer token, same-origin credentials, JSON body', async () => {
    const s = memoryStorage();
    s.setItem(ACCESS_KEY, 'tok1');
    const f = fake(json(201, { orderId: 'o1', status: 'PENDING_PAYMENT' }));
    const api = new Api({ storage: s, fetch: f.fn });
    const r = await api.call<{ orderId: string }>('POST', '/v1/me/orders', { auth: true, body: {}, headers: { 'x-admission-token': 'adm' } });
    expect(r).toEqual({ status: 201, data: { orderId: 'o1', status: 'PENDING_PAYMENT' } });
    expect(f.calls[0]!.url).toBe('/v1/me/orders');
    expect(f.calls[0]!.init.method).toBe('POST');
    expect(f.calls[0]!.init.credentials).toBe('same-origin');
    expect(hdr(f.calls[0]!, 'authorization')).toBe('Bearer tok1');
    expect(hdr(f.calls[0]!, 'x-admission-token')).toBe('adm');
    expect(hdr(f.calls[0]!, 'content-type')).toBe('application/json');
    expect(f.calls[0]!.init.body).toBe('{}');
  });

  it('on 401 refreshes once, stores the new token and retries', async () => {
    const s = memoryStorage();
    s.setItem(ACCESS_KEY, 'old');
    const f = fake(
      json(401, { error: { code: 'UNAUTHENTICATED', message: 'x', details: null } }),
      json(200, { accessToken: 'new', expiresIn: 900, customer: { id: 'c' } }),
      json(200, { ok: true }),
    );
    const api = new Api({ storage: s, fetch: f.fn });
    const r = await api.call('GET', '/v1/me/orders/1', { auth: true });
    expect(r.status).toBe(200);
    expect(f.calls.map((c) => c.url)).toEqual(['/v1/me/orders/1', '/v1/auth/refresh', '/v1/me/orders/1']);
    expect(f.calls[1]!.init.method).toBe('POST');
    expect(f.calls[1]!.init.credentials).toBe('same-origin');
    expect(hdr(f.calls[2]!, 'authorization')).toBe('Bearer new');
    expect(s.getItem(ACCESS_KEY)).toBe('new');
  });

  it('a second 401 after the refresh is not retried again', async () => {
    const s = memoryStorage();
    s.setItem(ACCESS_KEY, 'old');
    const f = fake(
      json(401, { error: { code: 'UNAUTHENTICATED' } }),
      json(200, { accessToken: 'new' }),
      json(401, { error: { code: 'UNAUTHENTICATED' } }),
    );
    const api = new Api({ storage: s, fetch: f.fn });
    await expect(api.call('GET', '/x', { auth: true })).rejects.toMatchObject({ status: 401, code: 'UNAUTHENTICATED' });
    expect(f.calls).toHaveLength(3);
  });

  it('refresh failure clears the token and throws UNAUTHENTICATED', async () => {
    const s = memoryStorage();
    s.setItem(ACCESS_KEY, 'old');
    const f = fake(
      json(401, { error: { code: 'UNAUTHENTICATED' } }),
      json(401, { error: { code: 'REFRESH_INVALID' } }),
    );
    const api = new Api({ storage: s, fetch: f.fn });
    const e = await api.call('GET', '/x', { auth: true }).catch((x: unknown) => x);
    expect(e).toBeInstanceOf(ApiError);
    expect(e).toMatchObject({ status: 401, code: 'UNAUTHENTICATED' });
    expect(s.getItem(ACCESS_KEY)).toBeNull();
  });

  it('a refresh that fails on the network or with 5xx keeps the token and surfaces the error (not signed out)', async () => {
    for (const fail of [new TypeError('offline'), json(502, { error: { code: 'INTERNAL' } })]) {
      const s = memoryStorage();
      s.setItem(ACCESS_KEY, 'old');
      const f = fake(json(401, { error: { code: 'UNAUTHENTICATED' } }), fail);
      const api = new Api({ storage: s, fetch: f.fn });
      const e = (await api.call('GET', '/x', { auth: true }).catch((x: unknown) => x)) as ApiError;
      expect(e).toBeInstanceOf(ApiError);
      expect(e.code).not.toBe('UNAUTHENTICATED');
      expect(['NETWORK', 'INTERNAL']).toContain(e.code);
      expect(s.getItem(ACCESS_KEY)).toBe('old');
    }
  });

  it('refresh(): false only on 401, throws on network errors', async () => {
    const f = fake(json(401, { error: { code: 'REFRESH_INVALID' } }), new TypeError('offline'));
    const api = new Api({ storage: memoryStorage(), fetch: f.fn });
    await expect(api.refresh()).resolves.toBe(false);
    await expect(api.refresh()).rejects.toMatchObject({ code: 'NETWORK' });
  });

  it('no token yet: tries the refresh cookie first', async () => {
    const s = memoryStorage();
    const f = fake(json(200, { accessToken: 'fresh' }), json(200, { ok: 1 }));
    const api = new Api({ storage: s, fetch: f.fn });
    await api.call('GET', '/x', { auth: true });
    expect(f.calls.map((c) => c.url)).toEqual(['/v1/auth/refresh', '/x']);
    expect(hdr(f.calls[1]!, 'authorization')).toBe('Bearer fresh');
  });

  it('concurrent refreshes share one request', async () => {
    const s = memoryStorage();
    const f = fake(json(200, { accessToken: 'one' }));
    const api = new Api({ storage: s, fetch: f.fn });
    const [a, b] = await Promise.all([api.refresh(), api.refresh()]);
    expect(a && b).toBe(true);
    expect(f.calls).toHaveLength(1);
  });

  it('unauthenticated calls never refresh and send no bearer', async () => {
    const s = memoryStorage();
    s.setItem(ACCESS_KEY, 'tok');
    const f = fake(json(200, { items: [] }));
    const api = new Api({ storage: s, fetch: f.fn });
    await api.call('GET', '/v1/events?status=on_sale');
    expect(hdr(f.calls[0]!, 'authorization')).toBeNull();
  });

  it('maps the error body, details and Retry-After', async () => {
    const f = fake(json(429, { error: { code: 'RATE_LIMITED', message: 'm', details: { retryAfter: 42 } } }, { 'retry-after': '42' }));
    const api = new Api({ storage: memoryStorage(), fetch: f.fn });
    const e = (await api.call('POST', '/v1/auth/otp/request', { body: {} }).catch((x: unknown) => x)) as ApiError;
    expect(e).toMatchObject({ status: 429, code: 'RATE_LIMITED', details: { retryAfter: 42 }, retryAfterS: 42 });
  });

  it('non-JSON errors and network failures get synthetic codes', async () => {
    const f = fake(new Response('bad gateway', { status: 502 }), new TypeError('Failed to fetch'));
    const api = new Api({ storage: memoryStorage(), fetch: f.fn });
    await expect(api.call('GET', '/a')).rejects.toMatchObject({ status: 502, code: 'HTTP_502', details: {} });
    await expect(api.call('GET', '/b')).rejects.toMatchObject({ status: 0, code: 'NETWORK' });
  });

  it('logout posts to /v1/auth/logout and forgets the token even if it fails', async () => {
    const s = memoryStorage();
    s.setItem(ACCESS_KEY, 'tok');
    const f = fake(new TypeError('offline'));
    const api = new Api({ storage: s, fetch: f.fn });
    await api.logout();
    expect(f.calls[0]!.url).toBe('/v1/auth/logout');
    expect(s.getItem(ACCESS_KEY)).toBeNull();
  });

  // the api takes the cookie-bearing auth POSTs as application/json only (login CSRF, 415 otherwise)
  it('refresh and logout send a JSON body', async () => {
    const f = fake(json(200, { accessToken: 't' }), json(204, undefined));
    const api = new Api({ storage: memoryStorage(), fetch: f.fn });
    await api.refresh();
    await api.logout();
    for (const c of f.calls) {
      expect(hdr(c, 'content-type')).toBe('application/json');
      expect(c.init.body).toBe('{}');
    }
  });
});
