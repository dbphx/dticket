import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';

// The buyer web and the waiting page share no package: the colour tokens (light and dark) and the mascot styles
// are copied between apps/web/src/style.css and apps/waiting-page/src/style.css, between /* shared:<name>:start */
// and /* shared:<name>:end */. This test (the same in both apps) fails when a copy drifts.
const SHARED = ['tokens', 'mascot', 'lang', 'clamp'];
const web = readFileSync(resolve(process.cwd(), '../web/src/style.css'), 'utf8');
const waiting = readFileSync(resolve(process.cwd(), '../waiting-page/src/style.css'), 'utf8');

function block(css: string, name: string): string {
  const start = `/* shared:${name}:start */`;
  const end = `/* shared:${name}:end */`;
  const a = css.indexOf(start);
  const b = css.indexOf(end);
  if (a < 0 || b < a || css.indexOf(start, a + 1) >= 0) throw new Error(`shared:${name}: one start and one end marker expected`);
  return css.slice(a, b + end.length);
}

describe('shared style blocks (web ↔ waiting page)', () => {
  for (const name of SHARED) {
    it(`shared:${name} is identical in both style.css files`, () => {
      expect(block(waiting, name)).toBe(block(web, name));
    });
  }

  it('the shared tokens define a light and a dark theme with the same names', () => {
    const tokens = block(web, 'tokens');
    const dark = tokens.slice(tokens.indexOf('@media (prefers-color-scheme: dark)'));
    const light = tokens.slice(0, tokens.indexOf('@media (prefers-color-scheme: dark)'));
    const names = (s: string) => new Set([...s.matchAll(/(--[a-z0-9-]+):\s*#[0-9a-f]{6}/g)].map((m) => m[1]));
    expect(dark.length).toBeGreaterThan(0);
    // every colour the dark theme overrides exists in the light one, and every light colour is re-tinted for dark
    expect([...names(dark)].filter((n) => !names(light).has(n))).toEqual([]);
    expect([...names(light)].filter((n) => !names(dark).has(n))).toEqual([]);
  });
});
