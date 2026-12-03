import { describe, expect, it } from 'vitest';
import { availabilityMap, hot, upcoming, type ListedEvent } from '../src/event-picks.js';

const NOW = Date.parse('2026-12-03T10:00:00Z');
const day = (n: number) => new Date(NOW + n * 86_400_000).toISOString();
const ev = (slug: string, o: Partial<ListedEvent> = {}): ListedEvent => ({
  slug, title: slug, status: 'ON_SALE', saleOpensAt: day(-30), firstShowAt: day(60), minPrice: 100_000, ...o,
});

describe('Sắp diễn ra', () => {
  it('lists shows in the next 30 days, nearest first, any listed status', () => {
    const items = [
      ev('far', { firstShowAt: day(45) }),
      ev('b', { firstShowAt: day(10) }),
      ev('a', { firstShowAt: day(2), status: 'PUBLISHED' }),
      ev('gone', { firstShowAt: day(-1) }),
      ev('sold', { firstShowAt: day(5), status: 'SOLD_OUT' }),
      ev('draft', { firstShowAt: day(3), status: 'DRAFT' }),
      ev('undated', { firstShowAt: null }),
    ];
    expect(upcoming(items, NOW).map((e) => e.slug)).toEqual(['a', 'sold', 'b']);
  });
  it('keeps at most `max`; same instant → by title', () => {
    const items = [ev('z', { firstShowAt: day(1) }), ev('y', { firstShowAt: day(1) }), ev('x', { firstShowAt: day(3) })];
    expect(upcoming(items, NOW, 30, 2).map((e) => e.slug)).toEqual(['y', 'z']);
  });
  it('leaves out what the hot rail already shows', () => {
    const items = [ev('a', { firstShowAt: day(1) }), ev('b', { firstShowAt: day(2) })];
    expect(upcoming(items, NOW, 30, 8, new Set(['a'])).map((e) => e.slug)).toEqual(['b']);
  });
});

describe('Sự kiện hot', () => {
  it('LOW availability beats a fresh sale, which beats a near show; nothing scored is left out', () => {
    const items = [
      ev('quiet'), // opened a month ago, show in 60 days: score 0
      ev('soon', { firstShowAt: day(7) }), // +1
      ev('fresh', { saleOpensAt: day(-1) }), // +2
      ev('low'), // +3 from the waiting room
      ev('low-soon', { firstShowAt: day(9) }), // +3 +1
    ];
    const avail = availabilityMap([{ slug: 'low', status: 'LOW' }, { slug: 'low-soon', status: 'LOW' }, { slug: 'quiet', status: 'AVAILABLE' }]);
    const picks = hot(items, avail, NOW);
    expect(picks.map((p) => [p.event.slug, p.score, p.reason])).toEqual([
      ['low-soon', 4, 'low'], ['low', 3, 'low'], ['fresh', 2, 'new'], ['soon', 1, 'soon'],
    ]);
  });
  it('only events on sale whose first show is still ahead', () => {
    const items = [
      ev('sold', { status: 'SOLD_OUT', saleOpensAt: day(-1) }),
      ev('later', { status: 'PUBLISHED', saleOpensAt: day(2) }),
      ev('past', { saleOpensAt: day(-1), firstShowAt: day(-1) }),
      ev('ok', { saleOpensAt: day(-2) }),
    ];
    expect(hot(items, new Map(), NOW).map((p) => p.event.slug)).toEqual(['ok']);
  });
  it('a sale that opens in the future is not "new"', () => {
    expect(hot([ev('x', { saleOpensAt: day(1) })], new Map(), NOW)).toEqual([]);
  });
  it('ties go to the nearest show and the list is capped', () => {
    const items = [ev('b', { saleOpensAt: day(-1), firstShowAt: day(50) }), ev('a', { saleOpensAt: day(-1), firstShowAt: day(40) }), ev('c', { saleOpensAt: day(-1) })];
    expect(hot(items, new Map(), NOW, 2).map((p) => p.event.slug)).toEqual(['a', 'b']);
  });
});

describe('availabilityMap', () => {
  it('reads the waiting room status events, skipping anything else', () => {
    const m = availabilityMap([{ slug: 'a', status: 'LOW' }, { slug: 'b', status: 'WHAT' }, null, 'x', { status: 'LOW' }]);
    expect([...m]).toEqual([['a', 'LOW']]);
    expect(availabilityMap(undefined).size).toBe(0);
  });
});
