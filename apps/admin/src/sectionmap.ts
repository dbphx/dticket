// The show's seat map as sections staff can click (backoffice seats panel): each section outline (its SVG path
// geometry from the show's snapshot) is a toggle button; priced sections are filled, unpriced ones dashed, the
// picked ones outlined. Text goes in via textContent only.
import { t } from './i18n.js';

export interface MapSection {
  code: string; name: string; color: string | null; geometry: string | null; seats: number; assigned: number; ticketTypes: string[];
  /** A standing area (zone ticket type, sold by quantity): drawn, not picked for seat assignment. */
  zone?: boolean;
}

const SVG = 'http://www.w3.org/2000/svg';
const COLOR_RE = /^#[0-9a-fA-F]{6}$/;
const PATH_RE = /^[MmLlHhVvCcSsQqTtAaZz0-9 ,.\-eE]+$/;

function svg<K extends keyof SVGElementTagNameMap>(tag: K, attrs: Record<string, string | number>): SVGElementTagNameMap[K] {
  const el = document.createElementNS(SVG, tag);
  for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, String(v));
  return el;
}

/** True when the sections can be drawn (a view box and a path for every section). */
export function drawable(sections: MapSection[], viewBox: number[] | null): boolean {
  return !!viewBox && viewBox.length === 4 && sections.length > 0 && sections.every((s) => !!s.geometry && PATH_RE.test(s.geometry));
}

export function sectionState(s: MapSection): 'done' | 'partial' | 'none' {
  return s.assigned === 0 ? 'none' : s.assigned >= s.seats ? 'done' : 'partial';
}

/**
 * Draws the clickable map. `picked(code)` says whether a section is picked; `toggle(code)` flips it (the caller
 * keeps the state and calls `refresh()` to repaint).
 */
export function sectionMap(sections: MapSection[], viewBox: number[], picked: (code: string) => boolean, toggle: (code: string) => void,
  zoneText: (code: string) => string = () => t('secmap.zoneDefault')):
  { el: SVGSVGElement; refresh: () => void } {
  const root = svg('svg', { class: 'section-map', viewBox: viewBox.join(' '), role: 'group', 'aria-label': t('secmap.aria') });
  const parts: { s: MapSection; g: SVGGElement }[] = [];
  for (const s of sections) {
    const color = s.color && COLOR_RE.test(s.color) ? s.color : '#2dc275';
    if (s.zone) { // a standing area: its ticket type is a zone ticket (Loại vé & giá), nothing to assign here
      const z = svg('g', { class: 'sec zone-area', 'data-section': s.code, 'data-zone': s.code });
      const zl = svg('text', { 'text-anchor': 'middle', 'dominant-baseline': 'middle' });
      zl.textContent = `${s.name} · ${zoneText(s.code)}`;
      const zt = document.createElementNS(SVG, 'title');
      zt.textContent = t('secmap.zoneTitle', s.name, zoneText(s.code));
      z.append(zt, svg('path', { d: s.geometry!, fill: color, stroke: color }), zl);
      root.append(z);
      parts.push({ s, g: z });
      continue;
    }
    const g = svg('g', { class: 'sec', tabindex: 0, role: 'button', 'data-section': s.code });
    const path = svg('path', { d: s.geometry!, fill: color, stroke: color });
    const label = svg('text', { 'text-anchor': 'middle', 'dominant-baseline': 'middle' });
    label.textContent = `${s.code} · ${s.ticketTypes.length ? s.ticketTypes.join(', ') : t('sp.unassigned')}`;
    const title = document.createElementNS(SVG, 'title');
    title.textContent = t('secmap.title', s.name, s.seats, s.assigned);
    g.append(title, path, label);
    const flip = () => toggle(s.code);
    g.addEventListener('click', flip);
    g.addEventListener('keydown', (e) => {
      if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); flip(); }
    });
    root.append(g);
    parts.push({ s, g });
  }
  const refresh = () => {
    for (const { s, g } of parts) {
      if (s.zone) continue;
      g.setAttribute('aria-pressed', String(picked(s.code)));
      g.setAttribute('aria-label', t('secmap.label', s.code, s.name, s.seats, s.ticketTypes.length ? t('secmap.price', s.ticketTypes.join(', ')) : t('secmap.noPrice')));
      g.dataset.state = sectionState(s);
    }
  };
  refresh();
  // labels at the centre of each outline, once laid out (getBBox needs the element in the document)
  requestAnimationFrame(() => {
    for (const { g } of parts) {
      const p = g.querySelector('path');
      const t = g.querySelector('text');
      if (!p || !t || !p.isConnected) continue;
      const b = p.getBBox();
      t.setAttribute('x', String(b.x + b.width / 2));
      t.setAttribute('y', String(b.y + b.height / 2));
      t.setAttribute('font-size', String(Math.max(12, Math.min(28, b.height / 5))));
    }
  });
  return { el: root, refresh };
}
