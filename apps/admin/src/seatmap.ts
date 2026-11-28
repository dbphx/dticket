// Seat maps in the backoffice (spec 01 §2; no visual editor): staff upload a venue's seat map as a JSON file
// (format seatmap/v1, docs/superpowers/specs/dticket/seatmap-v1.schema.json). The file text goes to the api
// unchanged, first as a dry run (counts or the list of issues), then, on confirm, for real. The current map can
// be downloaded in the same format and is previewed as an SVG of its seats.
import { ApiError, type AdminApi } from './api.js';
import { h } from './dom.js';
import { errorMessage } from './format.js';
import { pathBox } from './pathbox.js';

export interface SeatMapSeat { number: string; x?: number; y?: number; obstructed?: boolean }
export interface SeatMapRow { label: string; seats: SeatMapSeat[] }
export interface SeatMapSection {
  code: string; name: string; priority: number; sortOrder: number; geometry?: string; color?: string; rows?: SeatMapRow[];
  /** A standing area sold by quantity (zone ticket type): geometry, no rows. */
  zone?: boolean;
}
export interface SeatMapJson { format: 'seatmap/v1'; viewBox?: number[]; sections: SeatMapSection[] }
export interface SeatMapCounts { version: number; sections: number; seats: number; zones?: number; dryRun?: boolean }

/** "3 khu, 272 ghế" / "12 khu đứng" / both, for the import messages. */
export function countsText(c: Pick<SeatMapCounts, 'sections' | 'seats' | 'zones'>): string {
  const z = c.zones ?? 0;
  const seated = c.sections - z;
  const parts: string[] = [];
  if (c.seats > 0) parts.push(`${seated} khu, ${c.seats} ghế`);
  if (z > 0) parts.push(`${z} khu đứng`);
  return parts.join(', ') || `${c.sections} khu`;
}

/** Anything with text(): a File from an <input type=file>, or a stand-in in tests. */
export interface TextSource { name?: string; text(): Promise<string> }

const seatMapPath = (venueId: string) => `/v1/admin/venues/${encodeURIComponent(venueId)}/seatmap`;

/**
 * File input → dry run → confirm → PUT. load() is what the input's change handler calls; onDone gets the
 * counts of the import that was written.
 */
export function seatMapUploader(api: AdminApi, venueId: string, onDone: (c: SeatMapCounts) => void):
  { el: HTMLElement; load(file: TextSource): Promise<void> } {
  const result = h('div', { class: 'seatmap-result', 'aria-live': 'polite' });
  const input = h('input', { type: 'file', accept: '.json,application/json', 'aria-label': 'Tệp sơ đồ ghế (JSON)' });
  const el = h('div', { class: 'card seatmap-upload' },
    h('h3', {}, 'Tải sơ đồ ghế (JSON)'),
    h('p', { class: 'muted small' }, 'Định dạng seatmap/v1, tối đa 2 MB. Hệ thống kiểm tra tệp trước, bạn xác nhận rồi mới thay sơ đồ.'),
    input, result);

  async function load(file: TextSource): Promise<void> {
    result.replaceChildren(h('p', { class: 'muted' }, 'Đang kiểm tra tệp…'));
    let text: string;
    try {
      text = await file.text();
    } catch {
      result.replaceChildren(h('p', { class: 'flash flash-err' }, 'Không đọc được tệp.'));
      return;
    }
    let dry: SeatMapCounts;
    try {
      dry = await api.sendJsonText<SeatMapCounts>('PUT', `${seatMapPath(venueId)}?dryRun=true`, text);
    } catch (e) {
      result.replaceChildren(...failure(e));
      return;
    }
    const confirm = h('button', { type: 'button', 'data-action': 'confirm' }, 'Xác nhận thay sơ đồ');
    const cancel = h('button', { type: 'button', class: 'secondary', onclick: () => { result.replaceChildren(); input.value = ''; } }, 'Huỷ');
    confirm.addEventListener('click', async () => {
      confirm.disabled = true;
      try {
        const done = await api.sendJsonText<SeatMapCounts>('PUT', seatMapPath(venueId), text);
        result.replaceChildren(h('p', { class: 'flash flash-ok', role: 'status' },
          `Đã thay sơ đồ (phiên bản ${done.version}): ${countsText(done)}.`));
        onDone(done);
      } catch (e) {
        confirm.disabled = false;
        result.replaceChildren(...failure(e));
      }
    });
    result.replaceChildren(
      h('p', {}, `${file.name ? `${file.name}: ` : ''}hợp lệ, sẽ nhập ${countsText(dry)}.`),
      h('p', { class: 'muted small' }, 'Suất đã tạo ghế giữ nguyên ghế cũ cho tới khi bấm "Tạo ghế cho suất" lại.'),
      h('div', { class: 'row' }, confirm, cancel));
  }

  input.addEventListener('change', () => {
    const f = input.files?.[0];
    if (f) void load(f);
  });
  return { el, load };
}

function failure(e: unknown): Node[] {
  if (e instanceof ApiError && e.code === 'SEATMAP_INVALID' && Array.isArray(e.details.issues)) {
    const issues = e.details.issues as string[];
    return [h('p', { class: 'flash flash-err', role: 'alert' }, `Tệp chưa hợp lệ (${issues.length} lỗi):`),
      h('ul', { class: 'issues' }, ...issues.map((i) => h('li', {}, h('code', {}, i))))];
  }
  return [h('p', { class: 'flash flash-err', role: 'alert' }, errorMessage(e))];
}

/** Fetches the venue's map; null when it has none yet. */
export async function fetchSeatMap(api: AdminApi, venueId: string): Promise<SeatMapJson | null> {
  try {
    return await api.call<SeatMapJson>('GET', seatMapPath(venueId));
  } catch (e) {
    if (e instanceof ApiError && e.code === 'SEATMAP_MISSING') return null;
    throw e;
  }
}

/** A link that downloads the map as a .json file. */
export function downloadLink(map: SeatMapJson, filename: string): HTMLAnchorElement {
  const url = URL.createObjectURL(new Blob([JSON.stringify(map, null, 2) + '\n'], { type: 'application/json' }));
  return h('a', { class: 'button secondary', href: url, download: filename }, 'Tải xuống JSON');
}

const SVG = 'http://www.w3.org/2000/svg';
const GRID = 14;

function svg<K extends keyof SVGElementTagNameMap>(tag: K, attrs: Record<string, string | number>): SVGElementTagNameMap[K] {
  const el = document.createElementNS(SVG, tag);
  for (const [k, v] of Object.entries(attrs)) el.setAttribute(k, String(v));
  return el;
}

/**
 * Seats as circles at their x, y; a section without coordinates is laid out on a grid (row per line) to the
 * right of everything else. Section outlines (geometry) are drawn behind the seats.
 */
export function seatMapPreview(map: SeatMapJson): SVGSVGElement {
  const root = svg('svg', { class: 'seatmap-preview', role: 'img', 'aria-label': 'Xem trước sơ đồ ghế' });
  const isPlaced = (s: SeatMapSection) => (s.rows ?? []).every((r) => r.seats.every((seat) => seat.x !== undefined && seat.y !== undefined));
  let gridX = 0; // grid sections start right of every placed seat
  for (const s of map.sections) if (isPlaced(s)) for (const r of s.rows ?? []) for (const seat of r.seats) gridX = Math.max(gridX, seat.x! + 4 * GRID);
  const box = { minX: Infinity, minY: Infinity, maxX: -Infinity, maxY: -Infinity };
  const shapes = svg('g', { class: 'sections' });
  const seats = svg('g', { class: 'seats' });
  let allPlaced = true;
  for (const s of map.sections) {
    const color = s.color ?? '#2dc275';
    if (s.zone && s.geometry) { // a standing area: filled, named, no seats
      const g = svg('g', { class: 'zone', 'data-zone': s.code });
      g.append(svg('path', { d: s.geometry, fill: color, 'fill-opacity': 0.8, stroke: '#18181b', 'stroke-width': 2 }));
      const b = pathBox(s.geometry);
      if (b) {
        box.minX = Math.min(box.minX, b.x); box.minY = Math.min(box.minY, b.y);
        box.maxX = Math.max(box.maxX, b.x + b.w); box.maxY = Math.max(box.maxY, b.y + b.h);
        const t = svg('text', { x: b.x + b.w / 2, y: b.y + b.h / 2, 'text-anchor': 'middle', 'dominant-baseline': 'central',
          'font-size': Math.round(Math.max(10, Math.min(36, b.h / 4, b.w / 5))), 'font-weight': 700, fill: '#18181b' });
        t.textContent = s.name;
        g.append(t);
      }
      shapes.append(g);
      continue;
    }
    if (s.geometry) shapes.append(svg('path', { d: s.geometry, fill: color, 'fill-opacity': 0.12, stroke: color }));
    const placed = isPlaced(s);
    allPlaced &&= placed;
    let widest = 0;
    (s.rows ?? []).forEach((r, ri) => {
      widest = Math.max(widest, r.seats.length);
      r.seats.forEach((seat, si) => {
        const cx = placed ? seat.x! : gridX + si * GRID;
        const cy = placed ? seat.y! : GRID + ri * GRID;
        box.minX = Math.min(box.minX, cx); box.minY = Math.min(box.minY, cy);
        box.maxX = Math.max(box.maxX, cx); box.maxY = Math.max(box.maxY, cy);
        const c = svg('circle', { cx, cy, r: 5, fill: seat.obstructed ? '#888888' : color });
        const title = document.createElementNS(SVG, 'title');
        title.textContent = `${s.code} · ${r.label}-${seat.number}`;
        c.append(title);
        seats.append(c);
      });
    });
    if (!placed) gridX += (widest + 2) * GRID;
  }
  const vb = allPlaced && map.viewBox?.length === 4
    ? map.viewBox
    : [box.minX - GRID, box.minY - GRID, box.maxX - box.minX + 2 * GRID, box.maxY - box.minY + 2 * GRID];
  root.setAttribute('viewBox', vb.join(' '));
  root.append(shapes, seats);
  return root;
}
