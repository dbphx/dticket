// A WAI-ARIA tab list (role=tablist > role=tab, each aria-controls its role=tabpanel): click or arrow keys
// (←/→, Home/End) move between tabs, one tab stop (roving tabindex). The buyer's last choice is remembered per
// browser (localStorage, guarded: private mode just forgets it).
import { sget, sset } from './storage.js';

export interface Tabs {
  current(): string;
  /** Shows tab `id`; `remember` stores it as the browser's choice, `focus` moves the focus to the tab. */
  select(id: string, o?: { remember?: boolean; focus?: boolean }): void;
}

export interface TabsOptions {
  storage?: Storage;
  key?: string;
  /** The tab when nothing (valid) is remembered. */
  fallback: string;
  /** Overrides the remembered tab for this view (not stored). */
  initial?: string | null;
  onChange?: (id: string) => void;
}

export function tablist(list: HTMLElement, o: TabsOptions): Tabs {
  const tabs = [...list.querySelectorAll<HTMLElement>('[role="tab"]')];
  const ids = tabs.map((t) => t.dataset.tab ?? '');
  const panel = (t: HTMLElement) => list.ownerDocument.getElementById(t.getAttribute('aria-controls') ?? '');
  let cur = '';

  const select = (id: string, so: { remember?: boolean; focus?: boolean } = {}) => {
    if (!ids.includes(id)) return;
    const changed = id !== cur;
    cur = id;
    for (const t of tabs) {
      const on = t.dataset.tab === id;
      t.setAttribute('aria-selected', on ? 'true' : 'false');
      t.tabIndex = on ? 0 : -1;
      const p = panel(t);
      if (p) p.hidden = !on;
      if (on && so.focus) t.focus();
    }
    if (so.remember && o.storage && o.key) sset(o.storage, o.key, id);
    if (changed) o.onChange?.(id);
  };

  for (const t of tabs) {
    t.addEventListener('click', () => select(t.dataset.tab ?? '', { remember: true }));
    t.addEventListener('keydown', (ev) => {
      const i = ids.indexOf(cur);
      let j = -1;
      if (ev.key === 'ArrowRight') j = (i + 1) % ids.length;
      else if (ev.key === 'ArrowLeft') j = (i - 1 + ids.length) % ids.length;
      else if (ev.key === 'Home') j = 0;
      else if (ev.key === 'End') j = ids.length - 1;
      if (j < 0) return;
      ev.preventDefault();
      select(ids[j]!, { remember: true, focus: true });
    });
  }

  const remembered = o.storage && o.key ? sget(o.storage, o.key) : null;
  const first = [o.initial, remembered, o.fallback].find((x): x is string => !!x && ids.includes(x)) ?? ids[0] ?? '';
  select(first);
  return { current: () => cur, select };
}
