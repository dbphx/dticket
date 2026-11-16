import { describe, expect, it } from 'vitest';
import { LiveAnnouncer } from '../src/ui.js';

describe('LiveAnnouncer (aria-live, ruling 8)', () => {
  it('throttles position updates to one per 30 s, but announces a state change at once', () => {
    let now = 0;
    const el = document.createElement('div');
    const live = new LiveAnnouncer(el, () => now);
    live.update('WAITING', 'Có 100 người trước bạn');
    expect(el.textContent).toBe('Có 100 người trước bạn');
    now = 3_000;
    live.update('WAITING', 'Có 90 người trước bạn');
    expect(el.textContent).toBe('Có 100 người trước bạn');
    now = 29_999;
    live.update('WAITING', 'Có 60 người trước bạn');
    expect(el.textContent).toBe('Có 100 người trước bạn');
    now = 30_000;
    live.update('WAITING', 'Có 55 người trước bạn');
    expect(el.textContent).toBe('Có 55 người trước bạn');
    now = 31_000;
    live.update('CALLED', 'Đến lượt bạn!');
    expect(el.textContent).toBe('Đến lượt bạn!');
  });

  it('does not announce every countdown tick', () => {
    let now = 0;
    const el = document.createElement('div');
    const live = new LiveAnnouncer(el, () => now);
    live.update('PREQUEUE', 'Còn 05:00 tới giờ mở bán');
    now = 60_000;
    live.update('PREQUEUE', 'Còn 04:00 tới giờ mở bán');
    expect(el.textContent).toBe('Còn 05:00 tới giờ mở bán');
  });
});
