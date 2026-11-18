import { describe, it, expect } from 'vitest';
import { spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, writeFileSync, existsSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { loadTicketKeyring } from '../../src/keys/ticket-keyring.js';
import { AdmissionSigner } from '../../src/keys/admission-signer.js';

const script = resolve(__dirname, '../../../../tools/dev/keys-dev.ts');
const tsx = resolve(__dirname, '../../../../node_modules/.bin/tsx');
const run = (cwd: string, env: Record<string, string> = {}, args: string[] = []) =>
  spawnSync(tsx, [script, ...args], { cwd, env: { ...process.env, ...env }, encoding: 'utf8' });
const parse = (f: string) => Object.fromEntries(readFileSync(f, 'utf8').split('\n').filter(Boolean).map((l) => {
  const i = l.indexOf('='); let v = l.slice(i + 1); if (v.startsWith("'")) v = v.slice(1, -1); return [l.slice(0, i), v];
}));

describe('keys:dev', () => {
  it('writes loadable keys, preserves other lines', () => {
    const dir = mkdtempSync(join(tmpdir(), 'keys-dev-'));
    writeFileSync(join(dir, '.env.local'), 'FOO=bar\n');
    const r = run(dir);
    expect(r.status, r.stderr).toBe(0);
    const env = parse(join(dir, '.env.local'));
    expect(env.FOO).toBe('bar');
    expect(env.WR_TICKET_ACTIVE_KID).toBe('wrt-dev-1');
    expect(readFileSync(join(dir, '.env.local'), 'utf8').match(/^WR_TICKET_ACTIVE_KID=/gm)).toHaveLength(1);
    const ring = loadTicketKeyring(env);
    expect(Object.keys(ring.keys).sort()).toEqual(['wrt-dev-1', 'wrt-dev-2']);
    expect(() => new AdmissionSigner(JSON.parse(env.WR_ADMISSION_KEYS!), env.WR_ADMISSION_ACTIVE_KID!)).not.toThrow();
    // Go api identity (backend/internal/identity): signing key, pepper, dev env and the URLs / iss / aud
    const jwk = JSON.parse(env.IDENTITY_PRIVATE_JWK!);
    expect(jwk.kty).toBe('OKP');
    expect(jwk.crv).toBe('Ed25519');
    expect(jwk.d).toBeTruthy();
    expect(env.IDENTITY_KID).toBe('idk-dev-1');
    expect(Buffer.from(env.OTP_PEPPER!, 'base64url').length).toBe(32);
    expect(env.APP_ENV).toBe('development');
    expect(env.IDENTITY_DEV).toBe('1');
    expect(env.COOKIE_INSECURE).toBe('1');
    expect(env.TRUST_PROXY_HOPS).toBe('1');
    expect(env.IDENTITY_JWKS_URL).toBe('http://localhost:4020/v1/auth/.well-known/jwks.json');
    expect(env.IDENTITY_ISSUER).toBe('dticket-identity');
    expect(env.IDENTITY_AUDIENCE).toBe('web');
    expect(env.MOCK_IDENTITY_PRIVATE_JWK).toBeUndefined();
  });
  it('rerun keeps existing values; --force rotates; file mode 0600', () => {
    const dir = mkdtempSync(join(tmpdir(), 'keys-dev-'));
    const file = join(dir, '.env.local');
    writeFileSync(file, 'FOO=bar\n', { mode: 0o644 });
    expect(run(dir).status).toBe(0);
    const first = readFileSync(file, 'utf8');
    expect(statSync(file).mode & 0o777).toBe(0o600);
    expect(run(dir).status).toBe(0);
    expect(readFileSync(file, 'utf8')).toBe(first);
    const before = parse(file);
    expect(run(dir, {}, ['--force']).status).toBe(0);
    const forced = parse(file);
    expect(forced.FOO).toBe('bar');
    expect(forced.WR_TICKET_KEYS).not.toBe(before.WR_TICKET_KEYS);
    expect(readFileSync(file, 'utf8')).not.toBe(first);
  });
  it('refuses in production', () => {
    for (const env of [{ NODE_ENV: 'production' }, { APP_ENV: 'production' }]) {
      const dir = mkdtempSync(join(tmpdir(), 'keys-dev-'));
      const r = run(dir, env);
      expect(r.status).not.toBe(0);
      expect(existsSync(join(dir, '.env.local'))).toBe(false);
    }
  });
});
