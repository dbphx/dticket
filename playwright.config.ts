import { defineConfig, devices } from '@playwright/test';

// The stack's published origins: the dticket-full defaults, or another stack's (a throwaway project on shifted host
// ports: E2E_BASE_URL, E2E_ADMIN_URL, E2E_QUEUE_URL, E2E_IDENTITY_URL, E2E_CDN_URL, E2E_S3_URL, with
// E2E_COMPOSE_PROJECT / E2E_COMPOSE_FILES naming it for the docker side; apps/waiting-page/e2e/helpers.ts)
const EDGE = process.env.E2E_BASE_URL ?? 'http://localhost:8080';
const ADMIN = process.env.E2E_ADMIN_URL ?? 'http://localhost:8081';

// E2E against the whole local stack (Task 12; web buy flow: Plan 2 Task 6). `pnpm e2e` assumes `pnpm dev`
// is already running (it seeds the catalog); the global setup only checks that it is reachable.
export default defineConfig({
  testMatch: '**/*.spec.ts',
  globalSetup: './apps/waiting-page/e2e/global-setup.ts',
  fullyParallel: false,
  workers: 1, // one shared queue: tests must not overlap
  retries: 0,
  timeout: 120_000,
  expect: { timeout: 15_000 },
  reporter: [['list']],
  use: {
    baseURL: EDGE,
    locale: 'vi-VN', // the page picks its strings from navigator.language
    trace: 'retain-on-failure',
  },
  // one shared stack: the projects run one after the other (workers: 1)
  projects: [
    { name: 'waiting', testDir: 'apps/waiting-page/e2e', use: { ...devices['Desktop Chrome'], locale: 'vi-VN' } },
    { name: 'web', testDir: 'apps/web/e2e', use: { ...devices['Desktop Chrome'], locale: 'vi-VN' } },
    // backoffice: its own listener (:8081, loopback), never the buyer edge
    { name: 'admin', testDir: 'apps/admin/e2e', use: { ...devices['Desktop Chrome'], locale: 'vi-VN', baseURL: ADMIN } },
    // Check-in PWA (e2e/checkin/checkin.spec.ts, GO-API-103): enroll from the backoffice code, bootstrap, scan with
    // window.__dtScan (only in the e2e image: `pnpm pages:build` sets VITE_CHECKIN_TEST_HOOK=1), offline queue,
    // sync, a voided ticket, a second device. Needs `pnpm full:up` (rebuilt: the web image bakes the PWA in).
    {
      name: 'checkin', testDir: 'e2e/checkin', timeout: 5 * 60_000,
      use: {
        ...devices['Desktop Chrome'], locale: 'vi-VN', permissions: ['camera'],
        launchOptions: { args: ['--use-fake-device-for-media-stream', '--use-fake-ui-for-media-stream'] },
      },
    },
    // Web checkout e2e (GO-API-31, e2e/checkout.spec.ts): GA + mock payment, seats, cancel, hold expiry. Needs
    // `pnpm full:up` (MOCK gateway, backoffice :8081, psql through docker compose). Opt-in only
    // (`pnpm e2e:checkout` sets E2E_CHECKOUT=1), never part of `pnpm e2e`. Also "Vé của tôi"
    // (e2e/web/my-tickets.spec.ts, GO-API-99: same stack; `pnpm e2e:checkout -g "my tickets"`).
    ...(process.env.E2E_CHECKOUT === '1'
      ? [{ name: 'checkout', testDir: 'e2e', testMatch: ['checkout.spec.ts', '**/web/my-tickets.spec.ts'], timeout: 5 * 60_000, use: { ...devices['Desktop Chrome'], locale: 'vi-VN' } }]
      : []),
    // Chaos suite (e2e/chaos/README.md): kills, pauses and floods the `pnpm full:up` stack. Opt-in only
    // (`pnpm e2e:chaos` sets E2E_CHAOS=1), never part of `pnpm e2e`.
    ...(process.env.E2E_CHAOS === '1'
      ? [{ name: 'chaos', testDir: 'e2e/chaos', timeout: 20 * 60_000, use: { ...devices['Desktop Chrome'], locale: 'vi-VN' } }]
      : []),
    // Scale suite (e2e/scale/README.md): oversell, duplicate IPN / create and a killed replica on three commerce
    // replicas. Opt-in only (`pnpm e2e:scale` sets E2E_SCALE=1) against `pnpm full:up:scale`; never part of `pnpm e2e`.
    ...(process.env.E2E_SCALE === '1'
      ? [{ name: 'scale', testDir: 'e2e/scale', timeout: 16 * 60_000, use: { ...devices['Desktop Chrome'], locale: 'vi-VN' } }]
      : []),
    // Security / abuse suite (e2e/security/README.md): forged tokens, farms, OTP brute force, CSRF, hardening.
    // Opt-in only (`pnpm e2e:security` sets E2E_SECURITY=1) against `pnpm full:up`; never part of `pnpm e2e`.
    ...(process.env.E2E_SECURITY === '1'
      ? [{ name: 'security', testDir: 'e2e/security', timeout: 5 * 60_000, use: { ...devices['Desktop Chrome'], locale: 'vi-VN' } }]
      : []),
  ],
});
