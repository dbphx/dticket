// Seat picker for SEATED ticket types (GET /v1/shows/{id}/seats, 01 §2.5). One SVG in the show's viewBox:
// sections drawn from their `geometry` (SVG path data) in their `color`, one focusable seat per show seat at
// (x, y); when the seat map has no coordinates the seats are laid out as a grid by section, row and number.
// Built only with createElementNS / setAttribute / textContent: names and labels from the api are never
// parsed as markup. Keyboard: every selectable seat is focusable (Tab), Enter / Space toggle; aria-pressed
// tells the state, aria-label "Hàng A ghế 3" the seat, the section is a role="group" named after it.
const SVG = 'http://www.w3.org/2000/svg';
// same rules as the api's import (catalogadmin seatmap.go): path data and #rrggbb only
const GEOMETRY_RE = /^[MmLlHhVvCcSsQqTtAaZz0-9 ,.\-eE]+$/;
const COLOR_RE = /^#[0-9a-fA-F]{6}$/;
const GRID = 30; // grid layout: seat pitch
const GAP = 2 * GRID; // grid layout: space between sections

export interface SeatSection { id: string; code: string | null; name: string; geometry: string | null; color: string | null; zone?: boolean }
export interface PublicSeat {
  id: string; sectionId: string; row: string; number: string; x: number | null; y: number | null;
  ticketTypeId: string | null; status: string;
}
export interface SeatMapData { viewBox: number[]; sections: SeatSection[]; seats: PublicSeat[] }

export interface SeatPickerOptions {
  /** Most seats in one order now (a function when other tickets of the order count too). */
  max: number | (() => number);
  onChange: (selected: string[]) => void;
  /** A seat was refused because `max` are already chosen. */
  onLimit: () => void;
  /** Extra rule (e.g. its ticket type is on sale); default: every available seat. */
  selectable?: (s: PublicSeat) => boolean;
  /** Accessible name of a seat (pass the page's i18n); default "Hàng {row} ghế {number}". */
  label?: (s: PublicSeat) => string;
}

const natural = new Intl.Collator('vi', { numeric: true, sensitivity: 'base' });

/** Where each seat goes, and the viewBox that holds them. */
export function seatPositions(d: SeatMapData): { points: Map<string, { x: number; y: number }>; viewBox: number[]; pitch: number } {
  const points = new Map<string, { x: number; y: number }>();
  const coords = d.seats.length > 0 && d.seats.every((s) => Number.isFinite(s.x) && Number.isFinite(s.y));
  if (coords) {
    for (const s of d.seats) points.set(s.id, { x: s.x!, y: s.y! });
    const vb = validViewBox(d.viewBox) ?? bounds([...points.values()], GRID);
    return { points, viewBox: vb, pitch: pitchOf(d.seats) };
  }
  // grid: sections in the api's order (then any unknown), rows and numbers in natural order
  const order = new Map(d.sections.map((s, i) => [s.id, i]));
  const bySection = new Map<string, PublicSeat[]>();
  for (const s of d.seats) bySection.set(s.sectionId, [...(bySection.get(s.sectionId) ?? []), s]);
  const sections = [...bySection.keys()].sort((a, b) => (order.get(a) ?? 1e9) - (order.get(b) ?? 1e9));
  let y = GRID;
  for (const sec of sections) {
    const rows = new Map<string, PublicSeat[]>();
    for (const s of bySection.get(sec)!) rows.set(s.row, [...(rows.get(s.row) ?? []), s]);
    for (const row of [...rows.keys()].sort(natural.compare)) {
      rows.get(row)!.sort((a, b) => natural.compare(a.number, b.number)).forEach((s, i) => points.set(s.id, { x: GRID * (i + 1), y }));
      y += GRID;
    }
    y += GAP - GRID;
  }
  return { points, viewBox: bounds([...points.values()], GRID), pitch: GRID };
}

function validViewBox(v: number[] | null | undefined): number[] | null {
  return Array.isArray(v) && v.length === 4 && v.every(Number.isFinite) && v[2]! > 0 && v[3]! > 0 ? v : null;
}

function bounds(ps: { x: number; y: number }[], pad: number): number[] {
  if (ps.length === 0) return [0, 0, 100, 100];
  const xs = ps.map((p) => p.x);
  const ys = ps.map((p) => p.y);
  const minX = Math.min(...xs) - pad;
  const minY = Math.min(...ys) - pad;
  return [minX, minY, Math.max(...xs) + pad - minX, Math.max(...ys) + pad - minY];
}

/** The smallest distance between neighbours in a row: seats are drawn just under half of it. */
function pitchOf(seats: PublicSeat[]): number {
  const rows = new Map<string, number[]>();
  for (const s of seats) rows.set(`${s.sectionId}|${s.row}|${s.y}`, [...(rows.get(`${s.sectionId}|${s.row}|${s.y}`) ?? []), s.x!]);
  let best = Infinity;
  for (const xs of rows.values()) {
    xs.sort((a, b) => a - b);
    for (let i = 1; i < xs.length; i++) if (xs[i]! - xs[i - 1]! > 0) best = Math.min(best, xs[i]! - xs[i - 1]!);
  }
  return Number.isFinite(best) ? best : GRID;
}

export class SeatPicker {
  private readonly sel = new Set<string>();
  private readonly seats = new Map<string, PublicSeat>();
  private readonly nodes = new Map<string, SVGGElement>();
  private readonly taken = new Set<string>();

  constructor(private readonly doc: Document, private readonly o: SeatPickerOptions) {}

  selected(): string[] {
    return [...this.sel];
  }

  /** The seats chosen now, with their data (ticket type for the total). */
  selectedSeats(): PublicSeat[] {
    return this.selected().map((id) => this.seats.get(id)!).filter(Boolean);
  }

  /**
   * Draws the map into `box` (replacing what is there). Keyboard focus on a seat stays on that seat across the
   * redraw (or goes to the map when that seat cannot be chosen any more).
   */
  mount(box: Element, d: SeatMapData): SVGSVGElement {
    const active = this.doc.activeElement;
    const focused = active && box.contains(active) ? active.closest?.('[data-seat]')?.getAttribute('data-seat') ?? null : null;
    const svg = this.render(d);
    box.replaceChildren(svg);
    if (focused) {
      const n = this.nodes.get(focused);
      if (n && n.hasAttribute('tabindex')) n.focus();
      else {
        svg.setAttribute('tabindex', '-1');
        svg.focus();
      }
    }
    return svg;
  }

  /**
   * (Re)draws the map; a reload keeps the chosen seats that are still selectable. It is the server's word now:
   * the "just taken" marks of markUnavailable are cleared (the seats' status says whether they are free).
   */
  render(d: SeatMapData): SVGSVGElement {
    this.taken.clear();
    this.seats.clear();
    this.nodes.clear();
    for (const s of d.seats) this.seats.set(s.id, s);
    for (const id of [...this.sel]) {
      const s = this.seats.get(id);
      if (!s || !this.canPick(s)) this.sel.delete(id);
    }
    const { points, viewBox, pitch } = seatPositions(d);
    const r = Math.max(1, Math.min(pitch * 0.42, 14));
    const svg = this.doc.createElementNS(SVG, 'svg');
    svg.setAttribute('viewBox', viewBox.join(' '));
    svg.setAttribute('class', 'seatmap-svg');
    svg.setAttribute('role', 'group');
    svg.setAttribute('aria-label', 'Sơ đồ ghế');
    svg.setAttribute('preserveAspectRatio', 'xMidYMid meet');

    const groups = new Map<string, SVGGElement>();
    for (const sec of d.sections) {
      const g = this.doc.createElementNS(SVG, 'g');
      g.setAttribute('role', 'group');
      g.setAttribute('aria-label', sec.name);
      g.setAttribute('data-section', sec.id);
      if (sec.geometry && GEOMETRY_RE.test(sec.geometry)) {
        const p = this.doc.createElementNS(SVG, 'path');
        p.setAttribute('class', 'sec-shape');
        p.setAttribute('d', sec.geometry);
        if (sec.color && COLOR_RE.test(sec.color)) p.setAttribute('fill', sec.color);
        p.setAttribute('aria-hidden', 'true');
        g.append(p);
      }
      groups.set(sec.id, g);
      svg.append(g);
    }
    for (const s of d.seats) {
      const at = points.get(s.id);
      if (!at) continue;
      let g = groups.get(s.sectionId);
      if (!g) {
        g = this.doc.createElementNS(SVG, 'g');
        g.setAttribute('data-section', s.sectionId);
        groups.set(s.sectionId, g);
        svg.append(g);
      }
      const node = this.seatNode(s, at, r);
      this.nodes.set(s.id, node);
      g.append(node);
    }
    svg.addEventListener('click', (ev) => {
      const id = (ev.target as Element | null)?.closest?.('[data-seat]')?.getAttribute('data-seat');
      if (id) this.toggle(id);
    });
    svg.addEventListener('keydown', (ev) => {
      if (ev.key !== 'Enter' && ev.key !== ' ' && ev.key !== 'Spacebar') return;
      const id = (ev.target as Element | null)?.closest?.('[data-seat]')?.getAttribute('data-seat');
      if (!id) return;
      ev.preventDefault();
      this.toggle(id);
    });
    return svg;
  }

  toggle(id: string): void {
    const s = this.seats.get(id);
    if (!s) return;
    if (this.sel.has(id)) {
      this.sel.delete(id);
    } else {
      if (!this.canPick(s)) return;
      const max = typeof this.o.max === 'function' ? this.o.max() : this.o.max;
      if (this.sel.size >= max) {
        this.o.onLimit();
        return;
      }
      this.sel.add(id);
    }
    this.paint(id);
    this.o.onChange(this.selected());
  }

  /** SEAT_UNAVAILABLE: those seats were just taken by someone else. */
  markUnavailable(ids: readonly string[]): void {
    for (const id of ids) {
      const s = this.seats.get(id);
      if (!s) continue;
      s.status = 'unavailable';
      this.sel.delete(id);
      this.taken.add(id);
      this.paint(id);
    }
    this.o.onChange(this.selected());
  }

  /**
   * Live statuses from a fresh GET /v1/shows/{id}/seats, applied in place (no redraw: focus and scroll stay).
   * A chosen seat someone else took meanwhile is dropped and returned (to tell the buyer); a seat freed
   * meanwhile can be chosen again. A "just taken" mark (markUnavailable) holds until the server says free.
   * null: not the same seats (the show's seats were re-made), the caller redraws with mount().
   */
  updateStatuses(seats: readonly PublicSeat[]): PublicSeat[] | null {
    if (seats.length !== this.seats.size || seats.some((s) => !this.seats.has(s.id))) return null;
    const lost: PublicSeat[] = [];
    for (const fresh of seats) {
      const s = this.seats.get(fresh.id)!;
      const unmarked = fresh.status === 'available' && this.taken.delete(s.id);
      if (s.status === fresh.status && s.ticketTypeId === fresh.ticketTypeId) {
        if (unmarked) this.paint(s.id);
        continue;
      }
      s.status = fresh.status;
      s.ticketTypeId = fresh.ticketTypeId;
      if (this.sel.has(s.id) && !this.canPick(s)) {
        this.sel.delete(s.id);
        lost.push(s);
      }
      this.paint(s.id);
    }
    if (lost.length) this.o.onChange(this.selected());
    return lost;
  }

  clear(): void {
    const ids = this.selected();
    this.sel.clear();
    for (const id of ids) this.paint(id);
    this.o.onChange([]);
  }

  private canPick(s: PublicSeat): boolean {
    return s.status === 'available' && !this.taken.has(s.id) && (this.o.selectable?.(s) ?? true);
  }

  private seatNode(s: PublicSeat, at: { x: number; y: number }, r: number): SVGGElement {
    const g = this.doc.createElementNS(SVG, 'g');
    g.setAttribute('data-seat', s.id);
    g.setAttribute('aria-label', this.o.label?.(s) ?? `Hàng ${s.row} ghế ${s.number}`);
    const c = this.doc.createElementNS(SVG, 'circle');
    c.setAttribute('cx', String(at.x));
    c.setAttribute('cy', String(at.y));
    c.setAttribute('r', String(r));
    g.append(c);
    if (r >= 6) {
      const t = this.doc.createElementNS(SVG, 'text');
      t.setAttribute('x', String(at.x));
      t.setAttribute('y', String(at.y));
      t.setAttribute('font-size', String(Math.round(r * 0.9)));
      t.setAttribute('text-anchor', 'middle');
      t.setAttribute('dominant-baseline', 'central');
      t.setAttribute('aria-hidden', 'true');
      t.textContent = s.number;
      g.append(t);
    }
    this.paintNode(g, s);
    return g;
  }

  private paint(id: string): void {
    const g = this.nodes.get(id);
    const s = this.seats.get(id);
    if (g && s) this.paintNode(g, s);
  }

  private paintNode(g: SVGGElement, s: PublicSeat): void {
    const on = this.sel.has(s.id);
    const ok = this.canPick(s);
    const cls = ['seat', on ? 'sel' : ok ? 'free' : 'off'];
    if (this.taken.has(s.id)) cls.push('taken');
    g.setAttribute('class', cls.join(' '));
    if (ok || on) {
      g.setAttribute('role', 'button');
      g.setAttribute('tabindex', '0');
      g.removeAttribute('aria-disabled');
    } else {
      g.setAttribute('role', 'button');
      g.removeAttribute('tabindex');
      g.setAttribute('aria-disabled', 'true');
    }
    g.setAttribute('aria-pressed', on ? 'true' : 'false');
  }
}
