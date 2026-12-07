import { resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { defineConfig } from 'vitest/config';
import { buildMeta } from '@dticket/config/vite-build-meta';

const root = fileURLToPath(new URL('.', import.meta.url));

// Static waiting page (spec 06, 04 "/waiting"): one entry, served by nginx from dist/ (base "/").
export default defineConfig({
  base: '/',
  plugins: [buildMeta()],
  build: {
    outDir: 'dist',
    emptyOutDir: true,
    rollupOptions: {
      input: {
        index: resolve(root, 'index.html'),
      },
    },
  },
  test: {
    environment: 'jsdom',
    include: ['test/**/*.test.ts'],
  },
});
