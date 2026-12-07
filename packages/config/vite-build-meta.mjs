// Vite plugin shared by the four frontends: after a build, writes <outDir>/.build-meta.json with what Vite actually
// built from (mode, NODE_ENV, import.meta.env.DEV / PROD, and every VITE_* value after .env files and the process
// env). tools/web/prod-build.mjs verify checks it next to its scan of the bundles, then `--strip-meta` removes it so a
// production image never serves it. A dev build keeps it (the compose image serves it at /.build-meta.json, harmless).
import { writeFileSync } from 'node:fs';
import { join, resolve } from 'node:path';

export const BUILD_META_FILE = '.build-meta.json';

/** @returns {import('vite').Plugin} */
export function buildMeta() {
  let config;
  return {
    name: 'dticket-build-meta',
    apply: 'build',
    configResolved(c) {
      config = c;
    },
    closeBundle() {
      const env = config.env ?? {};
      const vite = Object.fromEntries(Object.entries(env).filter(([k]) => k.startsWith('VITE_')).sort());
      // a define-only flag (checkin's VITE_CHECKIN_TEST_HOOK is read from process.env by its vite config)
      for (const [k, v] of Object.entries(process.env)) if (k.startsWith('VITE_') && !(k in vite)) vite[k] = v;
      const meta = { mode: config.mode, nodeEnv: process.env.NODE_ENV ?? null, dev: env.DEV === true, prod: env.PROD === true, vite };
      writeFileSync(join(resolve(config.root, config.build.outDir), BUILD_META_FILE), `${JSON.stringify(meta, null, 2)}\n`);
    },
  };
}
