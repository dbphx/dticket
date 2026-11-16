// Bench build (Task 13): bundles each Node service into <pkg>/dist/main.mjs so the load test runs
// `node dist/main.mjs` instead of tsx. The workspace packages (@dticket/*) point at TypeScript sources and
// emit nothing, so they are bundled in; every npm dependency stays external and resolves from the
// package's own node_modules at runtime.
//
// `new URL('<rel>', import.meta.url)` (Lua scripts, tools/dev/events.json, db migrations) is rewritten to
// the source file's URL, so those paths resolve exactly as they do under tsx.
//
// esbuild comes from tsx (a root devDependency); tsx uses the same esbuild transform, so decorators behave
// identically (no emitDecoratorMetadata in either; the Nest code injects with explicit @Inject tokens).
import { createRequire } from 'node:module';
import { dirname, resolve } from 'node:path';
import { readFile } from 'node:fs/promises';
import { fileURLToPath, pathToFileURL } from 'node:url';

const root = resolve(dirname(fileURLToPath(import.meta.url)), '../../..');
const req = createRequire(createRequire(resolve(root, 'package.json')).resolve('tsx/package.json'));
const esbuild = await import(pathToFileURL(req.resolve('esbuild')).href);

const targets = [
  { name: 'queue', entry: 'apps/queue/src/main.ts', out: 'apps/queue/dist/main.mjs' },
  { name: 'api-stub', entry: 'apps/api-stub/src/main.ts', out: 'apps/api-stub/dist/main.mjs' },
  { name: 'mock-identity', entry: 'tools/mock-identity/src/main.ts', out: 'tools/mock-identity/dist/main.mjs' },
];

const workspaceInline = {
  name: 'workspace-inline',
  setup(b) {
    // bare npm specifiers stay external; @dticket/* and relative imports are bundled
    b.onResolve({ filter: /^[^./]/ }, (a) => {
      if (a.path.startsWith('@dticket/') || a.path.startsWith('node:')) return undefined;
      return { path: a.path, external: true };
    });
    b.onLoad({ filter: /\.ts$/ }, async (a) => {
      const src = await readFile(a.path, 'utf8');
      const here = JSON.stringify(pathToFileURL(a.path).href);
      return { contents: src.replace(/,\s*import\.meta\.url\s*\)/g, `, ${here})`), loader: 'ts' };
    });
  },
};

for (const t of targets) {
  const started = Date.now();
  await esbuild.build({
    absWorkingDir: root,
    entryPoints: [t.entry],
    outfile: t.out,
    bundle: true,
    platform: 'node',
    format: 'esm',
    target: 'node24',
    sourcemap: true,
    logLevel: 'warning',
    plugins: [workspaceInline],
  });
  console.log(`built ${t.out} (${t.name}) in ${Date.now() - started} ms`);
}
