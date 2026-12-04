// @vitest-environment jsdom
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { ErrorVisibility, LEAVING_MS, PRESS_MS, READ_MS, SEEN_MS, catchUnexpected, inside, scopeOf, seen, watchErrors, type Box, type Env } from '../src/error-visible.js';

const VP: Box = { left: 0, top: 0, right: 375, bottom: 667 };
const IN: Box = { left: 20, top: 300, right: 355, bottom: 324 };
const BELOW: Box = { left: 20, top: 900, right: 355, bottom: 924 };

/** A layout the test draws by hand: boxes per element, what lies on top of a point, a clock, recorded scrolls. */
class FakeLayout implements Env {
  vp: Box = { ...VP };
  size = { width: 375, height: 667 };
  boxes = new Map<Element, Box>();
  /** Elements lying over others, topmost first: a point inside one's box hits it. */
  covers: Element[] = [];
  positions = new Map<Element, string>();
  reduced = false;
  t = 1_000_000;
  scrolls: Array<{ el: Element; smooth: boolean }> = [];
  /** Where a scroll puts the element (null: the page cannot bring it into view). */
  scrollsTo: Box | null = IN;
  private pending: Array<() => void> = [];
  private frames: Array<() => void> = [];
  /** How many frames were asked for (the observer's work is done once per frame). */
  framesAsked = 0;
  private timers: Array<{ at: number; fn: () => void }> = [];
  constructor(private readonly bar: () => Element) {}

  viewport(): Box { return this.vp; }
  layout() { return this.size; }
  rect(el: Element): Box | null {
    if (!el.isConnected || el.closest('[hidden]')) return null;
    return this.boxes.get(el) ?? null;
  }
  hit(x: number, y: number): Element | null {
    const v = this.vp;
    if (x < v.left || x > v.right || y < v.top || y > v.bottom) return null;
    const at = (el: Element) => { const b = this.rect(el); return !!b && x >= b.left && x <= b.right && y >= b.top && y <= b.bottom; };
    for (const c of this.covers) if (!this.bar().contains(c) && at(c)) return c;
    for (const [el] of this.boxes) if (!this.covers.includes(el) && !this.bar().contains(el) && at(el)) return el;
    return document.body;
  }
  modals(): Element[] { return [...document.querySelectorAll('dialog[open]')]; } // jsdom has no showModal
  position(el: Element): string { return this.positions.get(el) ?? 'static'; }
  reducedMotion(): boolean { return this.reduced; }
  scroll(el: Element, smooth: boolean): void {
    this.scrolls.push({ el, smooth });
    if (this.scrollsTo) this.boxes.set(el, this.scrollsTo);
  }
  settled(_smooth: boolean, then: () => void): void { this.pending.push(then); }
  now(): number { return this.t; }
  frame(fn: () => void): void { this.framesAsked++; this.frames.push(fn); }
  /** The next frame came. */
  paint(): void { for (const f of this.frames.splice(0)) f(); }
  later(fn: () => void, ms: number): void { this.timers.push({ at: this.t + ms, fn }); }
  /** The next frame came and the scroll is over. */
  settle(): void { this.paint(); for (const f of this.pending.splice(0)) f(); }
  advance(ms: number): void {
    this.t += ms;
    const due = this.timers.filter((x) => x.at <= this.t);
    this.timers = this.timers.filter((x) => x.at > this.t);
    for (const d of due) d.fn();
  }
}

let v: ErrorVisibility;
let lay: FakeLayout;
let box: HTMLElement;

function setup(html = '<main><form id="f"><input id="name"><p class="error" id="error" role="alert" hidden></p><button type="button" id="go">Go</button></form></main>'): void {
  v?.stop();
  document.body.innerHTML = html;
  lay = new FakeLayout(() => v.bar);
  v = new ErrorVisibility(document, { closeLabel: 'Đóng thông báo lỗi', env: lay }).start();
  box = document.getElementById('error')!;
}

function say(el: HTMLElement, text: string | null): void {
  el.textContent = text ?? '';
  el.hidden = !text;
}

/** The mutation observer's turn, then the frame its work waits for. */
const flush = async () => { await new Promise<void>((r) => setTimeout(r, 0)); lay.paint(); };
const press = () => document.getElementById('go')!.click();
const barText = () => (v.bar.hidden || !v.bar.isConnected ? null : v.bar.querySelector('.error-bar-text')!.textContent);
/** How many elements announce `text` as an alert to a screen reader. */
function alerts(text: string): number {
  return [...document.querySelectorAll('[role="alert"]')]
    .filter((e) => !e.closest('[aria-hidden="true"]') && !e.closest('[hidden]') && e.textContent === text).length;
}

beforeEach(() => setup());
afterEach(() => { v.stop(); document.body.innerHTML = ''; });

describe('can the buyer see it', () => {
  it('a box is inside the viewport when all of it is (or, larger than the screen, when it fills the screen)', () => {
    expect(inside(IN, VP)).toBe(true);
    expect(inside(BELOW, VP)).toBe(false);
    expect(inside({ left: 20, top: 650, right: 355, bottom: 690 }, VP)).toBe(false); // cut by the bottom edge
    expect(inside({ left: 20, top: -30, right: 355, bottom: 10 }, VP)).toBe(false); // cut by the top edge
    expect(inside({ left: 0, top: -100, right: 375, bottom: 900 }, VP)).toBe(true); // taller than the screen
    expect(inside({ left: 0, top: 500, right: 375, bottom: 1500 }, VP)).toBe(false);
    // the soft keyboard: the visual viewport ends above it
    expect(inside(IN, { ...VP, bottom: 310 })).toBe(false);
  });
  it('in view, out of view, covered, not rendered', () => {
    lay.boxes.set(box, IN);
    say(box, 'x');
    expect(seen(box, lay)).toBe('visible');
    lay.boxes.set(box, BELOW);
    expect(seen(box, lay)).toBe('outside');
    // a sticky bar over its lower half
    const sticky = document.createElement('div');
    document.body.append(sticky);
    lay.boxes.set(box, IN);
    lay.boxes.set(sticky, { left: 0, top: 312, right: 375, bottom: 400 });
    lay.covers = [sticky];
    expect(seen(box, lay)).toBe('covered');
    lay.covers = [];
    box.hidden = true;
    expect(seen(box, lay)).toBe('unrendered');
  });
  it('a child on top of it, or its own parent showing through, does not cover it', () => {
    box.innerHTML = 'Not found. <a href="/events">Others</a>';
    box.hidden = false;
    const link = box.querySelector('a')!;
    lay.boxes.set(box, IN);
    lay.boxes.set(link, { left: 100, top: 300, right: 300, bottom: 324 });
    lay.covers = [link];
    expect(seen(box, lay)).toBe('visible');
    lay.covers = [document.querySelector('main')!];
    lay.boxes.set(document.querySelector('main')!, { left: 0, top: 0, right: 375, bottom: 2000 });
    expect(seen(box, lay)).toBe('visible');
  });
});

describe('an error that appears', () => {
  it('in view: nothing moves, no bar', async () => {
    lay.boxes.set(box, IN);
    press();
    say(box, 'Hết vé.');
    await flush();
    expect(lay.scrolls).toEqual([]);
    expect(barText()).toBeNull();
  });

  it('out of view after a press: scrolled to the middle (smooth), no bar once it is seen', async () => {
    lay.boxes.set(box, BELOW);
    press();
    say(box, 'Hết vé.');
    await flush();
    expect(lay.scrolls).toEqual([{ el: box, smooth: true }]);
    lay.settle();
    expect(barText()).toBeNull();
    expect(alerts('Hết vé.')).toBe(1);
  });

  it('prefers-reduced-motion: the scroll is instant', async () => {
    lay.reduced = true;
    lay.boxes.set(box, BELOW);
    press();
    say(box, 'Hết vé.');
    await flush();
    expect(lay.scrolls).toEqual([{ el: box, smooth: false }]);
  });

  it('still covered after the scroll: the bar repeats it, announced once (the copy is aria-hidden)', async () => {
    const sticky = document.createElement('div');
    document.body.append(sticky);
    lay.boxes.set(sticky, { left: 0, top: 280, right: 375, bottom: 667 });
    lay.covers = [sticky];
    lay.boxes.set(box, BELOW);
    press();
    say(box, 'Hết vé.');
    await flush();
    expect(barText()).toBeNull(); // not before the scroll is over
    lay.settle();
    expect(barText()).toBe('Hết vé.');
    expect(v.bar.querySelector('.error-bar-text')!.getAttribute('aria-hidden')).toBe('true');
    expect(v.bar.querySelector('.error-bar-text')!.hasAttribute('role')).toBe(false);
    expect(alerts('Hết vé.')).toBe(1);
    expect(box.getAttribute('role')).toBe('alert'); // the inline message keeps its place and its role
    expect(box.textContent).toBe('Hết vé.');
    const close = v.bar.querySelector('button')!;
    expect(close.getAttribute('aria-label')).toBe('Đóng thông báo lỗi');
    expect(v.bar.parentElement).toBe(document.body);
  });

  it('the page cannot bring it into view: the bar', async () => {
    lay.scrollsTo = null;
    lay.boxes.set(box, BELOW);
    press();
    say(box, 'Mất kết nối.');
    await flush();
    lay.settle();
    expect(barText()).toBe('Mất kết nối.');
  });

  it('by itself (nothing pressed): the page is not moved, the bar shows it', async () => {
    lay.boxes.set(box, BELOW);
    say(box, 'Ghế A1 vừa có người khác giữ.');
    await flush();
    expect(lay.scrolls).toEqual([]);
    expect(barText()).toBe('Ghế A1 vừa có người khác giữ.');
  });

  it('a press long ago is not its cause', async () => {
    lay.boxes.set(box, BELOW);
    press();
    lay.advance(PRESS_MS + 1);
    say(box, 'Phiên mua vé đã hết.');
    await flush();
    expect(lay.scrolls).toEqual([]);
    expect(barText()).toBe('Phiên mua vé đã hết.');
  });

  it('the bar never takes the focus from the field being typed in', async () => {
    const input = document.getElementById('name') as HTMLInputElement;
    input.focus();
    lay.boxes.set(box, BELOW);
    say(box, 'Sai mật khẩu.');
    await flush();
    expect(barText()).toBe('Sai mật khẩu.');
    expect(document.activeElement).toBe(input);
  });

  it('inside a hidden container nothing inline can announce it: the bar is the alert', async () => {
    document.getElementById('f')!.hidden = true;
    lay.boxes.set(box, IN);
    say(box, 'Không tải được.');
    await flush();
    expect(barText()).toBe('Không tải được.');
    const text = v.bar.querySelector('.error-bar-text')!;
    expect(text.getAttribute('role')).toBe('alert');
    expect(text.hasAttribute('aria-hidden')).toBe(false);
    expect(alerts('Không tải được.')).toBe(1);
  });
});

describe('the bar follows the inline message', () => {
  beforeEach(async () => {
    lay.boxes.set(box, BELOW);
    say(box, 'Hết vé.');
    await flush();
    expect(barText()).toBe('Hết vé.');
  });

  it('cleared by the page: the bar goes', async () => {
    say(box, null);
    await flush();
    expect(barText()).toBeNull();
  });

  it('replaced by the page: the bar says the new text, still one bar', async () => {
    say(box, 'Mất kết nối.');
    await flush();
    expect(barText()).toBe('Mất kết nối.');
    expect(document.querySelectorAll('.error-bar').length).toBe(1);
  });

  it('seen inline again (and not just flicked past): the bar goes, and does not come back when scrolled away', () => {
    lay.boxes.set(box, IN);
    window.dispatchEvent(new Event('scroll'));
    lay.settle();
    expect(barText()).toBe('Hết vé.'); // in view only for an instant so far
    lay.boxes.set(box, BELOW);
    window.dispatchEvent(new Event('scroll'));
    lay.settle();
    lay.advance(SEEN_MS);
    expect(barText()).toBe('Hết vé.'); // flicked past
    lay.boxes.set(box, IN);
    window.dispatchEvent(new Event('scroll'));
    lay.settle();
    lay.advance(SEEN_MS);
    expect(barText()).toBeNull();
    lay.boxes.set(box, BELOW);
    window.dispatchEvent(new Event('scroll'));
    lay.settle();
    expect(barText()).toBeNull();
  });

  it('closed by the buyer: it stays away for this message, the inline one stays', async () => {
    v.bar.querySelector('button')!.click();
    expect(barText()).toBeNull();
    expect(box.hidden).toBe(false);
    box.textContent = 'Hết vé.'; // the page renders the same text again
    await flush();
    expect(barText()).toBeNull();
  });

  it('the same refusal after another press is a new message', async () => {
    v.bar.querySelector('button')!.click();
    lay.scrollsTo = null;
    lay.advance(2_000);
    press();
    box.textContent = 'Hết vé.';
    await flush();
    lay.settle();
    expect(barText()).toBe('Hết vé.');
  });

  it('the same text written again every second is not a new message (no scroll, nothing stacked)', async () => {
    for (let i = 0; i < 3; i++) {
      lay.advance(1_000);
      box.textContent = 'Hết vé.';
      await flush();
    }
    expect(lay.scrolls).toEqual([]);
    expect(document.querySelectorAll('.error-bar').length).toBe(1);
  });
});

describe('one bar, the latest message', () => {
  it('a later error elsewhere takes the bar; a later error in view takes it away', async () => {
    document.querySelector('main')!.insertAdjacentHTML('beforeend', '<p class="error" id="other" role="alert" hidden></p>');
    const other = document.getElementById('other')!;
    lay.boxes.set(box, BELOW);
    lay.boxes.set(other, { ...BELOW, top: 1200, bottom: 1224 });
    say(box, 'Một.');
    await flush();
    say(other, 'Hai.');
    await flush();
    expect(barText()).toBe('Hai.');
    expect(document.querySelectorAll('.error-bar').length).toBe(1);
    lay.boxes.set(box, IN);
    say(box, 'Ba.');
    await flush();
    expect(barText()).toBeNull();
  });

  it('several at once (a form): the first in the page is the one brought into view', async () => {
    setup('<form><span class="field-error error" id="e1" hidden></span><span class="field-error error" id="e2" hidden></span><p class="error" id="error" role="alert" hidden></p><button type="button" id="go">Go</button></form>');
    const e1 = document.getElementById('e1')!;
    const e2 = document.getElementById('e2')!;
    lay.boxes.set(e1, { ...BELOW, top: -400, bottom: -380 });
    lay.boxes.set(e2, { ...BELOW, top: -300, bottom: -280 });
    lay.boxes.set(box, BELOW);
    press();
    say(e2, 'Email không hợp lệ.');
    say(e1, 'Nhập họ tên.');
    say(box, 'Vui lòng sửa các ô được đánh dấu.');
    await flush();
    expect(lay.scrolls.map((s) => s.el)).toEqual([e1]);
    lay.settle();
    expect(barText()).toBeNull();
  });

  it('what is marked data-error-visible="off" (the dev code box) is left alone', async () => {
    setup('<div id="dev" role="alert" data-error-visible="off" hidden><span id="t"></span></div><p class="error" id="error" hidden></p><button id="go"></button>');
    const dev = document.getElementById('dev')!;
    lay.boxes.set(dev, BELOW);
    document.getElementById('t')!.textContent = 'Mã thử: 123456';
    dev.hidden = false;
    await flush();
    expect(barText()).toBeNull();
    expect(lay.scrolls).toEqual([]);
  });
});

describe('a message with a countdown', () => {
  /** What retry-countdown.ts does inline every second. */
  function tick(text: string): void {
    box.setAttribute('aria-live', 'off');
    box.textContent = text;
  }

  it('ticks in the bar without being announced again, and without scrolling', async () => {
    lay.scrollsTo = null;
    lay.boxes.set(box, BELOW);
    press();
    say(box, 'Thử lại sau 12 giây.');
    await flush();
    lay.settle();
    expect(barText()).toBe('Thử lại sau 12 giây.');
    expect(lay.scrolls.length).toBe(1);
    tick('Thử lại sau 11 giây.');
    await flush();
    tick('Thử lại sau 10 giây.');
    await flush();
    expect(barText()).toBe('Thử lại sau 10 giây.');
    expect(lay.scrolls.length).toBe(1);
    // nothing but the inline box (itself aria-live=off while it ticks) is a live region for this text
    expect(v.bar.querySelector('.error-bar-text')!.getAttribute('aria-hidden')).toBe('true');
    expect(v.bar.querySelectorAll('[role="alert"], [aria-live]:not([aria-live="off"])').length).toBe(0);
  });

  it('when the bar itself is the alert, its ticks are aria-live=off; the end of the wait is announced', async () => {
    document.getElementById('f')!.hidden = true;
    say(box, 'Thử lại sau 3 giây.');
    await flush();
    const text = v.bar.querySelector('.error-bar-text')!;
    expect(text.getAttribute('role')).toBe('alert');
    expect(text.hasAttribute('aria-live')).toBe(false);
    tick('Thử lại sau 2 giây.');
    await flush();
    expect(barText()).toBe('Thử lại sau 2 giây.');
    expect(text.getAttribute('aria-live')).toBe('off');
    box.removeAttribute('aria-live');
    box.textContent = 'Bạn có thể thử lại.';
    await flush();
    expect(barText()).toBe('Bạn có thể thử lại.');
    expect(text.hasAttribute('aria-live')).toBe(false);
    expect(text.getAttribute('role')).toBe('alert');
  });

  it('a closed bar is not brought back by a tick', async () => {
    lay.boxes.set(box, BELOW);
    say(box, 'Thử lại sau 12 giây.');
    await flush();
    v.bar.querySelector('button')!.click();
    tick('Thử lại sau 11 giây.');
    await flush();
    expect(barText()).toBeNull();
  });
});

describe('where the bar is', () => {
  it('at the bottom of the visual viewport: above the soft keyboard and above a bar pinned to the bottom', async () => {
    const footer = document.createElement('div');
    document.body.append(footer);
    lay.boxes.set(footer, { left: 0, top: 587, right: 375, bottom: 667 });
    lay.positions.set(footer, 'sticky');
    lay.covers = [footer];
    lay.boxes.set(box, BELOW);
    say(box, 'Hết vé.');
    await flush();
    expect(v.bar.style.bottom).toBe('92px'); // 80 px of footer + 12
    expect(v.bar.style.left).toBe('12px');
    expect(v.bar.style.right).toBe('12px');
    // the keyboard opens: the visual viewport is the upper 380 px, the pinned footer is under the keyboard
    lay.vp = { left: 0, top: 0, right: 375, bottom: 380 };
    window.dispatchEvent(new Event('resize'));
    lay.settle();
    expect(v.bar.style.bottom).toBe('299px'); // 667 − 380 + 12
  });

  it('never over the field being typed in: it moves to the top edge', async () => {
    const input = document.getElementById('name') as HTMLInputElement;
    input.focus();
    lay.vp = { left: 0, top: 0, right: 375, bottom: 300 };
    lay.boxes.set(input, { left: 20, top: 230, right: 355, bottom: 280 });
    lay.boxes.set(v.bar, { left: 12, top: 238, right: 363, bottom: 288 }); // where the bottom placement puts it
    lay.boxes.set(box, BELOW);
    say(box, 'Sai mật khẩu.');
    await flush();
    expect(v.bar.style.top).toBe('12px');
    expect(v.bar.style.bottom).toBe('auto');
    expect(document.activeElement).toBe(input);
    // another field, clear of the bar: back to the bottom
    lay.boxes.set(input, { left: 20, top: 60, right: 355, bottom: 110 });
    window.dispatchEvent(new Event('resize'));
    lay.settle();
    expect(v.bar.style.top).toBe('auto');
    expect(v.bar.style.bottom).toBe('379px'); // 667 − 300 + 12
  });

  it('an overlay over the whole screen is not a bottom bar', async () => {
    const overlay = document.createElement('div');
    document.body.append(overlay);
    lay.boxes.set(overlay, { left: 0, top: 0, right: 375, bottom: 667 });
    lay.positions.set(overlay, 'fixed');
    lay.covers = [overlay];
    lay.boxes.set(box, IN);
    say(box, 'Hết vé.');
    await flush();
    expect(barText()).toBe('Hết vé.'); // covered by the overlay
    expect(seen(box, lay)).toBe('covered');
    expect(v.bar.style.bottom).toBe('12px');
  });

  it('inside the open modal <dialog> (outside it the bar would be behind the top layer), back in body after', async () => {
    document.body.insertAdjacentHTML('beforeend', '<dialog id="d" open><p>…</p></dialog>');
    const d = document.getElementById('d')!;
    lay.boxes.set(d, { left: 20, top: 100, right: 355, bottom: 500 });
    lay.covers = [d];
    lay.boxes.set(box, IN);
    say(box, 'Hết vé.');
    await flush();
    expect(barText()).toBe('Hết vé.');
    expect(v.bar.parentElement).toBe(d);
    // the page behind a modal is inert to a screen reader: here the bar's text is the alert
    expect(v.bar.querySelector('.error-bar-text')!.getAttribute('role')).toBe('alert');
    expect(v.bar.querySelector('.error-bar-text')!.hasAttribute('aria-hidden')).toBe(false);
    d.removeAttribute('open');
    lay.covers = [];
    lay.boxes.set(box, BELOW);
    await flush();
    expect(v.bar.parentElement).toBe(document.body);
    expect(barText()).toBe('Hết vé.');
    // back in the page, next to the live inline alert: a copy for the eyes again
    expect(v.bar.querySelector('.error-bar-text')!.getAttribute('aria-hidden')).toBe('true');
    expect(v.bar.querySelector('.error-bar-text')!.hasAttribute('role')).toBe(false);
    expect(alerts('Hết vé.')).toBe(1);
  });

  it('inside the apps\' own modal (role=dialog aria-modal) when it is an overlay over the whole screen', async () => {
    document.body.insertAdjacentHTML('beforeend', '<div id="m" role="dialog" aria-modal="true" hidden><p>Rời trang?</p></div>');
    const m = document.getElementById('m')!;
    m.hidden = false;
    lay.boxes.set(m, { left: 0, top: 0, right: 375, bottom: 667 });
    lay.positions.set(m, 'fixed');
    lay.covers = [m];
    lay.boxes.set(box, IN);
    say(box, 'Hết vé.');
    await flush();
    expect(v.bar.parentElement).toBe(m);
    expect(v.bar.querySelector('.error-bar-text')!.getAttribute('role')).toBe('alert');
    m.hidden = true;
    lay.covers = [];
    lay.boxes.set(box, BELOW);
    await flush();
    expect(v.bar.parentElement).toBe(document.body);
    expect(v.bar.querySelector('.error-bar-text')!.getAttribute('aria-hidden')).toBe('true');
  });

  it('an aria-modal box that sits in the page (the waiting page\'s confirm) is no host: the inline alert stays the only one', async () => {
    document.querySelector('main')!.insertAdjacentHTML('beforeend', '<div id="confirm" role="dialog" aria-modal="true"><p>Rời hàng?</p></div>');
    const c = document.getElementById('confirm')!;
    lay.boxes.set(c, { left: 20, top: 400, right: 355, bottom: 520 });
    lay.boxes.set(box, BELOW);
    say(box, 'Hệ thống đang quá tải.');
    await flush();
    expect(barText()).toBe('Hệ thống đang quá tải.');
    expect(v.bar.parentElement).toBe(document.body);
    expect(v.bar.querySelector('.error-bar-text')!.getAttribute('aria-hidden')).toBe('true');
    expect(alerts('Hệ thống đang quá tải.')).toBe(1);
  });

  it('a modal opening while the bar is up: the bar moves into it and becomes the alert (the page behind is inert)', async () => {
    lay.boxes.set(box, BELOW);
    say(box, 'Hết vé.');
    await flush();
    const text = v.bar.querySelector('.error-bar-text')!;
    expect(text.getAttribute('aria-hidden')).toBe('true');
    document.body.insertAdjacentHTML('beforeend', '<dialog id="d" open><p>…</p></dialog>');
    await flush();
    expect(v.bar.parentElement).toBe(document.getElementById('d'));
    expect(text.getAttribute('role')).toBe('alert');
    expect(text.hasAttribute('aria-hidden')).toBe(false);
    expect(text.textContent).toBe('Hết vé.');
  });
});

describe('messages without a place in the page', () => {
  it('show(): the bar is the alert; the same message does not stack or repeat; clear() takes it back', () => {
    v.show('Đã có lỗi xảy ra.');
    expect(barText()).toBe('Đã có lỗi xảy ra.');
    expect(alerts('Đã có lỗi xảy ra.')).toBe(1);
    const node = v.bar.querySelector('.error-bar-text')!.firstChild;
    v.show('Đã có lỗi xảy ra.');
    expect(v.bar.querySelector('.error-bar-text')!.firstChild).toBe(node); // not written again: not read again
    expect(document.querySelectorAll('.error-bar').length).toBe(1);
    v.clear();
    expect(barText()).toBeNull();
  });

  it('reveal(): a message this module does not watch (a status line) is mirrored until the page changes it', async () => {
    document.body.insertAdjacentHTML('afterbegin', '<p id="result" role="status"></p>');
    const result = document.getElementById('result')!;
    lay.boxes.set(result, { ...BELOW, top: -500, bottom: -480 });
    press();
    result.textContent = 'Tối đa 8 ghế mỗi đơn.';
    v.reveal(result, { scroll: false });
    await flush();
    expect(lay.scrolls).toEqual([]);
    expect(barText()).toBe('Tối đa 8 ghế mỗi đơn.');
    expect(v.bar.querySelector('.error-bar-text')!.getAttribute('aria-hidden')).toBe('true');
    result.textContent = 'Đang đặt vé…';
    await flush();
    expect(barText()).toBeNull();
  });
});

describe('does the error answer a press (only then is the page scrolled)', () => {
  const HTML = '<main data-error-scope><form id="f"><section id="seats" data-error-scope><button type="button" id="seat">A1</button></section>'
    + '<input id="name"><button type="button" id="go">Go</button></form><p class="error" id="error" role="alert" hidden></p></main>'
    + '<aside><button type="button" id="far">Far</button></aside>';
  beforeEach(() => { setup(HTML); lay.boxes.set(box, BELOW); });

  it('the part of the page a control acts on', () => {
    const main = document.querySelector('main')!;
    expect(scopeOf(document.getElementById('seat')!)).toBe(document.getElementById('seats'));
    expect(scopeOf(document.getElementById('go')!)).toBe(main); // the nearest [data-error-scope] wins over the form
    setup('<main><form id="f"><button type="button" id="go"></button></form><section id="s"><i id="i"></i></section><b id="b"></b><p class="error" id="error" hidden></p></main><u id="u"></u>');
    expect(scopeOf(document.getElementById('go')!)).toBe(document.getElementById('f'));
    expect(scopeOf(document.getElementById('i')!)).toBe(document.getElementById('s'));
    expect(scopeOf(document.getElementById('b')!)).toBe(document.querySelector('main')); // fallback: the page's main
    expect(scopeOf(document.getElementById('u')!)).toBeNull(); // outside main (the top bar): no error answers it
  });

  it('pressed in the same part, just now, not scrolled since: scrolled to', async () => {
    document.getElementById('go')!.click();
    lay.advance(PRESS_MS);
    say(box, 'Hết vé.');
    await flush();
    expect(lay.scrolls.length).toBe(1);
  });

  it('pressed more than 5 s ago: the bar, the page stays', async () => {
    document.getElementById('go')!.click();
    lay.advance(PRESS_MS + 1);
    say(box, 'Hết vé.');
    await flush();
    expect(lay.scrolls).toEqual([]);
    expect(barText()).toBe('Hết vé.');
  });

  it('pressed in another part (a seat on the map, a control elsewhere): the bar, the page stays', async () => {
    document.getElementById('seat')!.click();
    say(box, 'Ghế A1 vừa có người khác giữ.');
    await flush();
    expect(lay.scrolls).toEqual([]);
    expect(barText()).toBe('Ghế A1 vừa có người khác giữ.');
    say(box, null);
    await flush();
    document.getElementById('far')!.click();
    say(box, 'Mất kết nối.');
    await flush();
    expect(lay.scrolls).toEqual([]);
    expect(barText()).toBe('Mất kết nối.');
  });

  it('the buyer scrolled since the press (wheel, touch, a scroll key): the bar, the page stays', async () => {
    for (const move of [
      () => window.dispatchEvent(new Event('wheel')),
      () => window.dispatchEvent(new Event('touchmove')),
      () => document.body.dispatchEvent(new KeyboardEvent('keydown', { key: 'PageUp', bubbles: true })),
    ]) {
      say(box, null);
      await flush();
      document.getElementById('go')!.click();
      move();
      say(box, 'Hệ thống đang quá tải.');
      await flush();
      expect(lay.scrolls).toEqual([]);
      expect(barText()).toBe('Hệ thống đang quá tải.');
    }
  });

  it('dragging the page\'s scrollbar (a mouse button down on the document element, then the page scrolls) is the buyer scrolling', async () => {
    document.getElementById('go')!.click();
    document.documentElement.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    window.dispatchEvent(new Event('scroll'));
    say(box, 'Hệ thống đang quá tải.');
    await flush();
    expect(lay.scrolls).toEqual([]);
    expect(barText()).toBe('Hệ thống đang quá tải.');
    // a mouse button down on content, then the page scrolling by itself, is not
    say(box, null);
    await flush();
    document.getElementById('go')!.dispatchEvent(new MouseEvent('mousedown', { bubbles: true }));
    document.getElementById('go')!.click();
    window.dispatchEvent(new Event('scroll'));
    say(box, 'Hệ thống đang quá tải.');
    await flush();
    expect(lay.scrolls.length).toBe(1);
  });

  it('the page\'s own scrolling (focus, scrollIntoView) and typing keys are not the buyer scrolling', async () => {
    document.getElementById('go')!.click();
    window.dispatchEvent(new Event('scroll'));
    document.getElementById('name')!.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    document.getElementById('name')!.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }));
    say(box, 'Hết vé.');
    await flush();
    expect(lay.scrolls.length).toBe(1);
  });

  it('Enter while merely typing is no press; Enter that submits the form is', async () => {
    const input = document.getElementById('name')!;
    input.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    say(box, 'Hết vé.');
    await flush();
    expect(lay.scrolls).toEqual([]);
    expect(barText()).toBe('Hết vé.');
    say(box, null);
    await flush();
    document.getElementById('f')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }));
    say(box, 'Hết vé.');
    await flush();
    expect(lay.scrolls.length).toBe(1); // the form's scope is main: the error line is in it
  });

  it('the control was redrawn before the answer came: its part of the page was read at the press', async () => {
    const go = document.getElementById('go')!;
    go.click();
    go.remove();
    say(box, 'Hết vé.');
    await flush();
    expect(lay.scrolls.length).toBe(1);
  });
});

describe('the close button and Escape', () => {
  beforeEach(async () => {
    lay.boxes.set(box, BELOW);
    say(box, 'Hết vé.');
    await flush();
  });

  it('the button is described by the message it closes', () => {
    const close = v.bar.querySelector('button')!;
    const text = v.bar.querySelector('.error-bar-text')!;
    expect(text.id).not.toBe('');
    expect(close.getAttribute('aria-describedby')).toBe(text.id);
    expect(close.getAttribute('aria-label')).toBe('Đóng thông báo lỗi');
  });

  it('Escape closes the bar; the inline message stays', () => {
    document.getElementById('name')!.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    expect(barText()).toBeNull();
    expect(box.hidden).toBe(false);
  });

  it('not when a dialog has the focus (Escape closes that), nor when a handler already used it', () => {
    document.body.insertAdjacentHTML('beforeend', '<div id="confirm" role="dialog" aria-modal="true"><button type="button" id="no">Ở lại</button></div>');
    document.getElementById('no')!.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    expect(barText()).toBe('Hết vé.');
    const used = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true });
    used.preventDefault();
    document.getElementById('name')!.dispatchEvent(used);
    expect(barText()).toBe('Hết vé.');
  });
});

describe('the observer\'s cost', () => {
  it('changes outside the error elements ask for no frame and no work', async () => {
    document.querySelector('main')!.insertAdjacentHTML('beforeend', '<div id="map">' + '<i class="seat"></i>'.repeat(50) + '</div>');
    await flush();
    const asked = lay.framesAsked;
    for (const seat of document.querySelectorAll('.seat')) seat.classList.toggle('sel');
    document.getElementById('name')!.setAttribute('class', 'x');
    await flush();
    expect(lay.framesAsked).toBe(asked);
  });

  it('many changes of an error element in one turn are one frame of work', async () => {
    lay.boxes.set(box, BELOW);
    const asked = lay.framesAsked;
    for (let i = 0; i < 20; i++) say(box, `Lỗi ${i}`);
    await flush();
    expect(lay.framesAsked).toBe(asked + 1);
    expect(barText()).toBe('Lỗi 19');
  });

  it('an error element added later, and one that stops being an error, are still followed', async () => {
    const p = document.createElement('p');
    p.className = 'error';
    p.textContent = 'Không tải được vé.';
    lay.boxes.set(p, BELOW);
    document.querySelector('main')!.append(p);
    await flush();
    expect(barText()).toBe('Không tải được vé.');
    p.className = 'muted';
    await flush();
    expect(barText()).toBeNull();
  });

  it('an element that becomes an alert (role, data-error-visible) is noticed, and one that stops being it', async () => {
    document.querySelector('main')!.insertAdjacentHTML('beforeend', '<p id="note">Phiên đã hết hạn.</p><p id="lead">Đơn đã hết thời gian giữ.</p>');
    const note = document.getElementById('note')!;
    const lead = document.getElementById('lead')!;
    lay.boxes.set(note, BELOW);
    lay.boxes.set(lead, { ...BELOW, top: 1000, bottom: 1024 });
    await flush();
    expect(barText()).toBeNull();
    note.setAttribute('role', 'alert');
    await flush();
    expect(barText()).toBe('Phiên đã hết hạn.');
    note.removeAttribute('role');
    await flush();
    expect(barText()).toBeNull();
    lead.setAttribute('data-error-visible', '');
    await flush();
    expect(barText()).toBe('Đơn đã hết thời gian giữ.');
  });
});

describe('failures nobody caught (catchUnexpected)', () => {
  let stopCatching: () => void;
  let hidden = false;
  const text = (e: unknown) => (e instanceof Error && e.message === 'api' ? 'Mất kết nối.' : 'Đã có lỗi xảy ra. Vui lòng thử lại.');
  const reject = (reason: unknown) => window.dispatchEvent(Object.assign(new Event('unhandledrejection'), { reason }));
  const thrown = (error: unknown, filename: string) => window.dispatchEvent(Object.assign(new Event('error'), { error, filename }));
  beforeEach(() => {
    hidden = false;
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => (hidden ? 'hidden' : 'visible') });
    stopCatching = catchUnexpected(window, v, text, () => lay.now());
  });
  afterEach(() => {
    stopCatching();
    delete (document as unknown as Record<string, unknown>).visibilityState;
  });

  it('a rejected promise: the bar says so, as the alert, in the words given (no reference nobody has)', () => {
    reject(new TypeError('Failed to fetch'));
    expect(barText()).toBe('Đã có lỗi xảy ra. Vui lòng thử lại.');
    expect(alerts('Đã có lỗi xảy ra. Vui lòng thử lại.')).toBe(1);
    reject('x');
    expect(barText()).toBe('Đã có lỗi xảy ra. Vui lòng thử lại.');
    v.clear();
    reject(new Error('api'));
    expect(barText()).toBe('Mất kết nối.');
  });

  it('an AbortError is a request cancelled on purpose: nothing', () => {
    reject(new DOMException('aborted', 'AbortError'));
    reject({ name: 'AbortError' });
    expect(barText()).toBeNull();
  });

  it('while the tab is hidden: nothing is shown; the last failure is said once when the tab shows again', () => {
    hidden = true;
    reject(new Error('x'));
    reject(new Error('api'));
    expect(barText()).toBeNull();
    document.dispatchEvent(new Event('visibilitychange')); // still hidden
    expect(barText()).toBeNull();
    hidden = false;
    document.dispatchEvent(new Event('visibilitychange'));
    expect(barText()).toBe('Mất kết nối.');
    expect(document.querySelectorAll('.error-bar').length).toBe(1);
    v.bar.querySelector('button')!.click();
    document.dispatchEvent(new Event('visibilitychange')); // nothing kept any more
    expect(barText()).toBeNull();
  });

  it('a cancelled request while hidden is not kept, and a page left while hidden says nothing later', () => {
    hidden = true;
    reject(new DOMException('aborted', 'AbortError'));
    hidden = false;
    document.dispatchEvent(new Event('visibilitychange'));
    expect(barText()).toBeNull();
    hidden = true;
    reject(new Error('x'));
    window.dispatchEvent(new Event('pagehide'));
    window.dispatchEvent(new Event('pageshow'));
    hidden = false;
    document.dispatchEvent(new Event('visibilitychange'));
    expect(barText()).toBeNull();
  });

  it('a leave that was cancelled is over at the buyer\'s next pointerdown or keydown: a fault after it is said', () => {
    for (const input of ['pointerdown', 'keydown']) {
      window.dispatchEvent(new Event('beforeunload'));
      reject(new Error('x'));
      expect(barText()).toBeNull();
      document.body.dispatchEvent(new Event(input, { bubbles: true }));
      reject(new Error('x'));
      expect(barText()).not.toBeNull();
      v.clear();
    }
  });

  it('while the page is being left (beforeunload, pagehide): nothing; a leave that was cancelled ends', () => {
    window.dispatchEvent(new Event('beforeunload'));
    reject(new Error('x'));
    expect(barText()).toBeNull();
    lay.advance(LEAVING_MS);
    reject(new Error('x'));
    expect(barText()).not.toBeNull();
    v.clear();
    window.dispatchEvent(new Event('pagehide'));
    lay.advance(60_000);
    reject(new Error('x'));
    expect(barText()).toBeNull();
    window.dispatchEvent(new Event('pageshow'));
    reject(new Error('x'));
    expect(barText()).not.toBeNull();
  });

  it('an exception in this site\'s own script: said; another origin\'s (an extension, a widget), or one without an error object: nothing', () => {
    thrown(new Error('boom'), 'chrome-extension://abcdef/content.js');
    thrown(new Error('boom'), 'https://challenges.cloudflare.com/turnstile/v0/api.js');
    thrown(null, `${location.origin}/_web/checkout.js`); // "Script error."
    thrown('a string', `${location.origin}/_web/checkout.js`);
    const foreign = new Error('boom');
    foreign.stack = 'Error: boom\n    at https://example.org/x.js:1:1';
    thrown(foreign, '');
    expect(barText()).toBeNull();
    thrown(new Error('boom'), `${location.origin}/_web/checkout.js`);
    expect(barText()).toBe('Đã có lỗi xảy ra. Vui lòng thử lại.');
    v.clear();
    const mine = new Error('boom');
    mine.stack = `Error: boom\n    at ${location.origin}/_web/checkout.js:1:1`;
    thrown(mine, '');
    expect(barText()).toBe('Đã có lỗi xảy ra. Vui lòng thử lại.');
  });

  it('the same failure again and again: one bar, written once, and not brought back once closed', () => {
    reject(new Error('x'));
    const node = v.bar.querySelector('.error-bar-text')!.firstChild;
    reject(new Error('y'));
    reject(new Error('z'));
    expect(v.bar.querySelector('.error-bar-text')!.firstChild).toBe(node);
    expect(document.querySelectorAll('.error-bar').length).toBe(1);
    v.bar.querySelector('button')!.click();
    reject(new Error('x'));
    expect(barText()).toBeNull();
  });

  it('it goes with the buyer\'s next press (and can then be said again), and with a page restored from the back/forward cache', () => {
    reject(new Error('x'));
    expect(barText()).not.toBeNull();
    lay.advance(READ_MS - 1);
    press(); // a stray tap before it could be read: it stays
    expect(barText()).not.toBeNull();
    lay.advance(1);
    press();
    expect(barText()).toBeNull();
    reject(new Error('x'));
    expect(barText()).not.toBeNull();
    window.dispatchEvent(Object.assign(new Event('pageshow'), { persisted: true }));
    expect(barText()).toBeNull();
    // × and Escape close it at once, however new it is
    reject(new Error('x'));
    document.body.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    expect(barText()).toBeNull();
  });

  it('closing the bar is not a press: an inline error\'s scroll rule is untouched by it', () => {
    reject(new Error('x'));
    v.bar.querySelector('button')!.click();
    reject(new Error('x'));
    expect(barText()).toBeNull(); // still the same, closed message
  });

  it('after stopping, nothing is listened to', () => {
    stopCatching();
    reject(new Error('x'));
    expect(barText()).toBeNull();
  });
});

describe('the two copies of the module', () => {
  it('apps/web and apps/waiting-page have the same error-visible.ts', () => {
    const here = resolve(process.cwd(), 'src/error-visible.ts');
    const web = readFileSync(resolve(process.cwd(), '../web/src/error-visible.ts'), 'utf8');
    const waiting = readFileSync(resolve(process.cwd(), '../waiting-page/src/error-visible.ts'), 'utf8');
    expect(readFileSync(here, 'utf8')).toBe(web);
    expect(waiting).toBe(web);
  });
});

describe('watchErrors', () => {
  it('does nothing where there is no layout to ask (this test DOM), once per document where there is', () => {
    expect(typeof document.elementsFromPoint).not.toBe('function');
    expect(watchErrors(document, { closeLabel: 'x' })).toBeNull();
    const a = watchErrors(document, { closeLabel: 'x', env: lay });
    expect(a).not.toBeNull();
    expect(watchErrors(document, { closeLabel: 'y', env: lay })).toBe(a);
    a!.stop();
  });
});
