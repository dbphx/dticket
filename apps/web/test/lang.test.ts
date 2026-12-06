import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it, vi } from 'vitest';
import { LANG_KEY, chosenLang, langSwitch } from '../src/lang.js';

const key = (el: Element, k: string) => el.dispatchEvent(new KeyboardEvent('keydown', { key: k, bubbles: true }));

describe('the language flag (Vietnamese by default)', () => {
  it('Vietnamese unless English was picked', () => {
    expect(chosenLang(() => null)).toBe('vi');
    expect(chosenLang(() => 'en')).toBe('en');
    expect(chosenLang(() => 'fr')).toBe('vi');
  });

  it('shows the current flag with a spoken name, opens a menu, picking English stores it and reloads', () => {
    const write = vi.fn();
    const reload = vi.fn();
    const w = langSwitch(document, 'vi', { write, reload });
    document.body.replaceChildren(w);
    const b = w.querySelector<HTMLButtonElement>('#lang-switch')!;
    expect(b.getAttribute('aria-label')).toBe('Ngôn ngữ: Tiếng Việt');
    expect(b.querySelector('svg.flag-vi')).not.toBeNull();
    expect(b.textContent).toBe('');
    expect(b.getAttribute('aria-haspopup')).toBe('menu');
    expect(b.getAttribute('aria-expanded')).toBe('false');
    b.click();
    expect(b.getAttribute('aria-expanded')).toBe('true');
    const menu = document.getElementById(b.getAttribute('aria-controls')!)!;
    expect(menu.hidden).toBe(false);
    const items = [...menu.querySelectorAll<HTMLButtonElement>('[role="menuitemradio"]')];
    expect(items.map((i) => i.textContent)).toEqual(['Tiếng Việt', 'English']);
    expect(items.map((i) => i.getAttribute('aria-checked'))).toEqual(['true', 'false']);
    expect(document.activeElement).toBe(items[0]);
    items[0]!.click(); // the current one: only closes
    expect(write).not.toHaveBeenCalled();
    expect(menu.hidden).toBe(true);
    b.click();
    items[1]!.click();
    expect(write).toHaveBeenCalledWith(LANG_KEY, 'en');
    expect(reload).toHaveBeenCalledOnce();
  });

  it('English: "Language: English" and the English flag', () => {
    const b = langSwitch(document, 'en', { write: vi.fn(), reload: vi.fn() }).querySelector('button')!;
    expect(b.getAttribute('aria-label')).toBe('Language: English');
    expect(b.querySelector('svg.flag-en')).not.toBeNull();
  });

  it('keyboard: ArrowDown opens on the first item, arrows move, Escape closes back on the button, outside click closes', () => {
    const w = langSwitch(document, 'vi', { write: vi.fn(), reload: vi.fn() });
    document.body.replaceChildren(w);
    const b = w.querySelector<HTMLButtonElement>('#lang-switch')!;
    const menu = w.querySelector<HTMLElement>('[role="menu"]')!;
    const items = [...menu.querySelectorAll<HTMLButtonElement>('[role="menuitemradio"]')];
    key(b, 'ArrowDown');
    expect(document.activeElement).toBe(items[0]);
    key(items[0]!, 'ArrowDown');
    expect(document.activeElement).toBe(items[1]);
    key(items[1]!, 'ArrowDown');
    expect(document.activeElement).toBe(items[0]);
    key(items[0]!, 'End');
    expect(document.activeElement).toBe(items[1]);
    key(items[1]!, 'Escape');
    expect(menu.hidden).toBe(true);
    expect(document.activeElement).toBe(b);
    b.click();
    document.body.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    expect(menu.hidden).toBe(true);
    expect(b.getAttribute('aria-expanded')).toBe('false');
  });
});

describe('shared:lang-menu (web, waiting page, admin)', () => {
  it('lang-menu.ts is the same file in the three apps', () => {
    const read = (app: string) => readFileSync(resolve(process.cwd(), `../${app}/src/lang-menu.ts`), 'utf8');
    expect(read('waiting-page')).toBe(read('web'));
    expect(read('admin')).toBe(read('web'));
  });
});
