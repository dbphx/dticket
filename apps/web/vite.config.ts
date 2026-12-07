import { createHash } from 'node:crypto';
import { resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import type { Plugin, Rollup } from 'vite';

type OutputBundle = Rollup.OutputBundle;
type OutputChunk = Rollup.OutputChunk;
import { defineConfig } from 'vitest/config';
import { buildMeta } from '@dticket/config/vite-build-meta';

const root = fileURLToPath(new URL('.', import.meta.url));
const SW_ENTRY = 'tickets-sw';
const SW_FILE = 'tickets-sw.js';
const SW_MANIFEST = '__DT_TICKETS_SW__';

/**
 * The /tickets service worker (src/tickets-sw.ts) is built as its own entry at the dist root (/tickets-sw.js,
 * a fixed name: browsers look it up by URL). Once the bundle is written out, its placeholder becomes the
 * precache list (the page shell /tickets plus every file tickets.html loads) and a version hashed from those
 * files and the html, so each deploy that changes the page is a new worker with a new cache.
 */
export function ticketsServiceWorker(): Plugin {
  return {
    name: 'dticket-tickets-sw',
    enforce: 'post',
    generateBundle(_o, bundle: OutputBundle) {
      const sw = bundle[SW_FILE];
      if (!sw || sw.type !== 'chunk') return;
      const html = bundle['tickets.html'];
      const page = Object.values(bundle).find((c): c is OutputChunk => c.type === 'chunk' && !!c.facadeModuleId?.endsWith('/tickets.html'));
      if (!html || html.type !== 'asset' || !page) this.error('tickets.html or its entry chunk is missing from the bundle');
      const files = new Set<string>();
      const seen = new Set<string>();
      const walk = (name: string) => {
        if (seen.has(name)) return;
        seen.add(name);
        const c = bundle[name];
        if (!c) return;
        files.add(name);
        if (c.type !== 'chunk') return;
        for (const i of c.imports) walk(i);
        const meta = (c as OutputChunk & { viteMetadata?: { importedCss: Set<string>; importedAssets: Set<string> } }).viteMetadata;
        for (const f of meta?.importedCss ?? []) files.add(f);
        for (const f of meta?.importedAssets ?? []) files.add(f);
      };
      walk(page.fileName);
      const list = [...files].sort().map((f) => `/${f}`);
      const h = createHash('sha256').update(String(html.source));
      for (const f of [...files].sort()) {
        const c = bundle[f]!;
        h.update(f).update(c.type === 'chunk' ? c.code : typeof c.source === 'string' ? c.source : Buffer.from(c.source));
      }
      const manifest = JSON.stringify({ version: h.digest('hex').slice(0, 16), files: ['/tickets', ...list] });
      if (!sw.code.includes(SW_MANIFEST)) this.error(`${SW_FILE}: the ${SW_MANIFEST} placeholder is gone`);
      sw.code = sw.code.split(SW_MANIFEST).join(`(${manifest})`);
    },
  };
}

// Buyer web (spec 04 §1, Plan 2 Task 6): a multi-page vanilla-TS app served by nginx on the same origin as
// /waiting. nginx maps /login, /signup, /account, /events, /events/{slug}, /checkout/{slug}, /payment-result,
// /tickets to these html files. Assets go to /_web/ so they never collide with the waiting page's /assets/;
// the /tickets service worker is /tickets-sw.js.
export default defineConfig({
  base: '/',
  plugins: [ticketsServiceWorker(), buildMeta()],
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
        tickets: resolve(root, 'tickets.html'),
        [SW_ENTRY]: resolve(root, 'src/tickets-sw.ts'),
      },
      output: {
        entryFileNames: (c) => (c.name === SW_ENTRY ? SW_FILE : '_web/[name]-[hash].js'),
      },
    },
  },
  test: {
    environment: 'jsdom',
    include: ['test/**/*.test.ts'],
  },
});
