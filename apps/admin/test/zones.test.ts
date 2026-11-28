import { describe, expect, it } from 'vitest';
import { pathBox } from '../src/pathbox.js';
import { readiness } from '../src/readiness.js';
import { countsText, seatMapPreview, type SeatMapJson } from '../src/seatmap.js';
import { sectionMap } from '../src/sectionmap.js';
import { hasSeatMap, seatMapSummary } from '../src/venues.js';

describe('zones (standing areas sold by quantity) in the backoffice', () => {
  it('a venue has a map with seats, zones or both', () => {
    expect(hasSeatMap({ id: 'v', name: 'x', seats: 0, sections: 0, zones: 12 })).toBe(true);
    expect(seatMapSummary({ id: 'v', name: 'x', seats: 0, sections: 0, zones: 12 })).toBe('sơ đồ 12 khu đứng');
    expect(seatMapSummary({ id: 'v', name: 'x', seats: 272, sections: 3, zones: 2 })).toBe('sơ đồ 272 ghế, 3 khu + 2 khu đứng');
    expect(seatMapSummary({ id: 'v', name: 'x', seats: 272, sections: 3, zones: 0 })).toBe('sơ đồ 272 ghế, 3 khu');
  });
  it('import counts say seats and zones', () => {
    expect(countsText({ sections: 12, seats: 0, zones: 12 })).toBe('12 khu đứng');
    expect(countsText({ sections: 3, seats: 272 })).toBe('3 khu, 272 ghế');
    expect(countsText({ sections: 5, seats: 272, zones: 2 })).toBe('3 khu, 272 ghế, 2 khu đứng');
  });
  it('pathBox', () => {
    expect(pathBox('M80 390H310V610H80Z')).toEqual({ x: 80, y: 390, w: 230, h: 220 });
  });
  it('readiness: every zone needs its ticket type', () => {
    const base = { coverMediaId: 'm', saleOpensAt: 'x' };
    const sections = [{ seats: 0, assigned: 0, code: 'A1', zone: true }, { seats: 0, assigned: 0, code: 'A2', zone: true }];
    let r = readiness({ ...base, shows: [{ status: 'SCHEDULED', sections, ticketTypes: [{ mode: 'GA', status: 'ACTIVE', zoneCode: 'A1' }] }] });
    const z = r.find((i) => i.key === 'zones')!;
    expect(z.done).toBe(false);
    expect(z.hint).toContain('còn 1 khu');
    expect(r.some((i) => i.key === 'seats')).toBe(false); // zones are not seats
    r = readiness({ ...base, shows: [{ status: 'SCHEDULED', sections, ticketTypes: [
      { mode: 'GA', status: 'ACTIVE', zoneCode: 'A1' }, { mode: 'GA', status: 'ACTIVE', zoneCode: 'A2' }] }] });
    expect(r.find((i) => i.key === 'zones')!.done).toBe(true);
    expect(r.every((i) => i.done)).toBe(true);
  });
  it('preview: a zone-only map draws named areas and gets a view box', () => {
    const map: SeatMapJson = { format: 'seatmap/v1', sections: [
      { code: 'A1', name: 'Zone A1', priority: 0, sortOrder: 0, geometry: 'M100 100H300V200H100Z', color: '#cdd9e3', zone: true },
    ] };
    const svg = seatMapPreview(map);
    expect(svg.querySelector('[data-zone="A1"] text')!.textContent).toBe('Zone A1');
    expect(svg.getAttribute('viewBox')).not.toContain('Infinity');
  });
  it('section map: a zone is drawn with its ticket type, not a button', () => {
    const { el } = sectionMap([
      { code: 'A1', name: 'Zone A1', color: '#cdd9e3', geometry: 'M0 0H10V10H0Z', seats: 0, assigned: 0, ticketTypes: [], zone: true },
      { code: 'S', name: 'Khu ghế', color: '#999999', geometry: 'M20 0H30V10H20Z', seats: 4, assigned: 0, ticketTypes: [] },
    ], [0, 0, 40, 20], () => false, () => {}, (c) => (c === 'A1' ? 'A1 · 3.700.000 ₫' : ''));
    const z = el.querySelector('[data-zone="A1"]')!;
    expect(z.getAttribute('role')).toBeNull();
    expect(z.querySelector('text')!.textContent).toBe('Zone A1 · A1 · 3.700.000 ₫');
    expect(el.querySelector('[data-section="S"]')!.getAttribute('role')).toBe('button');
  });
});
