import { describe, it, expect } from 'vitest';
import { spawnSync } from 'node:child_process';
import { mkdtempSync, readFileSync, writeFileSync, existsSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { loadTicketKeyring } from '../../src/keys/ticket-keyring.js';
import { AdmissionSigner } from '../../src/keys/admission-signer.js';

const script = resolve(__dirname, '../../../../tools/dev/keys-dev.ts');
const tsx = resolve(__dirname, '../../../../node_modules/.bin/tsx');
const run = (cwd: string, env: Record<string, string> = {}) =>
  spawnSync(tsx, [script], { cwd, env: { ...process.env, ...env }, encoding: 'utf8' });
const parse = (f: string) => Object.fromEntries(readFileSync(f, 'utf8').split('\n').filter(Boolean).map((l) => {
  const i = l.indexOf('='); let v = l.slice(i + 1); if (v.startsWith("'")) v = v.slice(1, -1); return [l.slice(0, i), v];
}));

describe('keys:dev', () => {
  it('writes loadable keys, preserves other lines, replaces its own', () => {
    const dir = mkdtempSync(join(tmpdir(), 'keys-dev-'));
    writeFileSync(join(dir, '.env.local'), 'FOO=bar\nWR_TICKET_ACTIVE_KID=old\n');
    const r = run(dir);
    expect(r.status, r.stderr).toBe(0);
    const env = parse(join(dir, '.env.local'));
    expect(env.FOO).toBe('bar');
    expect(env.WR_TICKET_ACTIVE_KID).toBe('wrt-dev-1');
    expect(readFileSync(join(dir, '.env.local'), 'utf8').match(/^WR_TICKET_ACTIVE_KID=/gm)).toHaveLength(1);
    const ring = loadTicketKeyring(env);
    expect(Object.keys(ring.keys).sort()).toEqual(['wrt-dev-1', 'wrt-dev-2']);
    expect(() => new AdmissionSigner(JSON.parse(env.WR_ADMISSION_KEYS!), env.WR_ADMISSION_ACTIVE_KID!)).not.toThrow();
    expect(env.MOCK_IDENTITY_KID).toBe('mid-dev-1');
    expect(JSON.parse(env.MOCK_IDENTITY_PRIVATE_JWK!).d).toBeTruthy();
  });
  it('refuses in production', () => {
    const dir = mkdtempSync(join(tmpdir(), 'keys-dev-'));
    const r = run(dir, { NODE_ENV: 'production' });
    expect(r.status).not.toBe(0);
    expect(existsSync(join(dir, '.env.local'))).toBe(false);
  });
});
