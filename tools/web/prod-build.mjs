#!/usr/bin/env node
// Production build guard of the four frontends (apps/web, apps/waiting-page, apps/admin, apps/checkin).
//
//   node tools/web/prod-build.mjs env               check the VITE_* build env before a production build
//   node tools/web/prod-build.mjs verify [dir ...]  check built bundles (default: the four apps' dist/)
//
// `pnpm pages:build:prod` runs `env`, builds, then `verify`; apps/web/Dockerfile runs it with BUILD_MODE=prod.
// `pnpm pages:build` (compose, e2e) is the dev build: it turns on every switch listed below, so `verify` fails on it.
//
// Dev / test switches of the frontends (all read at build time, baked into the bundles):
// - VITE_DEV_TOKEN_FRAGMENT=1   waiting page takes an access token from `#token=` (a crafted link signs the victim
//                               into someone else's account). Marker: the console notice naming the flag.
// - VITE_CHECKIN_TEST_HOOK=1    check-in PWA's window.__dtScan e2e hook (feeds text straight into the scanner).
// - VITE_PAYMENT_SANDBOX=1      web checkout also redirects to the gateways' sandbox pay pages.
// - VITE_PAYMENT_METHODS        MOCK = the dev mock gateway; production lists real gateways only (VNPAY, MOMO).
// - VITE_TURNSTILE_SITE_KEY     empty = no widget (the dev token `pass`); Cloudflare's test keys always pass.
// - VITE_PAYMENT_HOSTS, VITE_PUBLIC_WEB_URL, VITE_LOGIN_URL: optional; never a sandbox host or localhost.
// Source maps are not shipped (vite's default); `verify` fails on any.
import { readFileSync, readdirSync, statSync } from 'node:fs';
import { dirname, join, relative } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = join(dirname(fileURLToPath(import.meta.url)), '..', '..');
export const APPS = ['web', 'waiting-page', 'admin', 'checkin'];

export const PROD_PAYMENT_METHODS = ['VNPAY', 'MOMO'];
export const SANDBOX_HOSTS = ['sandbox.vnpayment.vn', 'sandbox.vnpaytest.vn', 'test-payment.momo.vn'];
// Cloudflare's published Turnstile test site keys (docs/system/testing.md; 1x… pass, 2x… fail, 3x… interactive).
export const TURNSTILE_TEST_SITE_KEYS = [
  '1x00000000000000000000AA',
  '1x00000000000000000000BB',
  '2x00000000000000000000AB',
  '2x00000000000000000000BB',
  '3x00000000000000000000FF',
];
const TEST_KEY_RE = /[123]x0{20}[0-9A-Fa-f]{2}/;
const LOCAL_RE = /\blocalhost\b|\b127\.0\.0\.1\b|\[::1\]|\b0\.0\.0\.0\b/i;
const DEV_FLAGS = ['VITE_DEV_TOKEN_FRAGMENT', 'VITE_CHECKIN_TEST_HOOK', 'VITE_PAYMENT_SANDBOX'];

/** Problems of a production build env (empty = fine). */
export function checkEnv(env) {
  const errs = [];
  const val = (k) => (env[k] ?? '').trim();
  for (const k of DEV_FLAGS) if (val(k)) errs.push(`${k}=${val(k)}: a dev/test switch; unset it for a production build`);

  const methods = val('VITE_PAYMENT_METHODS');
  if (!methods) errs.push(`VITE_PAYMENT_METHODS is required (e.g. VNPAY,MOMO); empty would fall back to the app default silently`);
  else {
    const list = methods.split(',').map((m) => m.trim().toUpperCase());
    if (list.includes('MOCK')) errs.push(`VITE_PAYMENT_METHODS=${methods}: MOCK is the dev mock gateway, never offered in production`);
    const bad = list.filter((m) => m !== 'MOCK' && !PROD_PAYMENT_METHODS.includes(m));
    if (bad.length) errs.push(`VITE_PAYMENT_METHODS=${methods}: unknown ${bad.map((m) => JSON.stringify(m)).join(', ')} (allowed: ${PROD_PAYMENT_METHODS.join(', ')}); the app drops them silently`);
  }

  const key = val('VITE_TURNSTILE_SITE_KEY');
  if (!key) errs.push('VITE_TURNSTILE_SITE_KEY is required: without it the checkout sends no token and the waiting page sends the dev token (every join 403 with TURNSTILE_MODE=real)');
  else if (TURNSTILE_TEST_SITE_KEYS.includes(key) || TEST_KEY_RE.test(key)) errs.push(`VITE_TURNSTILE_SITE_KEY=${key}: one of Cloudflare's test keys; use the site's real key`);
  else if (!/^[A-Za-z0-9_-]+$/.test(key)) errs.push(`VITE_TURNSTILE_SITE_KEY=${key}: not a site key (letters, digits, - and _ only)`);

  const hosts = val('VITE_PAYMENT_HOSTS');
  if (hosts) {
    const list = hosts.split(',').map((h) => h.trim().toLowerCase());
    const sb = list.filter((h) => SANDBOX_HOSTS.includes(h));
    if (sb.length) errs.push(`VITE_PAYMENT_HOSTS=${hosts}: sandbox host ${sb.join(', ')}`);
    if (LOCAL_RE.test(hosts)) errs.push(`VITE_PAYMENT_HOSTS=${hosts}: a local host`);
  }
  const pub = val('VITE_PUBLIC_WEB_URL');
  if (pub && (LOCAL_RE.test(pub) || !pub.startsWith('https://'))) errs.push(`VITE_PUBLIC_WEB_URL=${pub}: must be the public https origin`);
  const login = val('VITE_LOGIN_URL');
  if (login && (LOCAL_RE.test(login) || /^http:/i.test(login))) errs.push(`VITE_LOGIN_URL=${login}: a local or http URL`);
  return errs;
}

// What a dev / test build leaves in the bundles. Each `re` is matched against every text file of a dist dir.
export const MARKERS = [
  { name: 'check-in e2e hook window.__dtScan (VITE_CHECKIN_TEST_HOOK=1 or a non-production mode)', re: /__dtScan/ },
  { name: 'dev #token= hand-off (VITE_DEV_TOKEN_FRAGMENT=1)', re: /VITE_DEV_TOKEN_FRAGMENT/ },
  // import.meta.env inlined as an object: {VITE_PAYMENT_SANDBOX:"1"}
  { name: 'gateway sandbox pay pages allowed (VITE_PAYMENT_SANDBOX=1)', re: /VITE_PAYMENT_SANDBOX["']?\s*:\s*["']\s*1\s*["']/ },
  // The inlined VITE_PAYMENT_METHODS literal: parseMethods("MOCK") or a comma list holding MOCK. The bare "MOCK" array
  // elements (the known-methods and providers lists, `,"MOCK"]`) are always there and are not matched.
  { name: 'MOCK payment method offered (VITE_PAYMENT_METHODS)', re: /\(\s*["'`]\s*mock\s*["'`]\s*\)|["'`](?:[a-z]+\s*,\s*)+mock\b[^"'`\n]*["'`]|["'`]\s*mock\s*,[a-z ,]*["'`]/i },
  { name: "Cloudflare Turnstile test site key", re: TEST_KEY_RE },
  { name: 'localhost / loopback URL', re: LOCAL_RE },
  { name: 'source map reference', re: /[#@]\s*sourceMappingURL=/ },
];
const TEXT = /\.(m?js|html|css|json|webmanifest|txt|svg)$/i;

function files(dir) {
  return readdirSync(dir, { recursive: true, withFileTypes: true }).filter((d) => d.isFile()).map((d) => join(d.parentPath, d.name));
}

/** Findings of the dist dirs: [{file, marker, excerpt}] (empty = clean). */
export function verifyDirs(dirs) {
  const out = [];
  for (const dir of dirs) {
    let all;
    try {
      if (!statSync(dir).isDirectory()) throw new Error('not a directory');
      all = files(dir);
    } catch (e) {
      out.push({ file: dir, marker: `dist dir missing (${e.code ?? e.message})`, excerpt: '' });
      continue;
    }
    if (!all.some((f) => /\.m?js$/.test(f))) out.push({ file: dir, marker: 'no JavaScript in the dist dir (not a build?)', excerpt: '' });
    for (const f of all) {
      if (f.endsWith('.map')) {
        out.push({ file: f, marker: 'source map file', excerpt: '' });
        continue;
      }
      if (!TEXT.test(f)) continue;
      const text = readFileSync(f, 'utf8');
      for (const m of MARKERS) {
        const hit = m.re.exec(text);
        if (!hit) continue;
        const at = hit.index;
        out.push({ file: f, marker: m.name, excerpt: text.slice(Math.max(0, at - 40), at + hit[0].length + 40).replace(/\s+/g, ' ') });
      }
    }
  }
  return out;
}

function show(p) {
  const r = relative(process.cwd(), p);
  return r && !r.startsWith('..') ? r : p;
}

function main(argv) {
  const [cmd, ...rest] = argv;
  if (cmd === 'env') {
    const errs = checkEnv(process.env);
    if (errs.length) {
      console.error('prod-build: refusing a production frontend build:');
      for (const e of errs) console.error(`  - ${e}`);
      return 1;
    }
    console.log('prod-build: build env ok');
    return 0;
  }
  if (cmd === 'verify') {
    const dirs = rest.length ? rest : APPS.map((a) => join(root, 'apps', a, 'dist'));
    const found = verifyDirs(dirs);
    if (found.length) {
      console.error(`prod-build: NOT a production artifact, ${found.length} dev/test marker(s):`);
      for (const f of found) console.error(`  - ${show(f.file)}: ${f.marker}${f.excerpt ? `\n      …${f.excerpt}…` : ''}`);
      console.error('Build with `pnpm pages:build:prod` (apps/web/Dockerfile --build-arg BUILD_MODE=prod), not `pnpm pages:build`.');
      return 1;
    }
    console.log(`prod-build: ${dirs.length} dist dir(s) clean: ${dirs.map(show).join(', ')}`);
    return 0;
  }
  console.error('usage: node tools/web/prod-build.mjs env | verify [dist-dir ...]');
  return 2;
}

if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) process.exitCode = main(process.argv.slice(2));
