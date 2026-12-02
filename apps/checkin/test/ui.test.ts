// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { Result } from '../src/scan.js';
import { OK_CLOSE_MS, ResultView, fmtClock, syncLevel } from '../src/ui.js';

const ok: Result = { kind: 'OK', title: 'OK', detail: 'Vé thường', tone: 'green', deviceResult: 'OK', ticketId: 't', ticketVersion: 1, ticket: null };
const bad: Result = { kind: 'ALREADY', title: 'ĐÃ QUÉT', detail: 'lúc 19:05 ở Cổng B (máy A-02)', tone: 'red', deviceResult: 'DUPLICATE', ticketId: 't', ticketVersion: 1, ticket: null };

function view(onClose = vi.fn()) {
  document.body.innerHTML = '<div id="result" hidden><h1 data-r="title"></h1><p data-r="detail"></p><small data-r="code"></small></div>';
  const el = document.getElementById('result')!;
  return { el, v: new ResultView(el, onClose), onClose };
}

beforeEach(() => vi.useFakeTimers());
afterEach(() => vi.useRealTimers());

describe('ResultView', () => {
  it('OK shows and closes by itself after 1.5 s', () => {
    const { el, v, onClose } = view();
    v.show(ok, 'TK00000001');
    expect(el.hidden).toBe(false);
    expect(el.dataset).toMatchObject({ kind: 'OK', tone: 'green' });
    expect(el.querySelector('[data-r="title"]')!.textContent).toBe('OK');
    expect(v.blocking).toBe(false);
    vi.advanceTimersByTime(OK_CLOSE_MS - 1);
    expect(el.hidden).toBe(false);
    vi.advanceTimersByTime(2);
    expect(el.hidden).toBe(true);
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it('an error waits for a tap, however long', () => {
    const { el, v } = view();
    v.show(bad);
    expect(v.blocking).toBe(true);
    vi.advanceTimersByTime(60_000);
    expect(el.hidden).toBe(false);
    expect(el.querySelector('[data-r="detail"]')!.textContent).toBe('lúc 19:05 ở Cổng B (máy A-02)');
    el.click();
    expect(el.hidden).toBe(true);
    expect(v.blocking).toBe(false);
  });

  it('a new result replaces the one on screen and restarts the timer', () => {
    const { el, v } = view();
    v.show(ok);
    vi.advanceTimersByTime(1000);
    v.show(ok);
    vi.advanceTimersByTime(1000);
    expect(el.hidden).toBe(false); // the first timer was cancelled
    vi.advanceTimersByTime(600);
    expect(el.hidden).toBe(true);
    v.show(ok);
    v.show(bad); // an error after an OK stays
    vi.advanceTimersByTime(5000);
    expect(el.hidden).toBe(false);
  });
});

describe('status bar', () => {
  it('"Đồng bộ lúc" turns orange after 2 minutes and red after 10', () => {
    const t = 1_700_000_000_000;
    expect(syncLevel(t, null)).toBe('none');
    expect(syncLevel(t + 5_000, t)).toBe('ok');
    expect(syncLevel(t + 120_000, t)).toBe('ok');
    expect(syncLevel(t + 120_001, t)).toBe('warn');
    expect(syncLevel(t + 600_000, t)).toBe('warn');
    expect(syncLevel(t + 600_001, t)).toBe('danger');
  });
  it('clock text is hh:mm:ss', () => {
    expect(fmtClock(new Date(2026, 11, 2, 7, 8, 9).getTime())).toBe('07:08:09');
  });
});
