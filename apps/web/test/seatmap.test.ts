import { describe, expect, it, vi } from 'vitest';
import { SeatPicker, seatPositions, type SeatMapData } from '../src/seatmap.js';

const SVG = 'http://www.w3.org/2000/svg';

function data(over: Partial<SeatMapData> = {}): SeatMapData {
  return {
    viewBox: [0, 0, 400, 300],
    sections: [{ id: 'sec-a', code: 'A', name: 'Khu A', geometry: 'M0 0 L200 0 L200 100 Z', color: '#d97706' }],
    seats: [
      { id: 's1', sectionId: 'sec-a', row: 'A', number: '1', x: 20, y: 20, ticketTypeId: 'vip', status: 'available' },
      { id: 's2', sectionId: 'sec-a', row: 'A', number: '2', x: 40, y: 20, ticketTypeId: 'vip', status: 'available' },
      { id: 's3', sectionId: 'sec-a', row: 'A', number: '3', x: 60, y: 20, ticketTypeId: 'vip', status: 'available' },
      { id: 's4', sectionId: 'sec-a', row: 'B', number: '1', x: 20, y: 40, ticketTypeId: 'vip', status: 'unavailable' },
    ],
    ...over,
  };
}

function picker(max = 2, d = data()) {
  const onChange = vi.fn();
  const onLimit = vi.fn();
  const p = new SeatPicker(document, { max, onChange, onLimit });
  const svg = p.render(d);
  document.body.replaceChildren(svg);
  const seat = (id: string) => svg.querySelector<SVGElement>(`[data-seat="${id}"]`)!;
  return { p, svg, seat, onChange, onLimit };
}

describe('seat map (SVG, built with createElementNS / setAttribute / textContent)', () => {
  it('draws the viewBox, the sections and every seat with an accessible name', () => {
    const { svg, seat } = picker();
    expect(svg.namespaceURI).toBe(SVG);
    expect(svg.getAttribute('viewBox')).toBe('0 0 400 300');
    const sec = svg.querySelector('[data-section="sec-a"]')!;
    expect(sec.getAttribute('role')).toBe('group');
    expect(sec.getAttribute('aria-label')).toBe('Khu A');
    expect(svg.querySelector('path.sec-shape')!.getAttribute('d')).toBe('M0 0 L200 0 L200 100 Z');
    expect(svg.querySelector('path.sec-shape')!.getAttribute('fill')).toBe('#d97706');
    expect(svg.querySelectorAll('[data-seat]')).toHaveLength(4);
    const s3 = seat('s3');
    expect(s3.getAttribute('aria-label')).toBe('Hàng A ghế 3');
    expect(s3.getAttribute('role')).toBe('button');
    expect(s3.getAttribute('tabindex')).toBe('0');
    expect(s3.getAttribute('aria-pressed')).toBe('false');
    expect(s3.querySelector('circle')!.getAttribute('cx')).toBe('60');
    expect(seat('s4').getAttribute('aria-disabled')).toBe('true');
    expect(seat('s4').hasAttribute('tabindex')).toBe(false);
  });

  it('labels are text, never markup', () => {
    const evil = data({
      sections: [{ id: 'sec-a', code: 'A', name: '<img src=x onerror=alert(1)>', geometry: 'M0 0 Z" onload="x', color: 'red;}' }],
      seats: [{ id: 's1', sectionId: 'sec-a', row: '<b>A</b>', number: '1', x: 1, y: 1, ticketTypeId: null, status: 'available' }],
    });
    const { svg, seat } = picker(2, evil);
    expect(svg.querySelector('img')).toBeNull();
    expect(svg.querySelector('b')).toBeNull();
    expect(seat('s1').getAttribute('aria-label')).toBe('Hàng <b>A</b> ghế 1');
    // invalid geometry / colour from the api are dropped, not passed through
    expect(svg.querySelector('path.sec-shape')).toBeNull();
    expect(svg.querySelector('[fill="red;}"]')).toBeNull();
  });

  it('click and Enter / Space toggle, aria-pressed follows, the limit is enforced', () => {
    const { p, seat, onChange, onLimit } = picker(2);
    seat('s1').dispatchEvent(new MouseEvent('click', { bubbles: true }));
    expect(seat('s1').getAttribute('aria-pressed')).toBe('true');
    expect(onChange).toHaveBeenLastCalledWith(['s1']);
    seat('s2').dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    seat('s3').dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    expect(p.selected()).toEqual(['s1', 's2']); // max 2
    expect(onLimit).toHaveBeenCalledTimes(1);
    expect(seat('s3').getAttribute('aria-pressed')).toBe('false');
    seat('s1').dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    expect(p.selected()).toEqual(['s2']);
    // unavailable seats do nothing
    seat('s4').dispatchEvent(new MouseEvent('click', { bubbles: true }));
    expect(p.selected()).toEqual(['s2']);
  });

  it('SEAT_UNAVAILABLE: marks those seats taken, deselects them, keeps the rest', () => {
    const { p, seat, onChange } = picker(3);
    for (const id of ['s1', 's2', 's3']) p.toggle(id);
    p.markUnavailable(['s2', 'nope']);
    expect(p.selected()).toEqual(['s1', 's3']);
    expect(onChange).toHaveBeenLastCalledWith(['s1', 's3']);
    expect(seat('s2').getAttribute('aria-disabled')).toBe('true');
    expect(seat('s2').getAttribute('aria-pressed')).toBe('false');
    expect(seat('s2').classList.contains('taken')).toBe(true);
    expect(() => p.toggle('s2')).not.toThrow();
    expect(p.selected()).toEqual(['s1', 's3']);
  });

  it('a reload keeps the selection of seats still available and drops the others', () => {
    const { p, svg } = picker(3);
    p.toggle('s1');
    p.toggle('s2');
    const d = data();
    d.seats[1]!.status = 'unavailable';
    const fresh = p.render(d);
    expect(fresh).not.toBe(svg);
    expect(p.selected()).toEqual(['s1']);
    expect(fresh.querySelector('[data-seat="s1"]')!.getAttribute('aria-pressed')).toBe('true');
  });

  it('a full reload clears the "just taken" marks (the server status decides)', () => {
    const { p } = picker(3);
    p.markUnavailable(['s2']);
    const fresh = p.render(data()); // s2 is available again in this answer
    const s2 = fresh.querySelector('[data-seat="s2"]')!;
    expect(s2.classList.contains('taken')).toBe(false);
    expect(s2.getAttribute('aria-disabled')).toBeNull();
    p.toggle('s2');
    expect(p.selected()).toEqual(['s2']);
  });

  it('mount keeps keyboard focus on the same seat across a redraw', () => {
    const box = document.createElement('div');
    document.body.replaceChildren(box);
    const p = new SeatPicker(document, { max: 2, onChange: () => {}, onLimit: () => {} });
    p.mount(box, data());
    box.querySelector<SVGGElement>('[data-seat="s3"]')!.focus();
    expect(document.activeElement?.getAttribute('data-seat')).toBe('s3');
    p.mount(box, data());
    expect(document.activeElement?.getAttribute('data-seat')).toBe('s3');
    expect(box.querySelectorAll('svg')).toHaveLength(1);
  });

  it('the limit can depend on the rest of the order (GA tickets count too)', () => {
    let room = 1;
    const onLimit = vi.fn();
    const p = new SeatPicker(document, { max: () => room, onChange: () => {}, onLimit });
    p.render(data());
    p.toggle('s1');
    p.toggle('s2');
    expect(p.selected()).toEqual(['s1']);
    expect(onLimit).toHaveBeenCalledTimes(1);
    room = 2;
    p.toggle('s2');
    expect(p.selected()).toEqual(['s1', 's2']);
  });

  it('uses the label option for the accessible name (i18n)', () => {
    const p = new SeatPicker(document, { max: 2, onChange: () => {}, onLimit: () => {}, label: (s) => `Row ${s.row} seat ${s.number}` });
    expect(p.render(data()).querySelector('[data-seat="s1"]')!.getAttribute('aria-label')).toBe('Row A seat 1');
  });

  it('seats of a ticket type not on sale are not selectable', () => {
    const p = new SeatPicker(document, { max: 2, onChange: () => {}, onLimit: () => {}, selectable: (s) => s.ticketTypeId !== 'vip' });
    const svg = p.render(data());
    expect(svg.querySelector('[data-seat="s1"]')!.getAttribute('aria-disabled')).toBe('true');
    p.toggle('s1');
    expect(p.selected()).toEqual([]);
  });
});

describe('seat positions', () => {
  it('uses x / y when every seat has them', () => {
    const pos = seatPositions(data());
    expect(pos.points.get('s2')).toEqual({ x: 40, y: 20 });
    expect(pos.viewBox).toEqual([0, 0, 400, 300]);
  });

  it('without coordinates: a grid by section, row and seat number', () => {
    const d = data({
      viewBox: [],
      sections: [{ id: 'a', code: 'A', name: 'A', geometry: null, color: null }, { id: 'b', code: 'B', name: 'B', geometry: null, color: null }],
      seats: [
        { id: 'b1', sectionId: 'b', row: 'A', number: '1', x: null, y: null, ticketTypeId: null, status: 'available' },
        { id: 'a10', sectionId: 'a', row: 'A', number: '10', x: null, y: null, ticketTypeId: null, status: 'available' },
        { id: 'a2', sectionId: 'a', row: 'A', number: '2', x: null, y: null, ticketTypeId: null, status: 'available' },
        { id: 'aB1', sectionId: 'a', row: 'B', number: '1', x: null, y: null, ticketTypeId: null, status: 'available' },
      ],
    });
    const pos = seatPositions(d);
    const p = (id: string) => pos.points.get(id)!;
    expect(p('a2').y).toBe(p('a10').y); // same row
    expect(p('a2').x).toBeLessThan(p('a10').x); // numeric order, not "10" < "2"
    expect(p('aB1').y).toBeGreaterThan(p('a2').y); // next row below
    expect(p('b1').y).toBeGreaterThan(p('aB1').y); // next section below
    const [minX, minY, w, h] = pos.viewBox;
    for (const id of ['a2', 'a10', 'aB1', 'b1']) {
      expect(p(id).x).toBeGreaterThan(minX!);
      expect(p(id).x).toBeLessThan(minX! + w!);
      expect(p(id).y).toBeGreaterThan(minY!);
      expect(p(id).y).toBeLessThan(minY! + h!);
    }
  });
});

describe('live seat statuses (updateStatuses: a seat someone else just took)', () => {
  const statuses = (over: Record<string, string>) => data().seats.map((s) => ({ ...s, status: over[s.id] ?? s.status }));

  it('a seat taken meanwhile turns off in place; a chosen one is dropped and returned', () => {
    const { p, svg, seat, onChange } = picker();
    p.toggle('s1');
    p.toggle('s2');
    const node = seat('s3');
    onChange.mockClear();
    const lost = p.updateStatuses(statuses({ s1: 'unavailable', s3: 'unavailable' }));
    expect(lost!.map((s) => s.id)).toEqual(['s1']);
    expect(p.selected()).toEqual(['s2']);
    expect(seat('s1').getAttribute('class')).toBe('seat off');
    expect(seat('s1').getAttribute('aria-disabled')).toBe('true');
    expect(seat('s3').getAttribute('class')).toBe('seat off');
    expect(seat('s3')).toBe(node); // repainted, not redrawn
    expect(svg.isConnected).toBe(true);
    expect(onChange).toHaveBeenCalledWith(['s2']);
    p.toggle('s3'); // cannot be chosen any more
    expect(p.selected()).toEqual(['s2']);
  });

  it('a seat freed meanwhile (hold expired) can be chosen again', () => {
    const { p, seat, onChange } = picker();
    expect(p.updateStatuses(statuses({ s4: 'available' }))).toEqual([]);
    expect(onChange).not.toHaveBeenCalled(); // nothing chosen changed
    expect(seat('s4').getAttribute('class')).toBe('seat free');
    p.toggle('s4');
    expect(p.selected()).toEqual(['s4']);
  });

  it('a "just taken" mark stays until the server says the seat is free again', () => {
    const { p, seat } = picker();
    p.markUnavailable(['s2']);
    p.updateStatuses(statuses({ s2: 'unavailable' }));
    expect(seat('s2').getAttribute('class')).toContain('taken');
    p.updateStatuses(statuses({}));
    expect(seat('s2').getAttribute('class')).toBe('seat free');
  });

  it('a different seat map (re-made seats) answers null: the caller redraws', () => {
    const { p } = picker();
    expect(p.updateStatuses([...data().seats, { id: 's9', sectionId: 'sec-a', row: 'C', number: '1', x: 0, y: 0, ticketTypeId: 'vip', status: 'available' }])).toBeNull();
    expect(p.updateStatuses(data().seats.slice(1))).toBeNull();
  });
});
