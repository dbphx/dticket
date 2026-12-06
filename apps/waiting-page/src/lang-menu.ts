// shared:lang-menu — the language control as a flag (GO-API-144). The same file is copied in apps/web,
// apps/waiting-page and apps/admin (the apps share no package); test/lang-menu-shared.test.ts in each app fails
// when a copy drifts. It only builds the control: where the choice is kept and how the page follows it (a reload,
// a re-render) stays with each app.
//
// The button shows the current language's flag (Vietnam: red with the yellow star; English: a simplified Union
// flag) and opens a small menu (menu button pattern): flag + "Tiếng Việt" / "English", the current one checked.
// Arrow keys / Home / End move, Escape closes (focus back on the button), Tab leaves, a click outside closes.

export type MenuLang = 'vi' | 'en';

export const LANG_NAMES: Record<MenuLang, string> = { vi: 'Tiếng Việt', en: 'English' };

/** The button's name: "Ngôn ngữ: Tiếng Việt" / "Language: English" (in the current language). */
export function langButtonLabel(l: MenuLang): string {
  return l === 'en' ? 'Language: English' : 'Ngôn ngữ: Tiếng Việt';
}

const SVG_NS = 'http://www.w3.org/2000/svg';

function svgEl(doc: Document, tag: string, attrs: Record<string, string>): SVGElement {
  const e = doc.createElementNS(SVG_NS, tag) as SVGElement;
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  return e;
}

/** A 3:2 flag (viewBox 30 × 20), decorative (aria-hidden): the text next to it or the button's label names it. */
export function flagSvg(doc: Document, l: MenuLang): SVGSVGElement {
  const svg = svgEl(doc, 'svg', { viewBox: '0 0 30 20', width: '21', height: '14', class: `flag flag-${l}`, 'aria-hidden': 'true',
    focusable: 'false' }) as SVGSVGElement;
  if (l === 'vi') {
    svg.append(
      svgEl(doc, 'rect', { width: '30', height: '20', fill: '#da251d' }),
      svgEl(doc, 'polygon', { fill: '#ffde00',
        points: '15,4.2 16.41,8.46 20.9,8.48 17.28,11.14 18.64,15.42 15,12.8 11.36,15.42 12.72,11.14 9.1,8.48 13.59,8.46' }),
    );
  } else {
    svg.append(
      svgEl(doc, 'rect', { width: '30', height: '20', fill: '#012169' }),
      svgEl(doc, 'path', { d: 'M0,0L30,20M30,0L0,20', stroke: '#ffffff', 'stroke-width': '4' }),
      svgEl(doc, 'path', { d: 'M0,0L30,20M30,0L0,20', stroke: '#c8102e', 'stroke-width': '1.4' }),
      svgEl(doc, 'path', { d: 'M15,0V20M0,10H30', stroke: '#ffffff', 'stroke-width': '6' }),
      svgEl(doc, 'path', { d: 'M15,0V20M0,10H30', stroke: '#c8102e', 'stroke-width': '3.6' }),
    );
  }
  svg.append(svgEl(doc, 'rect', { x: '.5', y: '.5', width: '29', height: '19', rx: '2', fill: 'none', stroke: 'rgba(0,0,0,.25)' }));
  return svg;
}

let menuSeq = 0;

export interface LangMenuOptions {
  /** The button's id (default "lang-switch"). */
  id?: string;
}

/**
 * The flag button and its menu. `onPick` gets the other language when it is chosen (choosing the current one only
 * closes the menu).
 */
export function langMenu(doc: Document, current: MenuLang, onPick: (l: MenuLang) => void, o: LangMenuOptions = {}): HTMLElement {
  const menuId = `lang-menu-${++menuSeq}`;
  const wrap = doc.createElement('div');
  wrap.className = 'lang';
  const btn = doc.createElement('button');
  btn.type = 'button';
  btn.id = o.id ?? 'lang-switch';
  btn.className = 'lang-btn';
  btn.dataset.lang = current;
  btn.setAttribute('aria-label', langButtonLabel(current));
  btn.setAttribute('aria-haspopup', 'menu');
  btn.setAttribute('aria-expanded', 'false');
  btn.setAttribute('aria-controls', menuId);
  btn.title = LANG_NAMES[current];
  const caret = doc.createElement('span');
  caret.className = 'lang-caret';
  caret.setAttribute('aria-hidden', 'true');
  btn.append(flagSvg(doc, current), caret);

  const menu = doc.createElement('div');
  menu.className = 'lang-menu';
  menu.id = menuId;
  menu.setAttribute('role', 'menu');
  menu.setAttribute('aria-label', current === 'en' ? 'Language' : 'Ngôn ngữ');
  menu.hidden = true;
  const items: HTMLButtonElement[] = (['vi', 'en'] as const).map((l) => {
    const it = doc.createElement('button');
    it.type = 'button';
    it.className = 'lang-item';
    it.setAttribute('role', 'menuitemradio');
    it.setAttribute('aria-checked', String(l === current));
    it.tabIndex = -1;
    it.lang = l;
    it.dataset.lang = l;
    const name = doc.createElement('span');
    name.textContent = LANG_NAMES[l];
    it.append(flagSvg(doc, l), name);
    it.addEventListener('click', () => {
      close(l === current);
      if (l !== current) onPick(l);
    });
    return it;
  });
  menu.append(...items);

  const onDoc = (e: Event) => {
    if (!wrap.isConnected) { doc.removeEventListener('mousedown', onDoc); return; }
    if (!wrap.contains(e.target as Node)) close(false);
  };
  const open = (focus: 'current' | 'first' | 'last' = 'current') => {
    menu.hidden = false;
    btn.setAttribute('aria-expanded', 'true');
    const i = focus === 'first' ? 0 : focus === 'last' ? items.length - 1 : Math.max(0, items.findIndex((x) => x.dataset.lang === current));
    items[i]?.focus();
    doc.addEventListener('mousedown', onDoc);
  };
  const close = (refocus: boolean) => {
    if (menu.hidden) return;
    menu.hidden = true;
    btn.setAttribute('aria-expanded', 'false');
    doc.removeEventListener('mousedown', onDoc);
    if (refocus) btn.focus();
  };
  btn.addEventListener('click', () => (menu.hidden ? open() : close(false)));
  btn.addEventListener('keydown', (e) => {
    if (e.key === 'ArrowDown') { e.preventDefault(); open('first'); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); open('last'); }
    else if (e.key === 'Escape') close(true);
  });
  menu.addEventListener('keydown', (e) => {
    const i = items.indexOf(doc.activeElement as HTMLButtonElement);
    let j = -1;
    if (e.key === 'ArrowDown') j = (i + 1) % items.length;
    else if (e.key === 'ArrowUp') j = (i - 1 + items.length) % items.length;
    else if (e.key === 'Home') j = 0;
    else if (e.key === 'End') j = items.length - 1;
    else if (e.key === 'Escape') { e.preventDefault(); close(true); return; }
    else if (e.key === 'Tab') { close(false); return; }
    if (j < 0) return;
    e.preventDefault();
    items[j]?.focus();
  });
  wrap.append(btn, menu);
  return wrap;
}
