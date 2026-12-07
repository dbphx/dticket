#!/usr/bin/env node
// Production build guard of the four frontends (apps/web, apps/waiting-page, apps/admin, apps/checkin).
//
//   node tools/web/prod-build.mjs env               check each app's build env (the process env plus the .env files
//                                                   Vite loads in production mode) before a production build
//   node tools/web/prod-build.mjs verify [--require-meta] [--strip-meta] [dir ...]
//                                                   check built bundles (default: the four apps' dist/)
//
// `pnpm pages:build:prod` runs `env`, builds with NODE_ENV=production, then `verify --require-meta --strip-meta`;
// apps/web/Dockerfile runs it with BUILD_MODE=prod. `verify` checks each dir's .build-meta.json (written by the Vite
// plugin @dticket/config/vite-build-meta: what Vite really built from) when present, and scans the bundles.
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
// - NODE_ENV                    Vite takes import.meta.env.DEV from it: anything but production (or unset) turns on
//                               the checkout's sandbox hosts and drops the service workers. Also from .env files.
// Source maps are not shipped (vite's default); `verify` fails on any.
import { existsSync, readFileSync, readdirSync, rmSync, statSync } from 'node:fs';
import { createRequire } from 'node:module';
import { dirname, join, relative } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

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
export const BUILD_META_FILE = '.build-meta.json';

/** Problems of a production build env (empty = fine). */
export function checkEnv(env) {
  const errs = [];
  const val = (k) => (env[k] ?? '').trim();
  for (const k of DEV_FLAGS) if (val(k)) errs.push(`${k}=${val(k)}: a dev/test switch; unset it for a production build`);
  // VITE_USER_NODE_ENV: what Vite makes of a NODE_ENV line in an .env file
  for (const k of ['NODE_ENV', 'VITE_USER_NODE_ENV']) {
    if (val(k) && val(k) !== 'production') errs.push(`NODE_ENV=${val(k)} (${k}): Vite then builds import.meta.env.DEV=true (sandbox payment hosts, no service worker); unset it or use production`);
  }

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

/** Vite's loadEnv, from an app's own vite (the repo root has none). */
export async function loadViteEnv() {
  const req = createRequire(join(root, 'apps', 'web', 'package.json'));
  const pkg = req.resolve('vite/package.json');
  const exp = JSON.parse(readFileSync(pkg, 'utf8')).exports['.'];
  const entry = typeof exp === 'string' ? exp : (exp.import?.default ?? exp.import ?? exp.default);
  return (await import(pathToFileURL(join(dirname(pkg), entry)).href)).loadEnv;
}

/**
 * The env a production `vite build` of appDir sees: every key of its .env, .env.local, .env.production and
 * .env.production.local (Vite's loadEnv, mode production), with the process env winning as it does in Vite.
 * `loadEnv` may be the function or the promise of loadViteEnv().
 */
export function appEnv(appDir, env, loadEnv) {
  if (typeof loadEnv !== 'function') throw new TypeError('appEnv: pass Vite\'s loadEnv');
  const saved = process.env;
  process.env = { ...env }; // loadEnv reads the process env (it wins over the files, and NODE_ENV lines land there)
  try {
    const files = loadEnv('production', appDir, '');
    return { ...files, ...env, ...(process.env.VITE_USER_NODE_ENV ? { VITE_USER_NODE_ENV: process.env.VITE_USER_NODE_ENV } : {}) };
  } finally {
    process.env = saved;
  }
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
  // import.meta.env inlined as an object in a build whose NODE_ENV was not production: {DEV:!0}
  { name: 'import.meta.env.DEV is true (NODE_ENV other than production)', re: /\bDEV\s*:\s*(?:!0|true)\b/ },
];
const TEXT = /\.(m?js|html|css|json|webmanifest|txt|svg)$/i;

function files(dir) {
  return readdirSync(dir, { recursive: true, withFileTypes: true }).filter((d) => d.isFile()).map((d) => join(d.parentPath, d.name));
}

/** Problems of a dist dir's .build-meta.json (what Vite really built from). */
export function checkMeta(meta) {
  const errs = [];
  if (meta?.mode !== 'production') errs.push(`mode ${JSON.stringify(meta?.mode)}, want production`);
  if (meta?.dev !== false || meta?.prod !== true) errs.push(`import.meta.env DEV=${meta?.dev} PROD=${meta?.prod}, want DEV=false PROD=true`);
  errs.push(...checkEnv({ ...(meta?.vite ?? {}), NODE_ENV: meta?.nodeEnv ?? '' }));
  return errs;
}

/**
 * Findings of the dist dirs: [{file, marker, excerpt}] (empty = clean). A dir's .build-meta.json is checked when
 * present (`requireMeta`: it must be); `stripMeta` deletes it from a dir found clean, so it is never served.
 */
export function verifyDirs(dirs, { requireMeta = false, stripMeta = false } = {}) {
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
    const before = out.length;
    if (!all.some((f) => /\.m?js$/.test(f))) out.push({ file: dir, marker: 'no JavaScript in the dist dir (not a build?)', excerpt: '' });
    const metaFile = join(dir, BUILD_META_FILE);
    if (existsSync(metaFile)) {
      let meta = null;
      try {
        meta = JSON.parse(readFileSync(metaFile, 'utf8'));
      } catch (e) {
        out.push({ file: metaFile, marker: `${BUILD_META_FILE} unreadable (${e.message})`, excerpt: '' });
      }
      if (meta) for (const e of checkMeta(meta)) out.push({ file: metaFile, marker: `${BUILD_META_FILE}: ${e}`, excerpt: '' });
    } else if (requireMeta) {
      out.push({ file: metaFile, marker: `${BUILD_META_FILE} missing (the build did not run the @dticket/config/vite-build-meta plugin)`, excerpt: '' });
    }
    for (const f of all) {
      if (f === metaFile) continue;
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
    if (stripMeta && out.length === before) rmSync(metaFile, { force: true });
  }
  return out;
}

function show(p) {
  const r = relative(process.cwd(), p);
  return r && !r.startsWith('..') ? r : p;
}

async function main(argv) {
  const [cmd, ...rest] = argv;
  if (cmd === 'env') {
    const loadEnv = await loadViteEnv();
    const errs = [];
    for (const app of APPS) {
      for (const e of checkEnv(appEnv(join(root, 'apps', app), process.env, loadEnv))) if (!errs.includes(e)) errs.push(e);
    }
    for (const app of APPS) {
      const files = readdirSync(join(root, 'apps', app)).filter((n) => n.startsWith('.env'));
      if (files.length) console.error(`prod-build: apps/${app} has ${files.join(', ')} (Vite loads them; checked above)`);
    }
    if (errs.length) {
      console.error('prod-build: refusing a production frontend build:');
      for (const e of errs) console.error(`  - ${e}`);
      return 1;
    }
    console.log('prod-build: build env ok');
    return 0;
  }
  if (cmd === 'verify') {
    const opts = { requireMeta: rest.includes('--require-meta'), stripMeta: rest.includes('--strip-meta') };
    const args = rest.filter((a) => !a.startsWith('--'));
    const dirs = args.length ? args : APPS.map((a) => join(root, 'apps', a, 'dist'));
    const found = verifyDirs(dirs, opts);
    if (found.length) {
      console.error(`prod-build: NOT a production artifact, ${found.length} dev/test marker(s):`);
      for (const f of found) console.error(`  - ${show(f.file)}: ${f.marker}${f.excerpt ? `\n      …${f.excerpt}…` : ''}`);
      console.error('Build with `pnpm pages:build:prod` (apps/web/Dockerfile --build-arg BUILD_MODE=prod), not `pnpm pages:build`.');
      return 1;
    }
    console.log(`prod-build: ${dirs.length} dist dir(s) clean: ${dirs.map(show).join(', ')}`);
    return 0;
  }
  console.error('usage: node tools/web/prod-build.mjs env | verify [--require-meta] [--strip-meta] [dist-dir ...]');
  return 2;
}

if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) process.exitCode = await main(process.argv.slice(2));
