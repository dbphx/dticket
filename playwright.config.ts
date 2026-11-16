import { defineConfig, devices } from '@playwright/test';

// E2E against the whole local stack (Task 12). `pnpm e2e` assumes `pnpm dev` is already running; the
// global setup only checks that it is reachable.
export default defineConfig({
  testDir: 'apps/waiting-page/e2e',
  testMatch: '**/*.spec.ts',
  globalSetup: './apps/waiting-page/e2e/global-setup.ts',
  fullyParallel: false,
  workers: 1, // one shared queue: tests must not overlap
  retries: 0,
  timeout: 120_000,
  expect: { timeout: 15_000 },
  reporter: [['list']],
  use: {
    baseURL: 'http://localhost:8080',
    locale: 'vi-VN', // the page picks its strings from navigator.language
    trace: 'retain-on-failure',
  },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'], locale: 'vi-VN' } }],
});
