// Long helper / secondary text cut with "…" (GO-API-144): `.clamp-1` keeps a row to one line, `.clamp-2` a card
// description to two (style.css). The full text stays reachable: it is the element's text (screen readers read
// all of it), its `title` (mouse), and a tap, a click, or Enter / Space on it (it becomes focusable only when it is
// actually cut) shows it whole. Not for errors, payment / legal notices or anything whose meaning a cut would lose.

export type ClampLines = 1 | 2;

/** True when the text does not fit its box (laid out; jsdom never is). */
/** Measures `el` now (laid out): focusable, role=button and aria-expanded only while its text is cut. */
export function remeasure(el: HTMLElement): void {
  update(el);
}

export function isCut(el: HTMLElement): boolean {
  return el.scrollWidth > el.clientWidth + 1 || el.scrollHeight > el.clientHeight + 1;
}

const watched = new WeakSet<HTMLElement>();
let observer: ResizeObserver | null = null;

function update(el: HTMLElement): void {
  if (el.classList.contains('clamp-open')) return;
  // inside a link or button the tap is theirs (the title and the screen reader still have the whole text)
  if (isCut(el) && !el.parentElement?.closest('a, button')) {
    // focusable and expandable: a button to assistive technology (aria-expanded needs an interactive role)
    el.tabIndex = 0;
    el.setAttribute('role', 'button');
    el.setAttribute('aria-expanded', 'false');
  } else {
    el.removeAttribute('tabindex');
    el.removeAttribute('role');
    el.removeAttribute('aria-expanded');
  }
}

function measure(el: HTMLElement): void {
  el.ownerDocument.defaultView?.requestAnimationFrame?.(() => update(el));
}

function toggle(el: HTMLElement): void {
  if (!el.classList.contains('clamp-open') && !isCut(el)) return;
  const open = el.classList.toggle('clamp-open');
  if (el.hasAttribute('tabindex')) el.setAttribute('aria-expanded', String(open));
}

/**
 * Clamps `el` to `lines` lines; `text` (default: the element's own text) is its full text, kept as its title. Returns
 * el, so it can wrap an element as it is built.
 */
export function clamp<T extends HTMLElement>(el: T, lines: ClampLines = 1, text?: string): T {
  el.classList.add(`clamp-${lines}`);
  if (text !== undefined) el.textContent = text;
  const full = (el.textContent ?? '').trim();
  if (full) el.title = full;
  else el.removeAttribute('title');
  if (watched.has(el)) {
    // new text (a re-render): open or not, it is measured again
    el.classList.remove('clamp-open');
    measure(el);
    return el;
  }
  watched.add(el);
  // the page may set the text later (strings, data): the title follows it when it is about to show
  const retitle = () => { const t = (el.textContent ?? '').trim(); if (t) el.title = t; else el.removeAttribute('title'); };
  el.addEventListener('pointerenter', retitle);
  el.addEventListener('focus', retitle);
  el.addEventListener('click', (e) => {
    if ((e.target as Element | null)?.closest('a, button')) return;
    toggle(el);
  });
  el.addEventListener('keydown', (e) => {
    if ((e.key === 'Enter' || e.key === ' ') && e.target === el && el.hasAttribute('tabindex')) {
      e.preventDefault();
      toggle(el);
    }
  });
  // focusable only while cut: measured once laid out, and again when its box changes size
  measure(el);
  const win = el.ownerDocument.defaultView;
  if (win && 'ResizeObserver' in win) {
    observer ??= new win.ResizeObserver((entries) => { for (const en of entries) update(en.target as HTMLElement); });
    observer.observe(el);
  }
  return el;
}

/** Clamps every `[data-clamp="1|2"]` under root (markup that pages fill in later: hints, leads). */
export function clampAll(root: ParentNode): void {
  for (const el of root.querySelectorAll<HTMLElement>('[data-clamp]')) clamp(el, el.dataset.clamp === '2' ? 2 : 1);
}
