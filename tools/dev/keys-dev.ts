import { randomBytes } from 'node:crypto';
import { chmodSync, existsSync, readFileSync, writeFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { exportJWK, generateKeyPair } from 'jose';

if (process.env.NODE_ENV === 'production' || process.env.APP_ENV === 'production') {
  console.error('keys:dev refuses to run with NODE_ENV=production or APP_ENV=production');
  process.exit(1);
}

const ed25519 = async () => exportJWK((await generateKeyPair('EdDSA', { crv: 'Ed25519', extractable: true })).privateKey);

const generated: Record<string, string> = {
  WR_TICKET_KEYS: JSON.stringify({ 'wrt-dev-1': randomBytes(32).toString('base64'), 'wrt-dev-2': randomBytes(32).toString('base64') }),
  WR_TICKET_ACTIVE_KID: 'wrt-dev-1',
  WR_ADMISSION_KEYS: JSON.stringify([{ kid: 'wra-dev-1', privateJwk: await ed25519() }]),
  WR_ADMISSION_ACTIVE_KID: 'wra-dev-1',
  // identity service (backend/cmd/identity :4021; :4020 is the nginx facade): it issues buyer access tokens; the api and queue verify
  // them through its JWKS. APP_ENV=development enables the dev conveniences below (refused elsewhere).
  IDENTITY_PRIVATE_JWK: JSON.stringify(await ed25519()),
  IDENTITY_KID: 'idk-dev-1',
  OTP_PEPPER: randomBytes(32).toString('base64url'),
  APP_ENV: 'development',
  IDENTITY_DEV: '1', // /dev/token, /dev/otp/last, /dev/login
  COOKIE_INSECURE: '1', // dt_rt without Secure over plain http
  TRUST_PROXY_HOPS: '1', // nginx :8080 proxies /v1/ to the api (and /wr/ to the queue, whose default is 1 too)
  IDENTITY_JWKS_URL: 'http://localhost:4021/v1/auth/.well-known/jwks.json',
  IDENTITY_ISSUER: 'dticket-identity',
  IDENTITY_AUDIENCE: 'web',
  // ticket QR signing (backend/internal/tickets/qr, spec 03 §3.2): kid is an integer (uint16 in the QR)
  TICKET_SIGNING_KEYS: JSON.stringify([{ kid: 1, privateJwk: await ed25519() }]),
  TICKET_SIGNING_ACTIVE_KID: '1',
};

const force = process.argv.includes('--force');
const path = resolve(process.cwd(), '.env.local');
const existing = existsSync(path) ? readFileSync(path, 'utf8').split('\n') : [];
if (existing.at(-1) === '') existing.pop();
const keyOf = (l: string) => /^\s*(?:export\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*=/.exec(l)?.[1];
const present = new Set(existing.map(keyOf).filter((k): k is string => !!k));
const toWrite = Object.entries(generated).filter(([k]) => force || !present.has(k));
const kept = existing.filter((l) => { const k = keyOf(l); return !(k && toWrite.some(([w]) => w === k)); });
const out = [...kept, ...toWrite.map(([k, v]) => `${k}='${v}'`)];
writeFileSync(path, out.join('\n') + '\n', { mode: 0o600 });
chmodSync(path, 0o600);
const skipped = Object.keys(generated).filter((k) => !toWrite.some(([w]) => w === k));
console.log(`wrote ${toWrite.map(([k]) => k).join(', ') || '(nothing)'} to ${path}`); // names only, never values
if (skipped.length) console.log(`kept existing (use --force to rotate): ${skipped.join(', ')}`);
