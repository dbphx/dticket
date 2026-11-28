// Zone tickets on the checkout: the show's map drawn as areas (sections with `zone: true`, from GET
// /v1/shows/{id}/seats), each one a GA ticket type with a zoneCode (GET /v1/events/{slug}). The buyer clicks an
// area, then picks a quantity; no exact seat. Built with createElementNS / setAttribute / textContent only (no
// markup parsing, no inline style attributes: the colours are presentation attributes, CSP-safe).
import type { CatalogTicketType } from './checkout-model.js';

export interface MapSection { id: string; code: string | null; name: string; geometry: string | null; color: string | null; zone?: boolean }
export interface MapData { viewBox: number[]; sections: MapSection[] }

/** One zone as the buyer sees it: its area and the ticket type sold in it. */
export interface Zone { code: string; name: string; section: MapSection; tt: CatalogTicketType }

const SVG = 'http://www.w3.org/2000/svg';
const COLOR_RE = /^#[0-9a-fA-F]{6}$/;
const GEOMETRY_RE = /^[MmLlHhVvCcSsQqTtAaZz0-9 ,.\-eE]+$/;

/** The ticket types sold as zones of this show (GA with a zoneCode). */
export function zoneTypes(types: readonly CatalogTicketType[]): CatalogTicketType[] {
  return types.filter((tt) => tt.mode === 'GA' && !!tt.zoneCode);
}

/** Zones of the map, in map order: a zone section paired with the ticket type of the same code. */
export function zonesOf(d: MapData, types: readonly CatalogTicketType[]): Zone[] {
  const byCode = new Map(zoneTypes(types).map((tt) => [tt.zoneCode!, tt]));
  const out: Zone[] = [];
  for (const s of d.sections) {
    if (!s.zone || !s.code) continue;
    const tt = byCode.get(s.code);
    if (tt) out.push({ code: s.code, name: s.name, section: s, tt });
  }
  return out;
}

/** The buyer can pick this zone: on sale with tickets left. */
export function zoneOpen(tt: CatalogTicketType): boolean {
  return tt.onSale && (tt.available === null || tt.available > 0);
}

/**
 * The bounding box of an SVG path, from its absolute and relative M/L/H/V/C/S/Q/T/Z points (arcs and curves
 * by their end and control points: close enough to place a label). null when it holds no point.
 */
export function pathBox(d: string): { x: number; y: number; w: number; h: number } | null {
  const tokens = d.match(/[MmLlHhVvCcSsQqTtAaZz]|-?(?:\d+\.?\d*|\.\d+)(?:[eE][-+]?\d+)?/g) ?? [];
  let cmd = 'M';
  let x = 0, y = 0, sx = 0, sy = 0;
  let minX = Infinity, minY = Infinity, maxX = -Infinity, maxY = -Infinity;
  const see = (px: number, py: number) => {
    minX = Math.min(minX, px); minY = Math.min(minY, py); maxX = Math.max(maxX, px); maxY = Math.max(maxY, py);
  };
  const nums: number[] = [];
  const flush = () => {
    const rel = cmd === cmd.toLowerCase();
    const C = cmd.toUpperCase();
    const take = (n: number) => nums.splice(0, n);
    const per: Record<string, number> = { M: 2, L: 2, T: 2, H: 1, V: 1, C: 6, S: 4, Q: 4, A: 7 };
    const n = per[C];
    if (!n) return;
    let first = true;
    while (nums.length >= n) {
      const a = take(n);
      if (C === 'H') x = rel ? x + a[0]! : a[0]!;
      else if (C === 'V') y = rel ? y + a[0]! : a[0]!;
      else if (C === 'A') { x = rel ? x + a[5]! : a[5]!; y = rel ? y + a[6]! : a[6]!; }
      else {
        for (let i = 0; i + 1 < n - 2; i += 2) see(rel ? x + a[i]! : a[i]!, rel ? y + a[i + 1]! : a[i + 1]!); // control points
        x = rel ? x + a[n - 2]! : a[n - 2]!;
        y = rel ? y + a[n - 1]! : a[n - 1]!;
      }
      if (C === 'M' && first) { sx = x; sy = y; }
      see(x, y);
      first = false;
      if (C === 'M') cmd = rel ? 'l' : 'L'; // extra pairs after M are lines
    }
  };
  for (const tk of tokens) {
    if (/[A-Za-z]/.test(tk)) {
      flush();
      nums.length = 0;
      cmd = tk;
      if (tk === 'Z' || tk === 'z') { x = sx; y = sy; }
    } else nums.push(Number(tk));
  }
  flush();
  return Number.isFinite(minX) ? { x: minX, y: minY, w: maxX - minX, h: maxY - minY } : null;
}

export interface ZoneMapOptions {
  /** A zone was chosen (click / Enter / Space on its area or its legend entry). */
  onSelect: (code: string) => void;
  /** Accessible name of a zone ("Khu Zone A1, 3.700.000 ₫, còn 12 vé"). */
  label: (z: Zone) => string;
  /** Price text on the area. */
  price: (z: Zone) => string;
  /** Text on an area that cannot be picked ("Hết vé"). */
  closedText: (z: Zone) => string;
}

function el<K extends keyof SVGElementTagNameMap>(doc: Document, tag: K, attrs: Record<string, string | number>): SVGElementTagNameMap[K] {
  const e = doc.createElementNS(SVG, tag);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, String(v));
  return e;
}

/** The clickable zone map. render() draws; update() repaints availability and the choice in place. */
export class ZoneMap {
  private nodes = new Map<string, SVGGElement>();
  private zones = new Map<string, Zone>();
  private chosen: string | null = null;

  constructor(private readonly doc: Document, private readonly o: ZoneMapOptions) {}

  selected(): string | null {
    return this.chosen;
  }

  render(d: MapData, types: readonly CatalogTicketType[]): SVGSVGElement {
    this.nodes.clear();
    this.zones = new Map(zonesOf(d, types).map((z) => [z.code, z]));
    if (this.chosen && !this.zones.has(this.chosen)) this.chosen = null;
    const svg = el(this.doc, 'svg', { class: 'zonemap-svg', role: 'group', 'aria-label': 'Sơ đồ khu vực', preserveAspectRatio: 'xMidYMid meet' });
    if (d.viewBox?.length === 4) svg.setAttribute('viewBox', d.viewBox.join(' '));
    for (const s of d.sections) {
      if (!s.geometry || !GEOMETRY_RE.test(s.geometry)) continue;
      const color = s.color && COLOR_RE.test(s.color) ? s.color : '#c9d0cc';
      const zone = s.code ? this.zones.get(s.code) : undefined;
      const g = el(this.doc, 'g', { class: zone ? 'zone' : s.zone ? 'zone none' : 'area' });
      const path = el(this.doc, 'path', { d: s.geometry, fill: color });
      g.append(path);
      const box = pathBox(s.geometry);
      if (box) {
        const size = Math.max(10, Math.min(40, box.h / 4, box.w / 5));
        const cx = box.x + box.w / 2;
        const cy = box.y + box.h / 2;
        const name = el(this.doc, 'text', { x: cx, y: cy - (zone ? size * 0.35 : 0), 'text-anchor': 'middle', 'dominant-baseline': 'central', 'font-size': Math.round(size), class: 'zname', 'aria-hidden': 'true' });
        name.textContent = s.name;
        g.append(name);
        if (zone) {
          const sub = el(this.doc, 'text', { x: cx, y: cy + size * 0.75, 'text-anchor': 'middle', 'dominant-baseline': 'central', 'font-size': Math.round(size * 0.55), class: 'zprice', 'aria-hidden': 'true' });
          g.append(sub);
        }
      }
      if (zone) {
        g.setAttribute('data-zone', zone.code);
        g.setAttribute('role', 'button');
        g.addEventListener('click', () => this.pick(zone.code));
        g.addEventListener('keydown', (ev) => {
          if (ev.key !== 'Enter' && ev.key !== ' ' && ev.key !== 'Spacebar') return;
          ev.preventDefault();
          this.pick(zone.code);
        });
        this.nodes.set(zone.code, g);
      } else {
        g.setAttribute('aria-hidden', 'true');
      }
      svg.append(g);
    }
    this.paint();
    return svg;
  }

  /** New counts (GET /v1/events/{slug}): availability repainted, a zone that closed is unselected. */
  update(types: readonly CatalogTicketType[]): void {
    const byId = new Map(types.map((tt) => [tt.id, tt]));
    for (const z of this.zones.values()) {
      const fresh = byId.get(z.tt.id);
      if (fresh) z.tt = fresh;
    }
    if (this.chosen && !zoneOpen(this.zones.get(this.chosen)!.tt)) this.chosen = null;
    this.paint();
  }

  /** Choose a zone (null clears). A closed zone is not chosen. */
  select(code: string | null): void {
    if (code !== null) {
      const z = this.zones.get(code);
      if (!z || !zoneOpen(z.tt)) return;
    }
    this.chosen = code;
    this.paint();
  }

  /** The zones in map order, with their ticket types (for the legend). */
  list(): Zone[] {
    return [...this.zones.values()];
  }

  private pick(code: string): void {
    const z = this.zones.get(code);
    if (!z || !zoneOpen(z.tt)) return;
    this.select(code);
    this.o.onSelect(code);
  }

  private paint(): void {
    for (const [code, g] of this.nodes) {
      const z = this.zones.get(code)!;
      const open = zoneOpen(z.tt);
      const on = this.chosen === code;
      g.setAttribute('class', ['zone', open ? 'open' : 'off', on ? 'sel' : ''].filter(Boolean).join(' '));
      g.setAttribute('aria-pressed', on ? 'true' : 'false');
      g.setAttribute('aria-label', this.o.label(z));
      if (open) {
        g.setAttribute('tabindex', '0');
        g.removeAttribute('aria-disabled');
      } else {
        g.removeAttribute('tabindex');
        g.setAttribute('aria-disabled', 'true');
      }
      const sub = g.querySelector('text.zprice');
      if (sub) sub.textContent = open ? this.o.price(z) : this.o.closedText(z);
    }
  }
}
