// tools/web/prod-build.mjs: the production build env check and the dist marker scan.
//
//   node --test tools/web/prod-build.test.mjs
//
// The real bundles are checked by `pnpm pages:build:prod` itself (and the dev build `pnpm pages:build` must fail
// `node tools/web/prod-build.mjs verify`); these cases pin the rules on small fixtures shaped like vite's output.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { checkEnv, verifyDirs, TURNSTILE_TEST_SITE_KEYS } from './prod-build.mjs';

const ok = { VITE_PAYMENT_METHODS: 'VNPAY,MOMO', VITE_TURNSTILE_SITE_KEY: '0x4AAAAAAAFakeProdKey' };

test('env: a production env passes', () => {
  assert.deepEqual(checkEnv(ok), []);
  assert.deepEqual(checkEnv({ ...ok, VITE_PAYMENT_METHODS: ' vnpay ', VITE_PAYMENT_HOSTS: 'pay.vnpay.vn', VITE_PUBLIC_WEB_URL: 'https://dticket.vn' }), []);
});

test('env: dev switches, MOCK, missing or test Turnstile key fail', () => {
  const fails = (env, re) => assert.ok(checkEnv(env).some((e) => re.test(e)), `${JSON.stringify(env)} → ${checkEnv(env)}`);
  fails({ ...ok, VITE_DEV_TOKEN_FRAGMENT: '1' }, /VITE_DEV_TOKEN_FRAGMENT/);
  fails({ ...ok, VITE_CHECKIN_TEST_HOOK: '1' }, /VITE_CHECKIN_TEST_HOOK/);
  fails({ ...ok, VITE_PAYMENT_SANDBOX: '1' }, /VITE_PAYMENT_SANDBOX/);
  fails({ ...ok, VITE_PAYMENT_METHODS: '' }, /VITE_PAYMENT_METHODS is required/);
  fails({ ...ok, VITE_PAYMENT_METHODS: 'VNPAY,mock' }, /MOCK/);
  fails({ ...ok, VITE_PAYMENT_METHODS: 'VNPAY,ZALOPAY' }, /unknown "ZALOPAY"/);
  fails({ ...ok, VITE_TURNSTILE_SITE_KEY: ' ' }, /VITE_TURNSTILE_SITE_KEY is required/);
  for (const k of TURNSTILE_TEST_SITE_KEYS) fails({ ...ok, VITE_TURNSTILE_SITE_KEY: k }, /test keys/);
  fails({ ...ok, VITE_PAYMENT_HOSTS: 'pay.vnpay.vn,sandbox.vnpaytest.vn' }, /sandbox host/);
  fails({ ...ok, VITE_PUBLIC_WEB_URL: 'http://localhost:8080' }, /VITE_PUBLIC_WEB_URL/);
});

function dist(files) {
  const d = mkdtempSync(join(tmpdir(), 'prod-build-'));
  for (const [name, text] of Object.entries(files)) {
    mkdirSync(join(d, name, '..'), { recursive: true });
    writeFileSync(join(d, name), text);
  }
  return d;
}

// What vite emits for the known-methods list and the providers list in every build (never a finding).
const clean = 'const _n=["VNPAY","MOMO","MOCK"],P=["","VNPAY","FREE","MOCK"],Lt=Pn("VNPAY,MOMO"),Mn={},k="0x4AAAAAAAFakeProdKey".trim()||null;';

test('verify: a production-shaped dist is clean', (t) => {
  const d = dist({ 'index.html': '<script src="/assets/a.js"></script>', 'assets/a.js': clean });
  t.after(() => rmSync(d, { recursive: true, force: true }));
  assert.deepEqual(verifyDirs([d]), []);
});

test('verify: each dev marker is found', (t) => {
  const cases = {
    __dtScan: 'window.__dtScan=s=>Nt.handleText(s);',
    VITE_DEV_TOKEN_FRAGMENT: 'console.info("dticket dev build: VITE_DEV_TOKEN_FRAGMENT=1, the #token= hand-off is on")',
    VITE_PAYMENT_SANDBOX: 'const Mn={VITE_PAYMENT_SANDBOX:"1"};',
    'MOCK payment': 'Lt=Rn("MOCK")',
    'MOCK in a list': 'Lt=Rn("VNPAY,MOCK")',
    'Turnstile test': 'Pn="1x00000000000000000000AA".trim()',
    localhost: 'fetch("http://localhost:8080/v1/events")',
    'source map': 'x();\n//# sourceMappingURL=a.js.map',
  };
  for (const [label, js] of Object.entries(cases)) {
    const d = dist({ 'assets/a.js': clean + js });
    t.after(() => rmSync(d, { recursive: true, force: true }));
    assert.equal(verifyDirs([d]).length, 1, `${label}: ${JSON.stringify(verifyDirs([d]))}`);
  }
  const m = dist({ 'assets/a.js': clean, 'assets/a.js.map': '{}' });
  t.after(() => rmSync(m, { recursive: true, force: true }));
  assert.match(verifyDirs([m])[0].marker, /source map/);
});

test('verify: a missing or empty dist dir fails', (t) => {
  const d = dist({ 'index.html': '<p>' });
  t.after(() => rmSync(d, { recursive: true, force: true }));
  assert.match(verifyDirs([d])[0].marker, /no JavaScript/);
  assert.match(verifyDirs([join(d, 'nope')])[0].marker, /missing/);
});
