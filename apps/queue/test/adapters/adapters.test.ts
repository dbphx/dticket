import { describe, it, expect, beforeAll, afterAll, vi } from 'vitest';
import { SignJWT, generateKeyPair } from 'jose';
import { buildMockIdentity } from '@dticket/mock-identity';
import { JwksAccessTokenVerifier, AuthError } from '../../src/adapters/access-token.js';
import { MockCustomerDirectory, RealCustomerDirectory } from '../../src/adapters/customer-directory.js';
import { MockTurnstileVerifier, RealTurnstileVerifier } from '../../src/adapters/turnstile.js';
import { DevMetrics, RealMetrics } from '../../src/adapters/metrics.js';
import { MockStaffAuth, RealStaffAuth } from '../../src/adapters/staff-auth.js';
import { createAdapters } from '../../src/adapters/index.js';

let app: Awaited<ReturnType<typeof buildMockIdentity>>;
let base: string;
const verifier = () => new JwksAccessTokenVerifier(`${base}/.well-known/jwks.json`, { issuer: 'mock-identity', audience: 'dticket' });
const mint = async (body: object = {}) => {
  const r = await fetch(`${base}/dev/token`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(body) });
  return (await r.json()) as { accessToken: string; customerId: string };
};

beforeAll(async () => {
  app = await buildMockIdentity({});
  await app.listen({ port: 0, host: '127.0.0.1' });
  const a = app.server.address();
  base = `http://127.0.0.1:${typeof a === 'object' && a ? a.port : 0}`;
});
afterAll(async () => { await app.close(); });

describe('JwksAccessTokenVerifier + mock identity', () => {
  it('mock identity token verifies via JWKS URL', async () => {
    const { accessToken, customerId } = await mint({ phoneVerified: false });
    const r = await verifier().verify(`Bearer ${accessToken}`);
    expect(r.customerId).toBe(customerId);
    expect(r.claims.phone_verified).toBe(false);
    expect(r.claims.blocked).toBe(false);
  });
  it('uses given customerId', async () => {
    const { accessToken } = await mint({ customerId: 'abc' });
    expect((await verifier().verify(`Bearer ${accessToken}`)).customerId).toBe('abc');
  });
  it('expired token -> 401 (genuinely expired, valid signature)', async () => {
    const old = await buildMockIdentity({ ttlSeconds: -60 });
    await old.listen({ port: 0, host: '127.0.0.1' });
    const a = old.server.address();
    const url = `http://127.0.0.1:${typeof a === 'object' && a ? a.port : 0}`;
    try {
      const r = await fetch(`${url}/dev/token`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: '{}' });
      const { accessToken } = (await r.json()) as { accessToken: string };
      const v = new JwksAccessTokenVerifier(`${url}/.well-known/jwks.json`, { issuer: 'mock-identity', audience: 'dticket' });
      await expect(v.verify(`Bearer ${accessToken}`)).rejects.toMatchObject({ status: 401 });
    } finally { await old.close(); }
  });
  it('token signed by a foreign key -> 401', async () => {
    const { privateKey } = await generateKeyPair('EdDSA', { crv: 'Ed25519' });
    const t = await new SignJWT({}).setProtectedHeader({ alg: 'EdDSA', kid: 'x' }).setSubject('s')
      .setIssuer('mock-identity').setAudience('dticket').setIssuedAt().setExpirationTime('5m').sign(privateKey);
    await expect(verifier().verify(`Bearer ${t}`)).rejects.toMatchObject({ status: 401 });
  });
  it('missing/garbage/malformed header -> 401 AuthError', async () => {
    for (const h of [undefined, '', 'Bearer', 'Bearer garbage', 'Basic abc']) {
      await expect(verifier().verify(h as string)).rejects.toBeInstanceOf(AuthError);
    }
    await expect(verifier().verify(undefined as unknown as string)).rejects.toMatchObject({ status: 401 });
  });
  it('wrong audience -> 401', async () => {
    const { accessToken } = await mint();
    const v = new JwksAccessTokenVerifier(`${base}/.well-known/jwks.json`, { issuer: 'mock-identity', audience: 'other' });
    await expect(v.verify(`Bearer ${accessToken}`)).rejects.toMatchObject({ status: 401 });
  });
  it('blocked flag is carried', async () => {
    const { accessToken } = await mint({ blocked: true });
    const r = await verifier().verify(`Bearer ${accessToken}`);
    expect(await new MockCustomerDirectory().get(r.customerId, r.claims)).toEqual({ phoneVerified: true, blocked: true });
  });
});

describe('CustomerDirectory', () => {
  it('mock reads phone_verified/blocked claims, defaults false/false', async () => {
    const d = new MockCustomerDirectory();
    expect(await d.get('c', { phone_verified: true, blocked: false })).toEqual({ phoneVerified: true, blocked: false });
    expect(await d.get('c', {})).toEqual({ phoneVerified: false, blocked: false });
  });
  it('real not implemented', async () => {
    await expect(new RealCustomerDirectory().get('c', {})).rejects.toThrow('not implemented: identity customer lookup (spec 04)');
  });
});

describe('TurnstileVerifier', () => {
  it('mock: "pass" -> true, anything else -> false', async () => {
    const t = new MockTurnstileVerifier();
    expect(await t.verify('pass', 'wr-join', '1.1.1.1')).toBe(true);
    expect(await t.verify('nope', 'wr-join', '1.1.1.1')).toBe(false);
    expect(await t.verify(undefined, 'wr-join', '1.1.1.1')).toBe(false);
  });
  it('real: posts to siteverify, checks success and action (stubbed fetch)', async () => {
    const f = vi.fn(async () => new Response(JSON.stringify({ success: true, action: 'wr-join' })));
    const t = new RealTurnstileVerifier('sec', f as unknown as typeof fetch);
    expect(await t.verify('tok', 'wr-join', '9.9.9.9')).toBe(true);
    const [url, init] = f.mock.calls[0] as unknown as [string, RequestInit];
    expect(url).toBe('https://challenges.cloudflare.com/turnstile/v0/siteverify');
    const body = new URLSearchParams(String(init.body));
    expect(Object.fromEntries(body)).toEqual({ secret: 'sec', response: 'tok', remoteip: '9.9.9.9' });
  });
  it('real: wrong action, failure, missing token, http error, network error -> false', async () => {
    const mk = (r: () => Promise<Response>) => new RealTurnstileVerifier('s', vi.fn(r) as unknown as typeof fetch);
    expect(await mk(async () => new Response(JSON.stringify({ success: true, action: 'wr-redeem' }))).verify('t', 'wr-join', 'i')).toBe(false);
    expect(await mk(async () => new Response(JSON.stringify({ success: false }))).verify('t', 'wr-join', 'i')).toBe(false);
    expect(await mk(async () => new Response('x', { status: 500 })).verify('t', 'wr-join', 'i')).toBe(false);
    expect(await mk(async () => { throw new Error('net'); }).verify('t', 'wr-join', 'i')).toBe(false);
    const f = vi.fn();
    expect(await new RealTurnstileVerifier('s', f as unknown as typeof fetch).verify(undefined, 'wr-join', 'i')).toBe(false);
    expect(f).not.toHaveBeenCalled();
  });
});

describe('Metrics', () => {
  it('DevMetrics holds value', async () => {
    const m = new DevMetrics();
    expect(await m.read()).toBeNull();
    const h = { holdP95Ms: 1, pgCpu: 2, api5xxPct: 3, ts: 4 };
    m.set(h);
    expect(await m.read()).toEqual(h);
  });
  it('real not implemented', async () => {
    await expect(new RealMetrics().read()).rejects.toThrow('not implemented: CloudWatch metrics (spec 05 §7)');
  });
});

describe('StaffAuth', () => {
  const id = '0190a6c2-1b2c-7d3e-8f40-123456789abc';
  it('mock accepts uuid header', async () => {
    expect(await new MockStaffAuth().verify({ headers: { 'x-dev-staff': id } })).toEqual({ staffId: id });
  });
  it('mock rejects missing / non-uuid / array with 401', async () => {
    for (const h of [undefined, 'nope', [id, id]]) {
      await expect(new MockStaffAuth().verify({ headers: { 'x-dev-staff': h } })).rejects.toMatchObject({ status: 401 });
    }
  });
  it('real not implemented', async () => {
    // an AuthError (→ 401), never a plain Error (→ 500)
    await expect(new RealStaffAuth().verify({ headers: {} })).rejects.toBeInstanceOf(AuthError);
  });
});

describe('createAdapters', () => {
  it('picks mock per mode', async () => {
    const a = createAdapters({ IDENTITY_MODE: 'mock', TURNSTILE_MODE: 'mock', METRICS_MODE: 'mock', STAFF_AUTH_MODE: 'mock', IDENTITY_JWKS_URL: `${base}/.well-known/jwks.json` });
    expect(a.turnstile).toBeInstanceOf(MockTurnstileVerifier);
    expect(a.metrics).toBeInstanceOf(DevMetrics);
    const { accessToken } = await mint();
    expect((await a.accessToken.verify(`Bearer ${accessToken}`)).customerId).toBeTruthy();
  });
  it('mock identity mode honours IDENTITY_ISSUER / IDENTITY_AUDIENCE (Go api identity dev tokens)', async () => {
    const a = createAdapters({ IDENTITY_MODE: 'mock', IDENTITY_JWKS_URL: `${base}/.well-known/jwks.json`, IDENTITY_ISSUER: 'dticket-identity', IDENTITY_AUDIENCE: 'web' });
    expect(a.customers).toBeInstanceOf(MockCustomerDirectory);
    const { accessToken } = await mint(); // mock-identity / dticket
    await expect(a.accessToken.verify(`Bearer ${accessToken}`)).rejects.toBeInstanceOf(AuthError);
  });
  it('real turnstile requires secret; real modes selected', () => {
    expect(() => createAdapters({ TURNSTILE_MODE: 'real' })).toThrow(/TURNSTILE_SECRET/);
    const a = createAdapters({ IDENTITY_MODE: 'real', TURNSTILE_MODE: 'real', TURNSTILE_SECRET: 's', METRICS_MODE: 'real', STAFF_AUTH_MODE: 'real',
      IDENTITY_JWKS_URL: 'http://x/jwks', IDENTITY_ISSUER: 'i', IDENTITY_AUDIENCE: 'a' });
    expect(a.turnstile).toBeInstanceOf(RealTurnstileVerifier);
    expect(a.customers).toBeInstanceOf(RealCustomerDirectory);
    expect(() => createAdapters({ IDENTITY_MODE: 'real' })).toThrow(/IDENTITY_ISSUER/);
  });
  it('production fails closed on unset/mock modes and missing JWKS URL', () => {
    expect(() => createAdapters({ NODE_ENV: 'production' })).toThrow(/IDENTITY_MODE is unset.*IDENTITY_JWKS_URL is unset/);
    expect(() => createAdapters({ NODE_ENV: 'production', IDENTITY_MODE: 'real', TURNSTILE_MODE: 'real', METRICS_MODE: 'real', STAFF_AUTH_MODE: 'mock',
      IDENTITY_JWKS_URL: 'http://x/j', IDENTITY_ISSUER: 'i', IDENTITY_AUDIENCE: 'a', TURNSTILE_SECRET: 's' })).toThrow(/STAFF_AUTH_MODE=mock/);
    expect(() => createAdapters({ NODE_ENV: 'production', IDENTITY_MODE: 'real', TURNSTILE_MODE: 'real', METRICS_MODE: 'real', STAFF_AUTH_MODE: 'real',
      IDENTITY_ISSUER: 'i', IDENTITY_AUDIENCE: 'a', TURNSTILE_SECRET: 's' })).toThrow(/IDENTITY_JWKS_URL is unset/);
  });
  it('production with all real modes and JWKS URL is accepted', () => {
    expect(() => createAdapters({ NODE_ENV: 'production', IDENTITY_MODE: 'real', TURNSTILE_MODE: 'real', METRICS_MODE: 'real', STAFF_AUTH_MODE: 'real',
      IDENTITY_JWKS_URL: 'http://x/j', IDENTITY_ISSUER: 'i', IDENTITY_AUDIENCE: 'a', TURNSTILE_SECRET: 's' })).not.toThrow();
  });
  it('non-production keeps mock defaults', () => {
    expect(() => createAdapters({ NODE_ENV: 'development' })).not.toThrow();
  });
  it('JWKS outage calls onError and still 401s; bad token does not call onError', async () => {
    const onError = vi.fn();
    const down = new JwksAccessTokenVerifier('http://127.0.0.1:1/jwks.json', { issuer: 'mock-identity', audience: 'dticket', onError });
    const { accessToken } = await mint();
    await expect(down.verify(`Bearer ${accessToken}`)).rejects.toMatchObject({ status: 401 });
    expect(onError).toHaveBeenCalledTimes(1);
    const ok = new JwksAccessTokenVerifier(`${base}/.well-known/jwks.json`, { issuer: 'mock-identity', audience: 'dticket', onError });
    await expect(ok.verify('Bearer garbage')).rejects.toMatchObject({ status: 401 });
    expect(onError).toHaveBeenCalledTimes(1);
  });
  it('validly signed token without sub -> 401 and onError not called; throwing onError still 401s', async () => {
    const { privateKey } = await generateKeyPair('EdDSA', { crv: 'Ed25519', extractable: true });
    const { exportJWK } = await import('jose');
    const jwk = { ...(await exportJWK(privateKey)) };
    const app3 = await buildMockIdentity({ privateJwk: jwk, kid: 'k3' });
    await app3.listen({ port: 0, host: '127.0.0.1' });
    const a = app3.server.address();
    const url = `http://127.0.0.1:${typeof a === 'object' && a ? a.port : 0}`;
    try {
      const t = await new SignJWT({}).setProtectedHeader({ alg: 'EdDSA', kid: 'k3' })
        .setIssuer('mock-identity').setAudience('dticket').setIssuedAt().setExpirationTime('5m').sign(privateKey);
      const onError = vi.fn();
      const v = new JwksAccessTokenVerifier(`${url}/.well-known/jwks.json`, { issuer: 'mock-identity', audience: 'dticket', onError });
      await expect(v.verify(`Bearer ${t}`)).rejects.toMatchObject({ status: 401, message: 'token has no sub' });
      expect(onError).not.toHaveBeenCalled();
      const throwing = new JwksAccessTokenVerifier('http://127.0.0.1:1/j.json', { issuer: 'mock-identity', audience: 'dticket', onError: () => { throw new Error('logger down'); } });
      await expect(throwing.verify(`Bearer ${t}`)).rejects.toMatchObject({ status: 401 });
    } finally { await app3.close(); }
  });
  it('rejects invalid mode', () => {
    expect(() => createAdapters({ IDENTITY_MODE: 'bogus' })).toThrow();
  });
});
