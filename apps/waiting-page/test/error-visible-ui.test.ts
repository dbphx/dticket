// @vitest-environment jsdom
// The waiting page's error line (#error, rendered by Ui every second) with the error bar of error-visible.ts.
import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { ErrorVisibility, type Box, type Env } from '../src/error-visible.js';
import { EN, VI } from '../src/i18n.js';
import { Ui } from '../src/ui.js';
import type { ViewModel } from '../src/view.js';

const html = readFileSync(resolve(process.cwd(), 'index.html'), 'utf8');
const JOIN: ViewModel = {
  kind: 'JOIN', headline: VI.joinPrompt, detail: null, note: null, position: null, eta: null, progress: null,
  canJoin: true, canLeave: false, redirect: false, message: null, events: [],
};

/** The error line is below the fold and the page cannot scroll it into view. */
function layout(): Env & { scrolls: number; settle(): void; paint(): void } {
  const pending: Array<() => void> = [];
  const frames: Array<() => void> = [];
  const below: Box = { left: 16, top: 900, right: 359, bottom: 924 };
  return {
    scrolls: 0,
    viewport: () => ({ left: 0, top: 0, right: 375, bottom: 667 }),
    layout: () => ({ width: 375, height: 667 }),
    rect: (el) => (!el.isConnected || el.closest('[hidden]') ? null : el.id === 'error' ? below : null),
    hit: () => document.body,
    modals: () => [],
    position: () => 'static',
    reducedMotion: () => false,
    scroll() { this.scrolls++; },
    settled: (_s, then) => { pending.push(then); },
    now: () => Date.now(),
    frame: (fn) => { frames.push(fn); },
    later: () => {},
    paint: () => { for (const f of frames.splice(0)) f(); },
    settle: () => { for (const f of frames.splice(0)) f(); for (const f of pending.splice(0)) f(); },
  };
}

const flush = async () => { await new Promise<void>((r) => setTimeout(r, 0)); lay.paint(); };
let v: ErrorVisibility;
let lay: ReturnType<typeof layout>;
let ui: Ui;

beforeEach(() => {
  document.body.innerHTML = html.slice(html.indexOf('<body'), html.indexOf('<script'));
  lay = layout();
  v = new ErrorVisibility(document, { closeLabel: VI.closeError, env: lay }).start();
  ui = new Ui(VI, { onJoin: () => {}, onLeave: () => {}, onOpenHere: () => {} });
});
afterEach(() => { v.stop(); document.body.innerHTML = ''; });

const barText = () => (v.bar.hidden ? null : v.bar.querySelector('.error-bar-text')!.textContent);

describe('the waiting page: a refused join whose error line is out of view', () => {
  it('is repeated in the bar; the wait counts down there, silently; the same text every second changes nothing', async () => {
    ui.render(JOIN);
    await flush();
    expect(barText()).toBeNull();
    document.getElementById('join')!.click();
    ui.render(JOIN, { error: VI.overloaded(25), busy: true });
    await flush();
    expect(lay.scrolls).toBe(1);
    lay.settle(); // the scroll did not bring it into view
    expect(barText()).toBe(VI.overloaded(25));
    const text = v.bar.querySelector('.error-bar-text')!;
    expect(text.getAttribute('aria-hidden')).toBe('true'); // #error (role=alert) announced it: once
    const error = document.getElementById('error')!;
    expect(error.getAttribute('role')).toBe('alert');
    expect(error.hidden).toBe(false);

    // render runs every second: the same text is not written again (no new message, no scroll)
    const node = error.firstChild;
    ui.render(JOIN, { error: VI.overloaded(25), busy: true, errorTicking: true });
    await flush();
    expect(error.firstChild).toBe(node);
    expect(lay.scrolls).toBe(1);

    ui.render(JOIN, { error: VI.overloaded(24), busy: true, errorTicking: true });
    await flush();
    expect(error.getAttribute('aria-live')).toBe('off');
    expect(barText()).toBe(VI.overloaded(24));
    expect(lay.scrolls).toBe(1);
    expect(v.bar.querySelectorAll('[role="alert"]').length).toBe(0);

    // the wait is over: said in the bar too, then cleared with the line
    ui.render(JOIN, { error: VI.canRetry });
    await flush();
    lay.settle();
    expect(barText()).toBe(VI.canRetry);
    ui.render(JOIN, { error: null });
    await flush();
    expect(barText()).toBeNull();
    expect(document.querySelectorAll('.error-bar:not([hidden])').length).toBe(0);
  });

  it('the close button is named in the page\'s language', () => {
    expect(v.bar.querySelector('button')!.getAttribute('aria-label')).toBe('Đóng thông báo lỗi');
    expect(EN.closeError).toBe('Dismiss error message');
  });
});
