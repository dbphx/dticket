import { defineConfig } from 'vitest/config';
import { buildMeta } from '@dticket/config/vite-build-meta';

// Backoffice (spec 04 §5, event management only for now): a single-page vanilla-TS app served by nginx under
// /backoffice/ on the site origin (so it calls the api's /v1/admin/* same-origin). Not /admin: the queue's
// admin API path must stay unknown to the public edge (SEC-17).
export default defineConfig({
  base: '/backoffice/',
  plugins: [buildMeta()],
  build: { outDir: 'dist', emptyOutDir: true, assetsDir: 'assets' },
  test: { environment: 'jsdom', include: ['test/**/*.test.ts'] },
});
