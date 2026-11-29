import { resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vitest/config';

const root = fileURLToPath(new URL('.', import.meta.url));

// Buyer web (spec 04 §1, Plan 2 Task 6): a multi-page vanilla-TS app served by nginx on the same origin as
// /waiting. nginx maps /login, /signup, /account, /events, /events/{slug}, /checkout/{slug}, /payment-result to these html files. Assets go to
// /_web/ so they never collide with the waiting page's /assets/.
export default defineConfig({
  base: '/',
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    assetsDir: '_web',
    rollupOptions: {
      input: {
        login: resolve(root, 'login.html'),
        account: resolve(root, 'account.html'),
        events: resolve(root, 'events.html'),
        event: resolve(root, 'event.html'),
        checkout: resolve(root, 'checkout.html'),
        'payment-result': resolve(root, 'payment-result.html'),
      },
    },
  },
  test: {
    environment: 'jsdom',
    include: ['test/**/*.test.ts'],
  },
});
