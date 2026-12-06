import { describe, expect, it } from 'vitest';
import { ServerClock } from '../src/clock.js';
import { EN, VI } from '../src/i18n.js';
import type { StatusJson, TicketView } from '../src/types.js';
import { GATE_OFF_NOTICE_MS, GateOffWatch, etaText, switchedOff, view } from '../src/view.js';

const NOW = Date.parse('2026-12-01T10:12:31.000+07:00');

function status(p: Partial<StatusJson> = {}): StatusJson {
  return {
    qid: 'main', ep: 7, gen: 3, state: 'ACTIVE', hardPause: false,
    serving: 18240, issued: 52311, advancePerSec: 88.4,
    opensAt: '2026-12-01T10:00:00+07:00', redeemWindowSec: 600,
    message: { vi: null, en: null }, events: [],
    updatedAt: new Date(NOW - 1000).toISOString(),
    ...p,
  };
}
const clockAt = (ms: number) => new ServerClock(() => ms);
const waiting = (seq: number): TicketView => ({ ticket: 't', seq, status: 'WAITING' });

describe('view() — an event queue scheduled, not open yet (GO-API-58)', () => {
  const ev = '0cd697ce-a6cf-4109-8730-15893c759195';
  const later = '2026-12-01T19:15:00+07:00';
  it('OFF for an event queue with opensAt to come → SCHEDULED, no redirect', () => {
    const vm = view(status({ qid: ev, state: 'OFF', opensAt: later }), null, clockAt(NOW));
    expect(vm.kind).toBe('SCHEDULED');
    expect(vm.redirect).toBe(false);
    expect(vm.canJoin).toBe(false);
    expect(vm.headline).toBe('Hàng chờ chưa mở. Mở lúc 19:15 01/12/2026.');
    const en = view(status({ qid: ev, state: 'OFF', opensAt: later }), null, clockAt(NOW), { strings: EN });
    expect(en.headline).toBe('The queue is not open yet. Opens at 01/12/2026, 19:15.');
  });
  it("main's own schedule, an opensAt already passed, or no opensAt → OFF as before", () => {
    expect(view(status({ qid: 'main', state: 'OFF', opensAt: later }), null, clockAt(NOW)).kind).toBe('OFF');
    expect(view(status({ qid: ev, state: 'OFF', opensAt: '2026-12-01T10:00:00+07:00' }), null, clockAt(NOW)).kind).toBe('OFF');
    expect(view(status({ qid: ev, state: 'OFF', opensAt: null }), null, clockAt(NOW)).kind).toBe('OFF');
  });
});

describe('view()', () => {
  it('OFF → redirect immediately (Review#4)', () => {
    const vm = view(status({ state: 'OFF', gen: null, opensAt: null }), null, clockAt(NOW));
    expect(vm.kind).toBe('OFF');
    expect(vm.redirect).toBe(true);
  });

  it('PREQUEUE without a ticket: countdown, join button and the fairness note', () => {
    const opens = NOW + 4 * 60_000 + 5_000;
    const vm = view(status({ state: 'PREQUEUE', opensAt: new Date(opens).toISOString() }), null, clockAt(NOW));
    expect(vm.kind).toBe('PREQUEUE');
    expect(vm.headline).toBe('Còn 04:05 tới giờ mở bán');
    expect(vm.canJoin).toBe(true);
    expect(vm.note).toBe('Vào sớm không có lợi thế — mọi người vào trước giờ mở được xếp ngẫu nhiên');
  });

  it('PREQUEUE with a PRE ticket: still the countdown, no join button, can leave', () => {
    const opens = NOW + 65_000;
    const vm = view(status({ state: 'PREQUEUE', opensAt: new Date(opens).toISOString() }),
      { ticket: 't', seq: null, status: 'PRE' }, clockAt(NOW));
    expect(vm.kind).toBe('PREQUEUE');
    expect(vm.headline).toBe('Còn 01:05 tới giờ mở bán');
    expect(vm.canJoin).toBe(false);
    expect(vm.canLeave).toBe(true);
  });

  it('PREQUEUE past opensAt shows 00:00, never a negative countdown', () => {
    const vm = view(status({ state: 'PREQUEUE', opensAt: new Date(NOW - 5000).toISOString() }), null, clockAt(NOW));
    expect(vm.headline).toBe('Còn 00:00 tới giờ mở bán');
  });

  it('OPENING → "Đang xếp thứ tự…"; also ACTIVE while a PRE ticket has no number yet', () => {
    expect(view(status({ state: 'OPENING' }), { ticket: 't', seq: null, status: 'PRE' }, clockAt(NOW)).headline)
      .toBe('Đang xếp thứ tự…');
    const vm = view(status({ state: 'ACTIVE' }), { ticket: 't', seq: null, status: 'PRE' }, clockAt(NOW));
    expect(vm.kind).toBe('OPENING');
  });

  it('WAITING: position = seq − serving, ETA as a rounded range, progress', () => {
    // 265 ahead at 1/s ≈ 4.4 min
    const vm = view(status({ serving: 1000, advancePerSec: 1 }), waiting(1265), clockAt(NOW));
    expect(vm.kind).toBe('WAITING');
    expect(vm.position).toBe(265);
    expect(vm.eta).toBe('khoảng 4–6 phút');
    expect(vm.progress).toBeCloseTo(1000 / 1265, 5);
    expect(vm.canLeave).toBe(true);
  });

  it('ETA texts', () => {
    expect(etaText(30, 1, VI)).toBe('dưới 1 phút');
    expect(etaText(180, 1, VI)).toBe('khoảng 3–4 phút');
    expect(etaText(100, 0, VI)).toBeNull();
    expect(etaText(180, 1, EN)).toBe('about 3–4 min');
  });

  it('CALLED when seq ≤ serving', () => {
    const vm = view(status({ serving: 500 }), waiting(500), clockAt(NOW));
    expect(vm.kind).toBe('CALLED');
    expect(vm.headline).toBe('Đến lượt bạn!');
  });

  it('ADMITTED ticket → redirect', () => {
    const vm = view(status(), { ticket: 't', seq: 3, status: 'ADMITTED' }, clockAt(NOW));
    expect(vm.kind).toBe('ADMITTED');
    expect(vm.redirect).toBe(true);
  });

  it('PAUSED keeps the position', () => {
    const vm = view(status({ state: 'PAUSED', serving: 10 }), waiting(30), clockAt(NOW));
    expect(vm.kind).toBe('PAUSED');
    expect(vm.position).toBe(20);
  });

  it('the queue\'s own hard pause (ACTIVE + hardPause): a calm "technical issue, resumes by itself" (GO-API-136)', () => {
    const vm = view(status({ state: 'ACTIVE', hardPause: true, serving: 10 }), waiting(30), clockAt(NOW));
    expect(vm.kind).toBe('PAUSED');
    expect(vm.position).toBe(20);
    expect(vm.detail).toBe('Hàng chờ tạm dừng do sự cố kỹ thuật, sẽ tự tiếp tục — bạn không mất chỗ.');
    expect(vm.detail).not.toMatch(/postgres|redis/i);
    // the organiser's pause (state PAUSED, hard or not) keeps its own words
    expect(view(status({ state: 'PAUSED', hardPause: true, serving: 10 }), waiting(30), clockAt(NOW)).detail)
      .toBe('Ban tổ chức đang tạm dừng. Bạn vẫn giữ nguyên vị trí.');
  });

  it('DRAINING without a ticket: closed to new joins; with a ticket: still waiting', () => {
    const closed = view(status({ state: 'DRAINING' }), null, clockAt(NOW));
    expect(closed.kind).toBe('DRAINING');
    expect(closed.canJoin).toBe(false);
    expect(view(status({ state: 'DRAINING', serving: 1 }), waiting(5), clockAt(NOW)).kind).toBe('WAITING');
  });

  it('RECOVERING state, a failed poll, or updatedAt older than 15 s → "Đang kết nối lại…"', () => {
    expect(view(status({ state: 'RECOVERING' }), waiting(5), clockAt(NOW)).headline).toBe('Đang kết nối lại…');
    expect(view(status(), waiting(99_999), clockAt(NOW), { pollFailed: true }).kind).toBe('RECOVERING');
    const old = status({ updatedAt: new Date(NOW - 15_001).toISOString() });
    expect(view(old, waiting(99_999), clockAt(NOW)).kind).toBe('RECOVERING');
    const fresh = status({ updatedAt: new Date(NOW - 14_000).toISOString() });
    expect(view(fresh, waiting(99_999), clockAt(NOW)).kind).toBe('WAITING');
  });

  it('no status yet → RECOVERING (connecting), not OFF', () => {
    expect(view(null, null, clockAt(NOW)).kind).toBe('RECOVERING');
  });

  it('REVOKED and EXPIRED (rejoin button)', () => {
    expect(view(status(), { ticket: 't', seq: 3, status: 'REVOKED' }, clockAt(NOW)).kind).toBe('REVOKED');
    for (const s of ['EXPIRED', 'USED_UP'] as const) {
      const vm = view(status(), { ticket: 't', seq: 3, status: s }, clockAt(NOW));
      expect(vm.kind).toBe('EXPIRED');
      expect(vm.canJoin).toBe(true);
    }
    expect(view(status(), { ticket: 't', seq: 3, status: 'EXPIRED' }, clockAt(NOW)).headline).toBe('Lượt của bạn đã hết hạn.');
  });

  it('USED_UP (paid, or the turn given back / over): a neutral "turn finished, join again", not an error', () => {
    const vm = view(status(), { ticket: 't', seq: 3, status: 'USED_UP' }, clockAt(NOW));
    expect(vm.headline).toBe('Lượt mua của bạn đã kết thúc.');
    expect(vm.detail).toBe('Xếp hàng lại để mua tiếp.');
    const en = view(status(), { ticket: 't', seq: 3, status: 'USED_UP' }, clockAt(NOW), { strings: EN });
    expect(en.headline).toBe('Your turn is over.');
    expect(en.detail).toBe('Join the queue again to buy more.');
  });

  it('ACTIVE without a ticket → join button', () => {
    const vm = view(status(), null, clockAt(NOW));
    expect(vm.kind).toBe('JOIN');
    expect(vm.canJoin).toBe(true);
  });

  it('message.vi and SOLD_OUT badges', () => {
    const vm = view(status({
      message: { vi: 'Hạng GA đã hết vé.', en: 'GA is sold out.' },
      events: [
        { eventId: 'a', slug: 'a', title: 'Đêm nhạc A', status: 'SOLD_OUT' },
        { eventId: 'b', slug: 'b', title: 'Đêm nhạc B', status: 'AVAILABLE' },
      ],
    }), waiting(99_999), clockAt(NOW));
    expect(vm.message).toBe('Hạng GA đã hết vé.');
    expect(vm.events).toEqual([
      { title: 'Đêm nhạc A', badge: 'Hết vé', soldOut: true },
      { title: 'Đêm nhạc B', badge: null, soldOut: false },
    ]);
  });

  it("an event's own queue lists only that event", () => {
    const vm = view(status({
      qid: 'b',
      events: [
        { eventId: 'a', slug: 'a', title: 'Đêm nhạc A', status: 'SOLD_OUT' },
        { eventId: 'b', slug: 'b', title: 'Đêm nhạc B', status: 'LOW' },
      ],
    }), waiting(99_999), clockAt(NOW));
    expect(vm.events).toEqual([{ title: 'Đêm nhạc B', badge: 'Sắp hết', soldOut: false }]);
  });

  it('English strings and message.en when the language is English', () => {
    const vm = view(status({ message: { vi: 'vi', en: 'en' } }), waiting(500), clockAt(NOW), { strings: EN });
    expect(vm.headline).toBe("It's your turn!");
    expect(vm.message).toBe('en');
  });
});

describe('switchedOff() — the event\'s waiting room switched off while waiting (GO-API-75)', () => {
  const ev = '0b8f1c2e-6a3d-4f5e-9c7b-1a2b3c4d5e6f';
  const off = () => view(status({ qid: ev, state: 'OFF', opensAt: null }), null, clockAt(NOW));
  it('a page that saw the queue live says so before going to the checkout', () => {
    const vm = switchedOff(off(), true);
    expect(vm.kind).toBe('OFF');
    expect(vm.redirect).toBe(true);
    expect(vm.headline).toBe('Phòng chờ đã tắt — bạn có thể mua ngay.');
    expect(switchedOff(off(), true, EN).headline).toBe('The waiting room has been switched off — you can buy now.');
    expect(GATE_OFF_NOTICE_MS).toBeLessThanOrEqual(2_000);
  });
  it('OFF on arrival (gate never on here) or a live queue: unchanged', () => {
    expect(switchedOff(off(), false).headline).toBe('Phòng chờ đang tắt.');
    const live = view(status({ qid: ev, state: 'ACTIVE' }), null, clockAt(NOW));
    expect(switchedOff(live, true)).toEqual(live);
  });
});

describe('GateOffWatch — a queue switch forgets what the page saw (GO-API-75 fix round 1)', () => {
  const ev = '0b8f1c2e-6a3d-4f5e-9c7b-1a2b3c4d5e6f';
  const off = () => view(status({ qid: ev, state: 'OFF', opensAt: null }), null, clockAt(NOW));
  const live = () => view(status({ qid: ev, state: 'ACTIVE' }), null, clockAt(NOW));
  it('OFF after the queue was seen live is the switched-off notice; not before; not after reset()', () => {
    const w = new GateOffWatch();
    expect(w.see(off(), true).headline).toBe('Phòng chờ đang tắt.');
    w.see(live(), true);
    expect(w.sawQueue).toBe(true);
    expect(w.see(off(), true).headline).toBe('Phòng chờ đã tắt — bạn có thể mua ngay.');
    w.reset();
    expect(w.sawQueue).toBe(false);
    expect(w.see(off(), true).headline).toBe('Phòng chờ đang tắt.');
  });
  it('no status yet (reconnecting) does not count as seen', () => {
    const w = new GateOffWatch();
    w.see(view(null, null, clockAt(NOW)), false);
    expect(w.sawQueue).toBe(false);
  });
});
