// An error message must be SEEN, also when the place it is rendered in is scrolled away or covered (GO-API-130).
// The pages keep writing their errors inline, as before (`.error`, role=alert, next to the form). This module
// watches those elements and, each time one shows a message (an "episode"):
//   1. checks whether it is fully inside the visual viewport and not under something else (a sticky bar, an
//      overlay, the soft keyboard: the visual viewport ends above it);
//   2. if not, and it answers what the buyer just pressed (the press was at most 5 s ago, in the same part of
//      the page, and the buyer has not scrolled since), scrolls it to the middle of the screen;
//   3. if it still cannot be seen (or it is no answer to a press: a background refusal must not move the
//      page), repeats the text in one fixed bar at the bottom of the visual viewport, above any bar pinned
//      there, inside the open modal dialog if there is one.
// The inline message stays where it is. The bar goes when the inline one is in view again, is cleared or
// replaced, or the buyer closes it; it never takes the focus.
// Screen readers: the inline message keeps its role=alert and the bar's copy is aria-hidden, so a message is
// announced once. Only when there is nothing inline to announce (a message without a home, or one inside a
// hidden container) is the bar's text itself the alert; a countdown in it ticks with aria-live=off, like
// retry-countdown.ts does inline.
// Escape closes the bar (not while a dialog is open or focused: Escape is that dialog's). The key is only
// listened to, never preventDefault-ed or stopped: the page's own Escape handlers run as well.
// The same file serves apps/web and apps/waiting-page (the apps share no code: keep the two copies identical).

export interface Box { left: number; top: number; right: number; bottom: number }

/** What the mechanism needs from the browser's layout; tests give their own. */
export interface Env {
  /** The visual viewport, in the coordinates getBoundingClientRect answers in. */
  viewport(): Box;
  /** What `position: fixed` measures against. */
  layout(): { width: number; height: number };
  /** The element's box; null when it is not rendered (display none, a hidden ancestor, detached). */
  rect(el: Element): Box | null;
  /** The element on top at a point (the error bar itself is looked through); null outside the viewport. */
  hit(x: number, y: number): Element | null;
  /** The open modal <dialog>s (the top layer), in document order. */
  modals(): Element[];
  /** CSS `position` of an element (to find a bar pinned to the bottom edge). */
  position(el: Element): string;
  reducedMotion(): boolean;
  /** Brings `el` to the middle of the visual viewport. */
  scroll(el: Element, smooth: boolean): void;
  /** Calls back when the scroll started by `scroll` is over. */
  settled(smooth: boolean, then: () => void): void;
  now(): number;
  /** Runs `fn` once, before the next paint (scroll and resize handling). */
  frame(fn: () => void): void;
  later(fn: () => void, ms: number): void;
}

export type Seen = 'visible' | 'outside' | 'covered' | 'unrendered';

/** The part of `r` inside `vp` is as large as it can be (all of it, or the whole viewport for a larger box). */
export function inside(r: Box, vp: Box): boolean {
  const w = r.right - r.left;
  const h = r.bottom - r.top;
  const iw = Math.min(r.right, vp.right) - Math.max(r.left, vp.left);
  const ih = Math.min(r.bottom, vp.bottom) - Math.max(r.top, vp.top);
  return iw >= Math.min(w, vp.right - vp.left) - 1 && ih >= Math.min(h, vp.bottom - vp.top) - 1 && iw > 0 && ih > 0;
}

/** Can the buyer see `el` right now? Covered: another element (not its own box) is on top of it. */
export function seen(el: Element, env: Env): Seen {
  const r = env.rect(el);
  if (!r) return 'unrendered';
  const vp = env.viewport();
  if (!inside(r, vp)) return 'outside';
  const top = Math.max(r.top, vp.top);
  const bottom = Math.min(r.bottom, vp.bottom);
  const x = (Math.max(r.left, vp.left) + Math.min(r.right, vp.right)) / 2;
  const edge = Math.min(3, (bottom - top) / 2);
  for (const y of [(top + bottom) / 2, top + edge, bottom - edge]) {
    const h = env.hit(x, y);
    // its own box, a child, or an ancestor showing through a gap of an inline box: not covered
    if (h && !el.contains(h) && !h.contains(el)) return 'covered';
    if (!h) return 'outside';
  }
  return 'visible';
}

/** Marks the bar (and anything that must not be watched: `data-error-visible="off"`). */
const OFF = '[data-error-visible="off"]';
/** The error elements of the pages; `data-error-visible` opts in a message that has neither. */
export const ERROR_SELECTOR = '.error, [role="alert"], [data-error-visible]';
/** An error answers a press made at most this long ago; a later one came by itself and does not move the page. */
export const PRESS_MS = 5_000;
/** The inline message must stay in view this long before the bar goes (a flick past it does not count). */
export const SEEN_MS = 500;
/** A catch-all message goes with the buyer's next press only once it has been up this long (a stray tap right
 *  after it appeared must not take away the only trace of a fault); × and Escape close it at any time. */
export const READ_MS = 4_000;
const SCROLL_SETTLE_MS = 700;
const GAP = 12;
const SCROLL_KEYS = new Set(['PageUp', 'PageDown', 'Home', 'End', 'ArrowUp', 'ArrowDown', ' ']);
const TYPING = 'input, textarea, select, [contenteditable]';

/**
 * The part of the page a control acts on: its nearest `[data-error-scope]`, else its form, else its section.
 * Fallback for a control in none of them: the page's `main`, i.e. any error of the page's content counts as its
 * answer; a control outside `main` too (the top bar) has no scope and no error answers it. An error is "in the
 * same part" when the pressed control's scope contains it; mark a region whose presses never cause the page's
 * error line (a seat map, a stepper list) with its own `data-error-scope`.
 */
export function scopeOf(el: Element): Element | null {
  return el.closest('[data-error-scope]') ?? el.closest('form') ?? el.closest('section') ?? el.closest('main');
}

function browserEnv(doc: Document, isBar: (el: Element) => boolean): Env {
  const win = doc.defaultView!;
  const root = doc.documentElement;
  const viewport = (): Box => {
    const vv = win.visualViewport;
    if (vv) return { left: vv.offsetLeft, top: vv.offsetTop, right: vv.offsetLeft + vv.width, bottom: vv.offsetTop + vv.height };
    return { left: 0, top: 0, right: root.clientWidth, bottom: win.innerHeight };
  };
  const rect = (el: Element): Box | null => {
    if (!el.isConnected || el.getClientRects().length === 0) return null;
    const r = el.getBoundingClientRect();
    return { left: r.left, top: r.top, right: r.right, bottom: r.bottom };
  };
  return {
    viewport,
    layout: () => ({ width: root.clientWidth || win.innerWidth, height: win.innerHeight }),
    rect,
    hit: (x, y) => doc.elementsFromPoint(x, y).find((e) => !isBar(e)) ?? null,
    modals: () => [...doc.querySelectorAll('dialog[open]')].filter((d) => {
      try {
        return d.matches(':modal');
      } catch {
        return true; // a browser without :modal: any open dialog may be the top layer
      }
    }),
    position: (el) => win.getComputedStyle(el).position,
    reducedMotion: () => !!win.matchMedia?.('(prefers-reduced-motion: reduce)').matches,
    scroll: (el, smooth) => {
      const behavior: ScrollBehavior = smooth ? 'smooth' : 'auto';
      const vp = viewport();
      const zoomedOrKeyboard = Math.abs(vp.bottom - vp.top - win.innerHeight) > 1 || vp.top > 1;
      const r = rect(el);
      if (zoomedOrKeyboard && r) {
        // scrollIntoView centres in the layout viewport, which the keyboard covers half of: centre in what shows
        win.scrollBy({ top: (r.top + r.bottom) / 2 - (vp.top + vp.bottom) / 2, behavior });
      } else {
        el.scrollIntoView({ block: 'center', inline: 'nearest', behavior });
      }
    },
    settled: (smooth, then) => {
      if (!smooth) { win.requestAnimationFrame(() => then()); return; }
      let done = false;
      const once = () => {
        if (done) return;
        done = true;
        doc.removeEventListener('scrollend', once, true);
        then();
      };
      doc.addEventListener('scrollend', once, true); // where the browser has it; the timer is the fallback
      win.setTimeout(once, SCROLL_SETTLE_MS);
    },
    now: () => Date.now(),
    frame: (fn) => { win.requestAnimationFrame(() => fn()); },
    later: (fn, ms) => { win.setTimeout(fn, ms); },
  };
}

export interface Options {
  /** The close button's accessible name ("Đóng thông báo lỗi"). */
  closeLabel: string;
  env?: Env;
}

export interface RevealOptions {
  /** false: never move the page for this message (it came by itself, not from a press); the bar shows it. */
  scroll?: boolean;
}

export interface ShowOptions {
  /** The message goes with the buyer's next press (they are trying again: a new failure says so itself). */
  untilPress?: boolean;
}

interface Active {
  /** The inline element; null for a message without a home (show()). */
  el: HTMLElement | null;
  text: string;
  /** The bar shows this message. */
  barred: boolean;
  dismissed: boolean;
  /** Since when the inline element has been in view while the bar shows (ms), or null. */
  seenSince: number | null;
  untilPress: boolean;
  /** When show() put it up (ms). */
  shownAt: number;
}

interface Press {
  at: number;
  /** scopeOf the pressed control, read at the press (the control may be redrawn before the answer comes). */
  scope: Element | null;
  /** The buyer scrolled since (wheel, touch, a scroll key): they are reading something else now. */
  moved: boolean;
}

let barIds = 0;

export class ErrorVisibility {
  readonly bar: HTMLElement;
  private readonly textEl: HTMLElement;
  private readonly env: Env;
  private readonly last = new WeakMap<Element, string>();
  private readonly episodeAt = new WeakMap<Element, number>();
  private active: Active | null = null;
  private press: Press | null = null;
  private serial = 0;
  private framed = false;
  /** The bar's text is the alert itself (nothing inline announces the message); null while the bar is down. */
  private alone: boolean | null = null;
  /** Watched elements the mutation records touched since the last frame, and "something else changed". */
  private readonly touched = new Set<HTMLElement>();
  private dirty = false;
  private scanFramed = false;
  private observer: MutationObserver | null = null;
  private readonly cleanups: Array<() => void> = [];

  constructor(private readonly doc: Document, o: Options) {
    const bar = doc.createElement('div');
    bar.className = 'error-bar';
    bar.setAttribute('data-error-visible', 'off');
    bar.hidden = true;
    const svgNs = 'http://www.w3.org/2000/svg';
    const icon = doc.createElementNS(svgNs, 'svg');
    icon.setAttribute('class', 'error-bar-icon');
    icon.setAttribute('viewBox', '0 0 24 24');
    icon.setAttribute('aria-hidden', 'true');
    icon.setAttribute('focusable', 'false');
    const path = doc.createElementNS(svgNs, 'path');
    path.setAttribute('fill', 'currentColor');
    path.setAttribute('d', 'M12 2a10 10 0 1 0 0 20 10 10 0 0 0 0-20Zm-1.2 5h2.4v7h-2.4V7Zm1.2 11.2a1.5 1.5 0 1 1 0-3 1.5 1.5 0 0 1 0 3Z');
    icon.append(path);
    const text = doc.createElement('p');
    text.className = 'error-bar-text';
    text.id = `error-bar-text-${++barIds}`;
    const close = doc.createElement('button');
    close.type = 'button';
    close.className = 'error-bar-close';
    close.setAttribute('aria-label', o.closeLabel);
    // tabbing to the button reads its name and then the message it closes (a description may point at
    // aria-hidden text)
    close.setAttribute('aria-describedby', text.id);
    close.title = o.closeLabel;
    close.textContent = '×';
    close.addEventListener('click', () => this.dismiss());
    bar.append(icon, text, close);
    this.bar = bar;
    this.textEl = text;
    this.env = o.env ?? browserEnv(doc, (e) => bar.contains(e));
  }

  /** Starts watching the document: its error elements, the buyer's presses, scrolling and resizing. */
  start(): this {
    if (this.observer) return this;
    const doc = this.doc;
    const win = doc.defaultView;
    const on = (target: EventTarget | null | undefined, type: string, fn: (ev: Event) => void, opts?: AddEventListenerOptions) => {
      if (!target) return;
      target.addEventListener(type, fn, opts);
      this.cleanups.push(() => target.removeEventListener(type, fn, opts));
    };
    // a press: a click (Enter or Space on a button is one too) or a form being submitted (Enter in a field).
    // Enter while merely typing is neither.
    const pressed = (ev: Event) => this.pressed(ev.target);
    on(doc, 'click', pressed, { capture: true });
    on(doc, 'submit', pressed, { capture: true });
    // the buyer's own scrolling (not the page's: focus() and scrollIntoView fire `scroll` too)
    const scrolled = () => { if (this.press) this.press.moved = true; };
    on(win, 'wheel', scrolled, { capture: true, passive: true });
    on(win, 'touchmove', scrolled, { capture: true, passive: true });
    on(doc, 'keydown', (ev) => {
      const k = ev as KeyboardEvent;
      const t = k.target instanceof Element ? k.target : null;
      if (k.key === 'Escape') return this.escape(k, t);
      if (SCROLL_KEYS.has(k.key) && !t?.closest(`${TYPING}, button, a[href], [role="button"]`)) scrolled();
    });
    // … and dragging the page's scrollbar: a mouse button pressed on the document element itself (the scrollbar
    // belongs to no content element), and the page scrolling while it is the last thing pressed
    let onScrollbar = false;
    on(doc, 'mousedown', (ev) => { onScrollbar = ev.target === doc.documentElement; }, { capture: true });
    on(doc, 'mouseup', () => { onScrollbar = false; }, { capture: true });
    const moved = () => { if (onScrollbar) scrolled(); this.onMoved(); };
    on(win, 'scroll', moved, { capture: true, passive: true });
    on(win, 'resize', moved);
    on(win?.visualViewport, 'resize', moved);
    on(win?.visualViewport, 'scroll', moved);
    this.observer = new MutationObserver((records) => this.observed(records));
    this.observer.observe(doc.documentElement, {
      subtree: true, childList: true, characterData: true, attributes: true, attributeFilter: ['hidden', 'class', 'open', 'role', 'data-error-visible'],
    });
    this.scan();
    return this;
  }

  stop(): void {
    this.observer?.disconnect();
    this.observer = null;
    for (const c of this.cleanups.splice(0)) c();
    this.touched.clear();
    this.end();
    this.bar.remove();
  }

  private pressed(target: EventTarget | null): void {
    if (!(target instanceof Element) || this.bar.contains(target)) return;
    const now = this.env.now();
    this.press = { at: now, scope: scopeOf(target), moved: false };
    const a = this.active;
    if (a?.el === null && a.untilPress && now - a.shownAt >= READ_MS) this.end();
  }

  /** Escape closes the bar, unless a dialog is open or has the focus (Escape is its own to close with). */
  private escape(ev: KeyboardEvent, target: Element | null): void {
    if (this.bar.hidden || ev.defaultPrevented) return;
    if (target?.closest('dialog, [role="dialog"]') || this.host() !== this.doc.body) return;
    this.dismiss();
  }

  /** The text `el` shows as an error right now ('' when it shows none). */
  private shown(el: HTMLElement): string {
    return !el.isConnected || el.hidden ? '' : (el.textContent ?? '').trim();
  }

  private isWatched(el: Element): el is HTMLElement {
    return el.matches(ERROR_SELECTOR) && !el.closest(OFF);
  }

  /**
   * The mutation observer's callback: only notes which watched elements the records touch (no query of the
   * document, no layout); the work is done once per frame, however many records there were.
   */
  private observed(records: MutationRecord[]): void {
    const a = this.active;
    for (const r of records) {
      const n = r.target.nodeType === 1 ? r.target as Element : r.target.parentElement;
      if (!n || this.bar.contains(n)) continue;
      if (r.type === 'childList' && (r.addedNodes[0] ?? r.removedNodes[0]) === this.bar && r.addedNodes.length + r.removedNodes.length === 1) continue; // the bar being moved
      const el = n.closest(ERROR_SELECTOR);
      if (el && !el.closest(OFF)) {
        // a `hidden` / `class` / `role` change counts for the element itself only (an ancestor's does not rewrite it)
        if (r.type !== 'attributes' || el === n) this.touched.add(el as HTMLElement);
      } else if (r.type === 'attributes' && this.last.has(n)) {
        this.touched.add(n as HTMLElement); // it lost the class that made it an error
      }
      if (r.type === 'childList') {
        for (const added of r.addedNodes) {
          if (added.nodeType !== 1 || this.bar === added) continue;
          const e = added as Element;
          if (this.isWatched(e)) this.touched.add(e);
          else if (e.firstElementChild) for (const w of e.querySelectorAll<HTMLElement>(ERROR_SELECTOR)) if (!w.closest(OFF)) this.touched.add(w);
        }
      }
      // while a message is up: the element it speaks for (watched or revealed by hand) may be gone or changed,
      // a container or a modal may have opened or closed
      if (a?.barred) this.dirty = true;
    }
    if ((!this.touched.size && !this.dirty) || this.scanFramed) return;
    this.scanFramed = true;
    this.env.frame(() => {
      this.scanFramed = false;
      const els = [...this.touched].sort((x, y) => (x.compareDocumentPosition(y) & 4 ? -1 : 1));
      this.touched.clear();
      this.dirty = false;
      this.process(els, true);
    });
  }

  /** Reads every error element of the document (once, at the start; the observer keeps up from there). */
  scan(): void {
    this.process([...this.doc.querySelectorAll<HTMLElement>(ERROR_SELECTOR)].filter((el) => !el.closest(OFF)), false);
  }

  /**
   * `els` in document order. An element the mutation records touched (`written`) starts a new episode even when
   * its text is the same as before (the same refusal after another press), unless nothing was pressed since its
   * last one (a page that re-renders the same text every second is not a new error).
   */
  private process(els: HTMLElement[], written: boolean): void {
    let first: HTMLElement | null = null;
    for (const el of els) {
      const text = el.isConnected && this.isWatched(el) ? this.shown(el) : '';
      const before = this.last.get(el) ?? '';
      this.last.set(el, text);
      const changed = text !== before;
      if (!text) {
        if (changed && this.active?.el === el) this.end();
        continue;
      }
      if (!changed && !written) continue;
      if (before && el.getAttribute('aria-live') === 'off') {
        // a countdown's tick: the same message, a second less
        if (this.active?.el === el) this.retext(text, true);
        continue;
      }
      if (!changed && (this.press?.at ?? -Infinity) <= (this.episodeAt.get(el) ?? -Infinity)) continue;
      first ??= el;
    }
    const a = this.active;
    if (a?.el && !first) {
      // the element the bar speaks for is gone, or was revealed by hand and the page wrote something else in it
      const text = this.shown(a.el);
      if (!text) this.end();
      else if (text !== a.text) {
        if (a.el.getAttribute('aria-live') === 'off') this.retext(text, true);
        else this.end();
      }
    }
    if (first) this.episode(first, {});
    else this.sync();
  }

  /**
   * Makes sure the message `el` shows is seen now (for a message this module does not watch by itself, or to
   * say "do not scroll"). The scan that follows the same change sees the episode as handled.
   */
  reveal(el: HTMLElement, o: RevealOptions = {}): void {
    const text = this.shown(el);
    if (!text) return;
    this.last.set(el, text);
    this.episode(el, o);
  }

  /**
   * A message without a place in the page (an unexpected failure): the bar is its only home. The same message
   * again changes nothing (not stacked, not read out again, not brought back once closed) until it is cleared.
   */
  show(text: string, o: ShowOptions = {}): void {
    const a = this.active;
    if (a && a.el === null && a.text === text) return;
    this.serial++;
    this.active = { el: null, text, barred: false, dismissed: false, seenSince: null, untilPress: !!o.untilPress, shownAt: this.env.now() };
    this.raise();
  }

  /** Takes back the message of show(). */
  clear(): void {
    if (this.active?.el === null) this.end();
  }

  /** The error answers the buyer's last press: a recent one, in the same part of the page, and they stayed there. */
  private answersPress(el: HTMLElement, now: number): boolean {
    const p = this.press;
    return !!p && now - p.at <= PRESS_MS && !p.moved && !!p.scope?.contains(el);
  }

  private episode(el: HTMLElement, o: RevealOptions): void {
    const env = this.env;
    const serial = ++this.serial;
    const now = env.now();
    this.episodeAt.set(el, now);
    this.active = { el, text: this.shown(el), barred: false, dismissed: false, seenSince: null, untilPress: false, shownAt: now };
    const state = seen(el, env);
    if (state === 'visible') return this.lower();
    if (state === 'unrendered' || o.scroll === false || !this.answersPress(el, now)) return this.raise();
    this.lower(); // the previous message's bar, while this one scrolls into view
    const smooth = !env.reducedMotion();
    env.scroll(el, smooth);
    env.settled(smooth, () => {
      if (serial !== this.serial || this.active?.el !== el) return; // replaced or cleared meanwhile
      if (seen(el, env) === 'visible') this.lower();
      else this.raise();
    });
  }

  /** Shows the active message in the bar. */
  private raise(): void {
    const a = this.active;
    if (!a || a.dismissed) return;
    a.barred = true;
    a.seenSince = null;
    this.bar.hidden = false;
    this.mount();
    this.dress(true);
    this.place();
  }

  /**
   * Who announces the message. The inline element does (role=alert) when it is rendered: the bar's copy is for
   * the eyes only (aria-hidden). Nothing inline to announce it (no home, not rendered, or outside the open modal
   * the bar is in, where the page is inert to assistive technology): the bar's text is the alert. Worked out
   * again whenever the bar is shown or moves to another layer.
   */
  private dress(fresh: boolean): void {
    const a = this.active;
    if (!a?.barred) return;
    const host = this.bar.parentElement;
    const alone = a.el === null || this.env.rect(a.el) === null || (!!host && host !== this.doc.body && !host.contains(a.el));
    const t = this.textEl;
    if (!fresh && alone === this.alone) return;
    this.alone = alone;
    t.removeAttribute('aria-live');
    if (alone) {
      t.removeAttribute('aria-hidden');
      t.setAttribute('role', 'alert');
      t.textContent = a.text; // written after the role is on: read out now
    } else {
      t.removeAttribute('role');
      t.setAttribute('aria-hidden', 'true');
      if (t.textContent !== a.text) t.textContent = a.text;
    }
  }

  /** Takes the bar away (the message itself stays active inline). */
  private lower(): void {
    if (this.active) { this.active.barred = false; this.active.seenSince = null; }
    this.alone = null;
    this.bar.hidden = true;
    this.textEl.textContent = '';
    this.textEl.removeAttribute('role');
  }

  private end(): void {
    this.serial++;
    this.active = null;
    this.lower();
  }

  private dismiss(): void {
    if (this.active) this.active.dismissed = true;
    this.lower();
  }

  /** New text for the same message; `tick`: a countdown's second, not to be read out again. */
  private retext(text: string, tick: boolean): void {
    const a = this.active;
    if (!a) return;
    a.text = text;
    if (!a.barred) return;
    if (tick && this.textEl.getAttribute('role') === 'alert') this.textEl.setAttribute('aria-live', 'off');
    this.textEl.textContent = text;
  }

  /**
   * Where the bar goes: into the open modal <dialog> (the top layer: outside it the bar would be behind it), or
   * into one of the apps' own modals (role=dialog aria-modal=true) when that is an overlay over the whole
   * screen; else the body. An aria-modal box that sits in the page (the waiting page's "Rời hàng?") covers
   * nothing and leaves the page's own alert live, so it is no host.
   */
  private host(): Element {
    const doc = this.doc;
    const env = this.env;
    let open = env.modals();
    if (!open.length) {
      const vp = env.viewport();
      open = [...doc.querySelectorAll('[aria-modal="true"]')].filter((d) => {
        if (this.bar.contains(d) || env.position(d) !== 'fixed') return false;
        const r = env.rect(d);
        return !!r && r.left <= vp.left + 1 && r.top <= vp.top + 1 && r.right >= vp.right - 1 && r.bottom >= vp.bottom - 1;
      });
    }
    return open[open.length - 1] ?? doc.body;
  }

  private mount(): void {
    const host = this.host();
    if (this.bar.parentNode !== host) host.append(this.bar);
  }

  /** Bottom of the visual viewport (above the soft keyboard), above a bar pinned to that edge. */
  private place(): void {
    const env = this.env;
    const vp = env.viewport();
    const lay = env.layout();
    let pinned = 0;
    const half = (vp.top + vp.bottom) / 2;
    for (let n = env.hit((vp.left + vp.right) / 2, vp.bottom - 2); n && n !== this.doc.body && n !== this.doc.documentElement; n = n.parentElement) {
      const pos = env.position(n);
      if (pos !== 'fixed' && pos !== 'sticky') continue;
      const r = env.rect(n);
      // a bar at the bottom edge, not an overlay over the whole screen
      if (r && r.bottom >= vp.bottom - 1 && r.top > half) pinned = Math.max(pinned, vp.bottom - r.top);
    }
    const s = this.bar.style;
    s.left = `${Math.max(0, vp.left) + GAP}px`;
    s.right = `${Math.max(0, lay.width - vp.right) + GAP}px`;
    s.top = 'auto';
    s.bottom = `${Math.max(0, lay.height - vp.bottom) + pinned + GAP}px`;
    // never over the field being typed in: when the bar would lie on it, it goes to the top edge instead
    const f = this.doc.activeElement;
    const typing = f && !this.bar.contains(f) && f.matches(TYPING) ? env.rect(f) : null;
    const b = env.rect(this.bar);
    if (!typing || !b || typing.bottom <= b.top || typing.top >= b.bottom) return;
    const height = b.bottom - b.top;
    if (typing.top >= vp.top + GAP + height) { // room above the field
      s.bottom = 'auto';
      s.top = `${Math.max(0, vp.top) + GAP}px`;
    }
  }

  private onMoved(): void {
    if (this.framed || !this.active?.barred) return;
    this.framed = true;
    this.env.frame(() => {
      this.framed = false;
      this.sync();
    });
  }

  /** While the bar shows: keep it in place, in the right layer, and take it away once the inline message is seen. */
  sync(): void {
    const a = this.active;
    if (!a?.barred) return;
    this.mount();
    this.dress(false);
    this.place();
    if (!a.el) return;
    if (seen(a.el, this.env) !== 'visible') { a.seenSince = null; return; }
    const now = this.env.now();
    if (a.seenSince === null) {
      a.seenSince = now;
      const serial = this.serial;
      this.env.later(() => { if (serial === this.serial) this.sync(); }, SEEN_MS);
    } else if (now - a.seenSince >= SEEN_MS) {
      this.lower();
    }
  }
}

const installed = new WeakMap<Document, ErrorVisibility>();

/**
 * Watches this document's errors (once per document). Where there is no layout to ask (no elementsFromPoint:
 * a test DOM), it returns null and nothing is watched.
 */
export function watchErrors(doc: Document, o: Options): ErrorVisibility | null {
  const had = installed.get(doc);
  if (had) return had;
  if (!o.env && typeof doc.elementsFromPoint !== 'function') return null;
  const v = new ErrorVisibility(doc, o).start();
  installed.set(doc, v);
  return v;
}

/** The message `el` shows must be seen now (see ErrorVisibility.reveal); nothing when the page is not watched. */
export function revealError(el: HTMLElement, o: RevealOptions = {}): void {
  installed.get(el.ownerDocument)?.reveal(el, o);
}

/** An error without a place in the page: straight to the bar. */
export function showErrorBar(doc: Document, text: string): void {
  installed.get(doc)?.show(text);
}

/** How long after `beforeunload` a failure is taken for the navigation's own (a cancelled leave ends it). */
export const LEAVING_MS = 5_000;

/**
 * A failure no code caught (a rejected promise, an exception in a handler) leaves a button that seems dead: the
 * bar says so, in the words `text` gives. Not everything unhandled is a failure the buyer should hear of:
 *   - an AbortError is a request somebody cancelled on purpose;
 *   - while the page is being left (pagehide; 5 s after beforeunload), requests die with the navigation. A leave
 *     that was cancelled (the buyer stayed) is over at their next pointerdown or keydown: the page is evidently
 *     still here, and a failure from then on is said;
 *   - while the tab is hidden nothing is shown, but the last failure is kept and said when the tab shows again;
 *   - an exception of a script that is not this site's (an extension, a third-party widget: another origin's
 *     file, or no file and no stack of ours) is not ours to report.
 * The message goes with the buyer's next press (they try again; a new failure says so itself) and with a page
 * restored from the back/forward cache. Returns the function that stops listening.
 */
export function catchUnexpected(win: Window, v: ErrorVisibility, text: (reason: unknown) => string, now: () => number = Date.now): () => void {
  const doc = win.document;
  const origin = win.location.origin;
  let leftAt = -Infinity;
  let gone = false;
  /** The last failure that came while the tab was hidden (its text), for when it shows again. */
  let kept: string | null = null;
  const quiet = (reason: unknown): boolean =>
    (reason as { name?: unknown } | null)?.name === 'AbortError' || gone || now() - leftAt < LEAVING_MS;
  const ours = (ev: ErrorEvent): boolean => {
    if (!(ev.error instanceof Error)) return false; // "Script error." of another origin, a resource that failed
    if (ev.filename) return ev.filename.startsWith(`${origin}/`);
    return !!ev.error.stack && ev.error.stack.includes(origin);
  };
  const say = (reason: unknown) => {
    if (quiet(reason)) return;
    if (doc.visibilityState === 'hidden') kept = text(reason);
    else v.show(text(reason), { untilPress: true });
  };
  const here = () => { leftAt = -Infinity; };
  const visible = () => {
    if (doc.visibilityState === 'hidden' || kept === null) return;
    const t = kept;
    kept = null;
    if (!gone) v.show(t, { untilPress: true });
  };
  const listeners: Array<[string, (ev: Event) => void]> = [
    ['unhandledrejection', (ev) => say((ev as PromiseRejectionEvent).reason)],
    ['error', (ev) => { if (ours(ev as ErrorEvent)) say((ev as ErrorEvent).error); }],
    ['beforeunload', () => { leftAt = now(); }],
    ['pagehide', () => { gone = true; kept = null; }],
    ['pointerdown', here],
    ['keydown', here],
    ['pageshow', (ev) => { gone = false; leftAt = -Infinity; if ((ev as PageTransitionEvent).persisted) v.clear(); }],
  ];
  for (const [type, fn] of listeners) win.addEventListener(type, fn, true);
  doc.addEventListener('visibilitychange', visible);
  return () => {
    for (const [type, fn] of listeners) win.removeEventListener(type, fn, true);
    doc.removeEventListener('visibilitychange', visible);
  };
}
