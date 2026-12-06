// Tiny DOM builder. Text always goes through textContent / attributes, never innerHTML: event titles and
// descriptions are user input (SEC-18b).
import { t } from './i18n.js';

type Attrs = Record<string, string | number | boolean | null | undefined | EventListener>;
type Child = Node | string | number | null | undefined | false;

export function h<K extends keyof HTMLElementTagNameMap>(tag: K, attrs: Attrs = {}, ...children: Child[]): HTMLElementTagNameMap[K] {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === null || v === undefined || v === false) continue;
    if (k.startsWith('on') && typeof v === 'function') {
      el.addEventListener(k.slice(2).toLowerCase(), v as EventListener);
    } else if (k === 'value' && 'value' in el) {
      (el as HTMLInputElement).value = String(v);
    } else if (k === 'checked' && 'checked' in el) {
      (el as HTMLInputElement).checked = Boolean(v);
    } else {
      el.setAttribute(k, v === true ? '' : String(v));
    }
  }
  for (const c of children) {
    if (c === null || c === undefined || c === false) continue;
    el.append(typeof c === 'string' || typeof c === 'number' ? document.createTextNode(String(c)) : c);
  }
  return el;
}

/** Vietnamese title → URL slug ("Đêm nhạc Mùa Thu" → "dem-nhac-mua-thu"). */
export function slugify(s: string): string {
  return s
    .normalize('NFD')
    .replace(/[̀-ͯ]/g, '')
    .replace(/[đĐ]/g, 'd')
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 120)
    .replace(/-+$/g, '');
}

export function field(label: string, input: HTMLElement, hint?: string): HTMLLabelElement {
  return h('label', { class: 'field' }, h('span', { class: 'field-label' }, label), input, hint ? h('small', {}, hint) : null);
}

export function val(form: HTMLElement, name: string): string {
  const el = form.querySelector<HTMLInputElement | HTMLSelectElement | HTMLTextAreaElement>(`[name="${name}"]`);
  return el ? el.value.trim() : '';
}

/**
 * Asks in the page (not window.confirm) before `go`: a warning box before `anchor` with "goLabel" and "Thôi" (Cancel).
 * Only one per `key` at a time; a second ask replaces the first.
 */
export function askInPage(anchor: HTMLElement, text: string, goLabel: string, go: () => void, key = 'main-live'): void {
  anchor.parentElement?.querySelector(`[data-warn="${key}"]`)?.remove();
  const box = h('div', { class: 'flash flash-warn', role: 'alert', 'data-warn': key },
    h('p', {}, text),
    h('div', { class: 'row' },
      h('button', { type: 'button', 'data-warn-go': true, onclick: () => { box.remove(); go(); } }, goLabel),
      h('button', { type: 'button', class: 'secondary', 'data-warn-cancel': true, onclick: () => box.remove() }, t('common.cancel'))));
  anchor.before(box);
  box.querySelector<HTMLButtonElement>('[data-warn-cancel]')?.focus();
}
