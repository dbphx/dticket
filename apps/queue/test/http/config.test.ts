import { randomBytes } from 'node:crypto';
import { describe, expect, it } from 'vitest';
import { exportJWK, generateKeyPair } from 'jose';
import { loadConfig } from '../../src/config.js';
import { loadAdmissionSigner } from '../../src/keys/admission-signer.js';

async function admissionEnv() {
  const privateJwk = await exportJWK((await generateKeyPair('EdDSA', { crv: 'Ed25519', extractable: true })).privateKey);
  return { WR_ADMISSION_KEYS: JSON.stringify([{ kid: 'a1', privateJwk }]), WR_ADMISSION_ACTIVE_KID: 'a1' };
}

const base = {
  DATABASE_URL: 'postgres://u:p@localhost:5432/d',
  REDIS_URL: 'redis://localhost:6379',
  WR_TICKET_KEYS: JSON.stringify({ t1: randomBytes(32).toString('base64') }),
  WR_TICKET_ACTIVE_KID: 't1',
};

describe('loadAdmissionSigner', () => {
  it('parses WR_ADMISSION_KEYS / WR_ADMISSION_ACTIVE_KID', async () => {
    const s = loadAdmissionSigner(await admissionEnv());
    expect(s.activeKid).toBe('a1');
    expect(s.jwks().keys[0]).toMatchObject({ kid: 'a1', crv: 'Ed25519' });
  });

  it('throws a clear error on bad input', async () => {
    expect(() => loadAdmissionSigner({})).toThrow(/WR_ADMISSION_KEYS/);
    expect(() => loadAdmissionSigner({ WR_ADMISSION_KEYS: 'nope', WR_ADMISSION_ACTIVE_KID: 'a1' })).toThrow(/JSON/);
    expect(() => loadAdmissionSigner({ WR_ADMISSION_KEYS: '[]', WR_ADMISSION_ACTIVE_KID: 'a1' })).toThrow(/non-empty/);
    const env = await admissionEnv();
    expect(() => loadAdmissionSigner({ ...env, WR_ADMISSION_ACTIVE_KID: 'zz' })).toThrow(/zz/);
    expect(() => loadAdmissionSigner({ ...env, WR_ADMISSION_KEYS: JSON.stringify([{ kid: 'a1', privateJwk: { kty: 'OKP', crv: 'Ed25519', x: 'x' } }]) })).toThrow(/private/);
  });
});

const prodAdapters = {
  IDENTITY_MODE: 'real', TURNSTILE_MODE: 'real', METRICS_MODE: 'real', STAFF_AUTH_MODE: 'real',
  IDENTITY_JWKS_URL: 'http://x/j', IDENTITY_ISSUER: 'i', IDENTITY_AUDIENCE: 'a', TURNSTILE_SECRET: 's',
};

describe('loadConfig', () => {
  it('http role: parses env and builds keys', async () => {
    const c = loadConfig({ ...base, ...(await admissionEnv()), WR_ROLE: 'http' });
    expect(c.role).toBe('http');
    expect(c.port).toBe(3000);
    expect(c.signer?.activeKid).toBe('a1');
    expect(c.ring?.activeKid).toBe('t1');
  });

  it('ADMIN_ENABLED: on by default outside production, off in production unless set', async () => {
    const env = { ...base, ...(await admissionEnv()), WR_ROLE: 'http' };
    expect(loadConfig(env).adminEnabled).toBe(true);
    expect(loadConfig({ ...env, ADMIN_ENABLED: 'false' }).adminEnabled).toBe(false);
    const ctl = { DATABASE_URL: base.DATABASE_URL, REDIS_URL: base.REDIS_URL, WR_ROLE: 'controller' };
    expect(loadConfig({ ...ctl, NODE_ENV: 'production', ...prodAdapters }).adminEnabled).toBe(false);
    expect(loadConfig({ ...ctl, NODE_ENV: 'production', ...prodAdapters, ADMIN_ENABLED: 'true' }).adminEnabled).toBe(true);
    expect(() => loadConfig({ ...env, ADMIN_ENABLED: 'yes' })).toThrow(/ADMIN_ENABLED/);
  });

  it('controller role does not need signing keys', () => {
    const c = loadConfig({ DATABASE_URL: base.DATABASE_URL, REDIS_URL: base.REDIS_URL, WR_ROLE: 'controller' });
    expect(c.role).toBe('controller');
    expect(c.signer).toBeUndefined();
  });

  it('fails with a message naming every problem', () => {
    expect(() => loadConfig({ WR_ROLE: 'nope' })).toThrow(/WR_ROLE[\s\S]*DATABASE_URL[\s\S]*REDIS_URL/);
    expect(() => loadConfig({ ...base, WR_ROLE: 'http' })).toThrow(/WR_ADMISSION_KEYS/);
    expect(() => loadConfig({ ...base, WR_ROLE: 'http', PORT: 'abc' })).toThrow(/PORT/);
  });

  it('production requires INTERNAL_TOKEN and real adapters', async () => {
    const env = { ...base, ...(await admissionEnv()), WR_ROLE: 'http', NODE_ENV: 'production' };
    expect(() => loadConfig(env)).toThrow(/INTERNAL_TOKEN/);
    expect(() => loadConfig({ ...env, INTERNAL_TOKEN: 'x'.repeat(32) })).toThrow(/mock/);
  });

  it('S4: PG pool size and connect timeout (http default 25 / 3 s, controller 10 / none)', async () => {
    const http = { ...base, ...(await admissionEnv()), WR_ROLE: 'http' };
    expect(loadConfig(http)).toMatchObject({ pgPoolMax: 25, pgConnectTimeoutMs: 3_000 });
    expect(loadConfig({ ...http, PG_POOL_MAX: '40', PG_CONNECT_TIMEOUT_MS: '1500' }))
      .toMatchObject({ pgPoolMax: 40, pgConnectTimeoutMs: 1_500 });
    const ctl = { DATABASE_URL: base.DATABASE_URL, REDIS_URL: base.REDIS_URL, WR_ROLE: 'controller' };
    expect(loadConfig(ctl)).toMatchObject({ pgPoolMax: 10, pgConnectTimeoutMs: undefined });
    expect(loadConfig({ ...ctl, PG_POOL_MAX: '5' }).pgPoolMax).toBe(5);
    expect(() => loadConfig({ ...ctl, PG_POOL_MAX: '0' })).toThrow(/PG_POOL_MAX/);
    expect(() => loadConfig({ ...ctl, PG_CONNECT_TIMEOUT_MS: 'x' })).toThrow(/PG_CONNECT_TIMEOUT_MS/);
  });

  it('trusted proxy: 1 hop by default, CIDRs win, CloudFront header opt-in', () => {
    const env = { DATABASE_URL: base.DATABASE_URL, REDIS_URL: base.REDIS_URL, WR_ROLE: 'controller' };
    expect(loadConfig(env)).toMatchObject({ trustProxy: 1, trustCloudfrontHeader: false });
    expect(loadConfig({ ...env, TRUST_PROXY_HOPS: '2' }).trustProxy).toBe(2);
    expect(loadConfig({ ...env, TRUST_PROXY_CIDRS: '10.0.0.0/8, 172.16.0.0/12' }).trustProxy).toEqual(['10.0.0.0/8', '172.16.0.0/12']);
    expect(loadConfig({ ...env, TRUST_CLOUDFRONT_HEADER: 'true' }).trustCloudfrontHeader).toBe(true);
    expect(() => loadConfig({ ...env, TRUST_CLOUDFRONT_HEADER: 'yes' })).toThrow(/TRUST_CLOUDFRONT_HEADER/);
  });
});
