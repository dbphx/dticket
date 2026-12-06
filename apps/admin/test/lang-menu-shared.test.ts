import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';

// lang-menu.ts (the language flag) is copied in apps/web, apps/waiting-page and apps/admin: the apps share no
// package. The buyer web and the waiting page check the same in their lang.test.ts.
describe('shared:lang-menu (web, waiting page, admin)', () => {
  it('lang-menu.ts is the same file in the three apps', () => {
    const read = (app: string) => readFileSync(resolve(process.cwd(), `../${app}/src/lang-menu.ts`), 'utf8');
    expect(read('web')).toBe(read('admin'));
    expect(read('waiting-page')).toBe(read('admin'));
  });
});
