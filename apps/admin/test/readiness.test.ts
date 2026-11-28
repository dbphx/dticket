import { describe, expect, it } from 'vitest';
import { codeFromName, readiness } from '../src/readiness.js';

const ga = { mode: 'GA' as const, status: 'ACTIVE' };
const seatedTT = { mode: 'SEATED' as const, status: 'ACTIVE' };

describe('readiness ("Chuẩn bị mở bán")', () => {
  it('an empty draft needs a cover, a show, ticket types and the sale time', () => {
    const r = readiness({ coverMediaId: null, saleOpensAt: null, shows: [] });
    expect(r.map((i) => [i.key, i.done])).toEqual([['cover', false], ['show', false], ['tickets', false], ['saleOpens', false]]);
    expect(r.map((i) => i.tab)).toEqual(['info', 'schedule', 'tickets', 'schedule']);
  });
  it('a GA event with everything set is ready (no seats item)', () => {
    const r = readiness({ coverMediaId: 'm', saleOpensAt: 'x', shows: [{ status: 'SCHEDULED', ticketTypes: [ga], sections: [] }] });
    expect(r.every((i) => i.done)).toBe(true);
    expect(r.some((i) => i.key === 'seats')).toBe(false);
  });
  it('seats: counts unpriced seats; a seated ticket type without seats asks to make them', () => {
    const base = { coverMediaId: 'm', saleOpensAt: 'x' };
    let seats = readiness({ ...base, shows: [{ status: 'SCHEDULED', ticketTypes: [seatedTT],
      sections: [{ seats: 64, assigned: 64 }, { seats: 160, assigned: 0 }] }] }).find((i) => i.key === 'seats')!;
    expect(seats.done).toBe(false);
    expect(seats.hint).toContain('Còn 160 ghế');
    expect(seats.tab).toBe('seats');
    seats = readiness({ ...base, shows: [{ status: 'SCHEDULED', ticketTypes: [seatedTT], sections: [] }] }).find((i) => i.key === 'seats')!;
    expect(seats.done).toBe(false);
    expect(seats.hint).toContain('chưa tạo ghế');
    seats = readiness({ ...base, shows: [{ status: 'SCHEDULED', ticketTypes: [seatedTT], sections: [{ seats: 10, assigned: 10 }] }] })
      .find((i) => i.key === 'seats')!;
    expect(seats.done).toBe(true);
  });
  it('cancelled shows do not count', () => {
    const r = readiness({ coverMediaId: 'm', saleOpensAt: 'x', shows: [{ status: 'CANCELLED', ticketTypes: [], sections: [] }] });
    expect(r.find((i) => i.key === 'show')!.done).toBe(false);
  });
});

describe('codeFromName', () => {
  it('makes a ticket code from a Vietnamese name', () => {
    expect(codeFromName('Ghế VIP')).toBe('GHE-VIP');
    expect(codeFromName('  Vé đứng – khu A ')).toBe('VE-DUNG-KHU-A');
    expect(codeFromName('Đặc biệt')).toBe('DAC-BIET');
    expect(codeFromName('!!!')).toBe('');
    expect(codeFromName('a'.repeat(30))).toHaveLength(20);
    expect(codeFromName('Hạng nhất siêu VIP 2026')).toMatch(/^[A-Z0-9_-]{1,20}$/);
    expect(codeFromName('Hạng nhất siêu VIP 2026')).not.toMatch(/-$/);
  });
});
