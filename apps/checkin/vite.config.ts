import { createHash } from 'node:crypto';
import { resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import type { Plugin, Rollup } from 'vite';
import { defineConfig } from 'vitest/config';
import { buildMeta } from '@dticket/config/vite-build-meta';

const root = fileURLToPath(new URL('.', import.meta.url));
const SW_ENTRY = 'sw';
const SW_FILE = 'sw.js';
const SW_MANIFEST = '__DT_CHECKIN_SW__';
const BASE = '/checkin/';
// files of public/ (copied after the bundle is generated, so the worker's list names them by hand)
const PUBLIC_FILES = ['manifest.webmanifest', 'icon.svg', 'icon-192.png', 'icon-512.png', 'apple-touch-icon.png'];

/**
 * The service worker (src/sw.ts) is built as its own entry at the dist root (/checkin/sw.js, a fixed name: the
 * browser looks it up by URL). Once the bundle is generated its placeholder becomes the precache list (the shell
 * /checkin/ plus every built file) and a version hashed from them, so each deploy that changes anything is a new
 * worker with a new cache.
 */
export function checkinServiceWorker(): Plugin {
  return {
    name: 'dticket-checkin-sw',
    enforce: 'post',
    generateBundle(_o, bundle: Rollup.OutputBundle) {
      const sw = bundle[SW_FILE];
      if (!sw || sw.type !== 'chunk') return;
      const names = Object.keys(bundle).filter((n) => n !== SW_FILE).sort();
      const h = createHash('sha256');
      for (const n of names) {
        const c = bundle[n]!;
        h.update(n).update(c.type === 'chunk' ? c.code : typeof c.source === 'string' ? c.source : Buffer.from(c.source));
      }
      const files = [BASE, ...names.filter((n) => n !== 'index.html').map((n) => BASE + n), ...PUBLIC_FILES.map((n) => BASE + n)];
      const manifest = JSON.stringify({ version: h.digest('hex').slice(0, 16), files });
      if (!sw.code.includes(SW_MANIFEST)) this.error(`${SW_FILE}: the ${SW_MANIFEST} placeholder is gone`);
      sw.code = sw.code.split(SW_MANIFEST).join(`(${manifest})`);
    },
  };
}

// Check-in PWA (spec 03 §4): a single-page vanilla-TS app served by nginx under /checkin/ on the buyer edge
// (same origin as /v1/checkin/*). The e2e image sets VITE_CHECKIN_TEST_HOOK=1 (pnpm pages:build) to get the
// window.__dtScan test hook; a production build has neither the flag nor the hook (test/bundle.test.ts).
export default defineConfig({
  base: BASE,
  plugins: [checkinServiceWorker(), buildMeta()],
  define: { __DT_TEST_HOOK__: JSON.stringify(process.env.VITE_CHECKIN_TEST_HOOK === '1') },
  server: { proxy: { '/v1': 'http://localhost:8080' } },
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    assetsDir: 'assets',
    rollupOptions: {
      input: { index: resolve(root, 'index.html'), [SW_ENTRY]: resolve(root, 'src/sw.ts') },
      output: { entryFileNames: (c) => (c.name === SW_ENTRY ? SW_FILE : 'assets/[name]-[hash].js') },
    },
  },
  test: { environment: 'node', include: ['test/**/*.test.ts'] },
});
