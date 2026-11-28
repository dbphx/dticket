import { describe, expect, it, vi } from 'vitest';
import type { CatalogTicketType } from '../src/checkout-model.js';
import { pathBox, ZoneMap, zoneOpen, zonesOf, zoneTypes, type MapData } from '../src/zonemap.js';

const tt = (id: string, zoneCode: string | null, available: number | null = 10, onSale = true): CatalogTicketType =>
  ({ id, code: id.toUpperCase(), name: id, mode: 'GA', onSale, price: 3_700_000, available, zoneCode });

const data = (): MapData => ({
  viewBox: [0, 0, 1200, 620],
  sections: [
    { id: 's-a1', code: 'A1', name: 'Zone A1', geometry: 'M100 100H300V200H100Z', color: '#cdd9e3', zone: true },
    { id: 's-a2', code: 'A2', name: 'Zone A2', geometry: 'M400 100H600V200H400Z', color: '#cdd9e3', zone: true },
    { id: 's-b1', code: 'B1', name: 'Zone B1', geometry: 'M100 300H300V400H100Z', color: '#e6dcc4', zone: true }, // no ticket type
    { id: 's-v', code: 'V', name: 'Khu ghế', geometry: 'M700 100H900V300H700Z', color: '#999999' }, // seated
  ],
});

function draw(types = [tt('a1', 'A1'), tt('a2', 'A2', 0)]) {
  const onSelect = vi.fn();
  const m = new ZoneMap(document, {
    onSelect, label: (z) => `Khu ${z.name}`, price: () => '3.700.000 ₫', closedText: () => 'Hết vé',
  });
  const svg = m.render(data(), types);
  document.body.replaceChildren(svg);
  const zone = (code: string) => svg.querySelector<SVGGElement>(`[data-zone="${code}"]`)!;
  return { m, svg, zone, onSelect };
}

describe('zones: pairing areas with ticket types', () => {
  it('zone tickets are GA types with a zone code; a zone needs its ticket type', () => {
    const types = [tt('a1', 'A1'), tt('ga', null), { ...tt('seat', 'X'), mode: 'SEATED' }];
    expect(zoneTypes(types).map((x) => x.id)).toEqual(['a1']);
    expect(zonesOf(data(), types).map((z) => z.code)).toEqual(['A1']);
  });
  it('open: on sale with tickets left', () => {
    expect(zoneOpen(tt('x', 'A1', 3))).toBe(true);
    expect(zoneOpen(tt('x', 'A1', 0))).toBe(false);
    expect(zoneOpen(tt('x', 'A1', 3, false))).toBe(false);
  });
  it('pathBox: the box of absolute and relative paths', () => {
    expect(pathBox('M100 100H300V200H100Z')).toEqual({ x: 100, y: 100, w: 200, h: 100 });
    expect(pathBox('m10 10 l20 0 l0 30 z')).toEqual({ x: 10, y: 10, w: 20, h: 30 });
    expect(pathBox('M0 0 L50 0 L50 -20 Z')).toEqual({ x: 0, y: -20, w: 50, h: 20 });
    expect(pathBox('Z')).toBeNull();
  });
});

describe('zone map (SVG, createElementNS / textContent)', () => {
  it('draws every area; zones with a ticket type are buttons with a name and a price', () => {
    const { svg, zone } = draw();
    expect(svg.getAttribute('viewBox')).toBe('0 0 1200 620');
    expect(svg.querySelectorAll('path')).toHaveLength(4);
    expect(svg.querySelectorAll('[data-zone]')).toHaveLength(2);
    const a1 = zone('A1');
    expect(a1.getAttribute('role')).toBe('button');
    expect(a1.getAttribute('tabindex')).toBe('0');
    expect(a1.getAttribute('aria-label')).toBe('Khu Zone A1');
    expect(a1.querySelector('text.zname')!.textContent).toBe('Zone A1');
    expect(a1.querySelector('text.zprice')!.textContent).toBe('3.700.000 ₫');
    expect(a1.querySelector('path')!.getAttribute('fill')).toBe('#cdd9e3');
    expect(svg.innerHTML).not.toContain('style=');
  });
  it('a sold-out zone is grey, says so and cannot be chosen', () => {
    const { m, zone, onSelect } = draw();
    const a2 = zone('A2');
    expect(a2.getAttribute('class')).toContain('off');
    expect(a2.getAttribute('aria-disabled')).toBe('true');
    expect(a2.hasAttribute('tabindex')).toBe(false);
    expect(a2.querySelector('text.zprice')!.textContent).toBe('Hết vé');
    a2.dispatchEvent(new MouseEvent('click', { bubbles: true }));
    expect(onSelect).not.toHaveBeenCalled();
    expect(m.selected()).toBeNull();
  });
  it('click, Enter or Space chooses a zone; choosing another switches', () => {
    const types = [tt('a1', 'A1'), tt('a2', 'A2')];
    const { m, zone, onSelect } = draw(types);
    zone('A1').dispatchEvent(new MouseEvent('click', { bubbles: true }));
    expect(m.selected()).toBe('A1');
    expect(onSelect).toHaveBeenLastCalledWith('A1');
    expect(zone('A1').getAttribute('aria-pressed')).toBe('true');
    zone('A2').dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    expect(m.selected()).toBe('A2');
    expect(zone('A1').getAttribute('aria-pressed')).toBe('false');
    zone('A1').dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    expect(m.selected()).toBe('A1');
  });
  it('new counts repaint in place; the chosen zone that sells out is unchosen', () => {
    const { m, zone } = draw([tt('a1', 'A1'), tt('a2', 'A2')]);
    const node = zone('A1');
    m.select('A1');
    m.update([tt('a1', 'A1', 0), tt('a2', 'A2', 4)]);
    expect(zone('A1')).toBe(node);
    expect(m.selected()).toBeNull();
    expect(zone('A1').getAttribute('class')).toContain('off');
    expect(zone('A2').getAttribute('class')).toContain('open');
  });
  it('texts are text: a name with markup stays text', () => {
    const d = data();
    d.sections[0]!.name = '<img src=x onerror=alert(1)>';
    const m = new ZoneMap(document, { onSelect: () => {}, label: () => '', price: () => '', closedText: () => '' });
    const svg = m.render(d, [tt('a1', 'A1')]);
    expect(svg.querySelector('img')).toBeNull();
    expect(svg.querySelector('[data-zone="A1"] text.zname')!.textContent).toBe('<img src=x onerror=alert(1)>');
  });
});
