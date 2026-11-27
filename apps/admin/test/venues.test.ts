import { describe, expect, it } from 'vitest';
import { PROVINCES, hasSeatMap, provinceName, venueLabel } from '../src/venues.js';

describe('venues: which seat map comes with a venue', () => {
  it('labels venues with their seat map, or as standing only', () => {
    expect(venueLabel({ id: 'v', name: 'Nhà hát Hoà Bình', seats: 272, sections: 3 })).toBe('Nhà hát Hoà Bình · sơ đồ 272 ghế, 3 khu');
    expect(venueLabel({ id: 'v', name: 'Sân vận động', seats: 0, sections: 0 })).toBe('Sân vận động · không sơ đồ (vé đứng)');
    expect(venueLabel({ id: 'v', name: 'Cũ' })).toBe('Cũ · không sơ đồ (vé đứng)'); // an api without counts
  });
  it('has a seat map only with live seats', () => {
    expect(hasSeatMap({ id: 'v', name: 'x', seats: 1, sections: 1 })).toBe(true);
    expect(hasSeatMap({ id: 'v', name: 'x', seats: 0 })).toBe(false);
    expect(hasSeatMap(undefined)).toBe(false);
  });
  it('names provinces by their two-digit code', () => {
    expect(provinceName('79')).toBe('TP. Hồ Chí Minh');
    expect(provinceName('99')).toBe('Mã 99');
    expect(provinceName(undefined)).toBe('—');
    for (const [c] of PROVINCES) expect(c).toMatch(/^[0-9]{2}$/);
  });
});
