import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { describe, expect, it } from 'vitest';
import { clamp, isCut, remeasure } from '../src/clamp.js';
import { fieldRow } from '../src/account-form.js';
import { VI } from '../src/i18n.js';

// Long helper / secondary text cut with "…" (GO-API-144, src/clamp.ts + style.css .clamp-1 / .clamp-2): the full
// text stays the element's text (screen readers) and its title (mouse); a cut one opens on a tap / Enter.
const css = readFileSync(resolve(process.cwd(), 'src/style.css'), 'utf8');

/** Lays `el` out as cut (jsdom has no layout). */
function cut(el: HTMLElement, on: boolean): void {
  Object.defineProperty(el, 'scrollWidth', { configurable: true, value: on ? 400 : 100 });
  Object.defineProperty(el, 'clientWidth', { configurable: true, value: 100 });
}

describe('clamp', () => {
  it('sets the class and keeps the full text as text and title', () => {
    const long = 'Nhà hát Lớn Hà Nội, số 1 Tràng Tiền, phường Phan Chu Trinh, quận Hoàn Kiếm, Hà Nội';
    const p = clamp(document.createElement('p'), 1, long);
    expect(p.classList.contains('clamp-1')).toBe(true);
    expect(p.textContent).toBe(long);
    expect(p.title).toBe(long);
    const d = clamp(document.createElement('p'), 2, 'Mô tả');
    expect(d.classList.contains('clamp-2')).toBe(true);
  });

  it('text already in the element is kept; an empty one gets no title', () => {
    const p = document.createElement('p');
    p.textContent = 'Gợi ý: mật khẩu ít nhất 8 ký tự';
    expect(clamp(p).title).toBe('Gợi ý: mật khẩu ít nhất 8 ký tự');
    expect(clamp(document.createElement('p')).hasAttribute('title')).toBe(false);
  });

  it('a cut text opens on a click and on Enter; one that fits does nothing', () => {
    const p = clamp(document.createElement('p'), 1, 'x'.repeat(200));
    document.body.append(p);
    cut(p, false);
    expect(isCut(p)).toBe(false);
    p.click();
    expect(p.classList.contains('clamp-open')).toBe(false);
    cut(p, true);
    p.click();
    expect(p.classList.contains('clamp-open')).toBe(true);
    p.click();
    expect(p.classList.contains('clamp-open')).toBe(false);
    p.tabIndex = 0; // made focusable once measured as cut
    p.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    expect(p.classList.contains('clamp-open')).toBe(true);
  });

  it('style.css: one line with an ellipsis, two lines with line-clamp and a fallback, open shows all', () => {
    expect(css).toMatch(/\.clamp-1 \{[^}]*overflow: hidden;[^}]*text-overflow: ellipsis;[^}]*white-space: nowrap;/);
    expect(css).toMatch(/\.clamp-2 \{[^}]*-webkit-line-clamp: 2;[^}]*overflow: hidden;/);
    expect(css).toMatch(/@supports not \(-webkit-line-clamp: 2\) \{ \.clamp-2 \{[^}]*max-height:/);
    expect(css).toMatch(/\.clamp-1\.clamp-open \{[^}]*white-space: normal;/);
    expect(css).toMatch(/\.clamp-2\.clamp-open \{[^}]*-webkit-line-clamp: unset;/);
  });
});

describe('shared:clamp (web, waiting page, admin)', () => {
  it('clamp.ts is the same file in the three apps', () => {
    const read = (app: string) => readFileSync(resolve(process.cwd(), `../${app}/src/clamp.ts`), 'utf8');
    expect(read('waiting-page')).toBe(read('web'));
    expect(read('admin')).toBe(read('web'));
  });
});

describe('clamp: focus and role follow the measure', () => {
  it('cut: focusable with role=button and aria-expanded; fits: none of them; a repeat clamp() measures again', () => {
    const p = clamp(document.createElement('p'), 1, 'x'.repeat(200));
    document.body.append(p);
    cut(p, true);
    remeasure(p);
    expect(p.tabIndex).toBe(0);
    expect(p.getAttribute('role')).toBe('button');
    expect(p.getAttribute('aria-expanded')).toBe('false');
    p.click();
    expect(p.getAttribute('aria-expanded')).toBe('true');
    clamp(p, 1, 'ngắn'); // new text: closed again, title follows
    expect(p.classList.contains('clamp-open')).toBe(false);
    expect(p.title).toBe('ngắn');
    cut(p, false);
    remeasure(p);
    expect(p.hasAttribute('tabindex')).toBe(false);
    expect(p.hasAttribute('role')).toBe(false);
    expect(p.hasAttribute('aria-expanded')).toBe(false);
  });

  it('inside a link the tap is the link\'s: never focusable on its own', () => {
    const a = document.createElement('a');
    a.href = '/events/x';
    const p = clamp(document.createElement('p'), 1, 'x'.repeat(200));
    a.append(p);
    document.body.append(a);
    cut(p, true);
    remeasure(p);
    expect(p.hasAttribute('tabindex')).toBe(false);
    expect(p.hasAttribute('role')).toBe(false);
  });
});

describe('what is never cut', () => {
  it('field hints carry rules and warnings ("Không đổi được sau này"): shown whole', () => {
    const r = fieldRow(document, VI, { id: 'u', label: 'Tên đăng nhập', hint: VI.account.usernameHint });
    const hint = r.row.querySelector<HTMLElement>('.hint')!;
    expect(hint.textContent).toBe(VI.account.usernameHint);
    expect(hint.className).toBe('hint');
  });

  it('the checkout email hint and the phone format hint are not clamped', () => {
    for (const f of ['checkout.html', 'login.html']) {
      const html = readFileSync(resolve(process.cwd(), f), 'utf8');
      expect(html).not.toMatch(/id="(email-hint|destination-hint)"[^>]*data-clamp/);
    }
  });
});
