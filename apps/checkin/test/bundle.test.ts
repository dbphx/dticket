// The production bundle must not carry the e2e hook window.__dtScan (it feeds text straight into the scanner);
// the e2e image is built with VITE_CHECKIN_TEST_HOOK=1 (`pnpm pages:build`) and does. Also: the service worker
// has its precache list and version baked in.
import { mkdtempSync, readFileSync, readdirSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { afterAll, describe, expect, it } from 'vitest';
import { build } from 'vite';

const root = fileURLToPath(new URL('..', import.meta.url));
const dirs: string[] = [];

async function buildTo(hook: boolean): Promise<string> {
  const out = mkdtempSync(join(tmpdir(), 'checkin-bundle-'));
  dirs.push(out);
  const prev = process.env.VITE_CHECKIN_TEST_HOOK;
  if (hook) process.env.VITE_CHECKIN_TEST_HOOK = '1';
  else delete process.env.VITE_CHECKIN_TEST_HOOK;
  try {
    await build({ root, logLevel: 'silent', build: { outDir: out, emptyOutDir: true } });
  } finally {
    if (prev === undefined) delete process.env.VITE_CHECKIN_TEST_HOOK;
    else process.env.VITE_CHECKIN_TEST_HOOK = prev;
  }
  return out;
}

function allFiles(dir: string): string[] {
  return readdirSync(dir, { recursive: true, withFileTypes: true }).filter((d) => d.isFile()).map((d) => join(d.parentPath, d.name));
}

afterAll(() => { for (const d of dirs) rmSync(d, { recursive: true, force: true }); });

describe('production bundle', () => {
  it('has no window.__dtScan hook; the e2e flag adds it', async () => {
    const prod = await buildTo(false);
    const prodText = allFiles(prod).filter((f) => /\.(js|html)$/.test(f)).map((f) => readFileSync(f, 'utf8')).join('\n');
    expect(prodText).not.toContain('__dtScan');
    expect(prodText.length).toBeGreaterThan(1000);
    const e2e = await buildTo(true);
    const e2eText = allFiles(e2e).filter((f) => /\.js$/.test(f)).map((f) => readFileSync(f, 'utf8')).join('\n');
    expect(e2eText).toContain('__dtScan');
  }, 180_000);

  it('the service worker is /checkin/sw.js with the shell, the assets and a version baked in', async () => {
    const out = await buildTo(false);
    const sw = readFileSync(join(out, 'sw.js'), 'utf8');
    expect(sw).not.toContain('__DT_CHECKIN_SW__');
    const m = /version:"([0-9a-f]{16})"|"version":"([0-9a-f]{16})"/.exec(sw);
    expect(m).not.toBeNull();
    expect(sw).toContain('/checkin/');
    expect(sw).toMatch(/\/checkin\/assets\//);
    expect(sw).toContain('/checkin/manifest.webmanifest');
    const html = readFileSync(join(out, 'index.html'), 'utf8');
    expect(html).toContain('/checkin/manifest.webmanifest');
  }, 180_000);
});
