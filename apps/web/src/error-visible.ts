// An error message must be SEEN, also when the place it is rendered in is scrolled away or covered (GO-API-130).
// The pages keep writing their errors inline, as before (`.error`, role=alert, next to the form). This module
// watches those elements and, each time one shows a message (an "episode"):
//   1. checks whether it is fully inside the visual viewport and not under something else (a sticky bar, an
//      overlay, the soft keyboard: the visual viewport ends above it);
//   2. if not, and the buyer just pressed something, scrolls it to the middle of the screen;
//   3. if it still cannot be seen (or nobody pressed anything: a background refusal must not move the page),
//      repeats the text in one fixed bar at the bottom of the visual viewport, above any bar pinned there,
//      inside the open modal dialog if there is one.
// The inline message stays where it is. The bar goes when the inline one is in view again, is cleared or
// replaced, or the buyer closes it; it never takes the focus.
// Screen readers: the inline message keeps its role=alert and the bar's copy is aria-hidden, so a message is
// announced once. Only when there is nothing inline to announce (a message without a home, or one inside a
// hidden container) is the bar's text itself the alert; a countdown in it ticks with aria-live=off, like
// retry-countdown.ts does inline.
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
/** A press counts for this long as the cause of an error (a slow answer still scrolls to its message). */
export const GESTURE_MS = 15_000;
/** The inline message must stay in view this long before the bar goes (a flick past it does not count). */
export const SEEN_MS = 500;
const SCROLL_SETTLE_MS = 700;
const GAP = 12;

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

interface Active {
  /** The inline element; null for a message without a home (show()). */
  el: HTMLElement | null;
  text: string;
  /** The bar shows this message. */
  barred: boolean;
  dismissed: boolean;
  /** Since when the inline element has been in view while the bar shows (ms), or null. */
  seenSince: number | null;
}

export class ErrorVisibility {
  readonly bar: HTMLElement;
  private readonly textEl: HTMLElement;
  private readonly env: Env;
  private readonly last = new WeakMap<Element, string>();
  private readonly episodeAt = new WeakMap<Element, number>();
  private active: Active | null = null;
  private lastGesture = -Infinity;
  private serial = 0;
  private framed = false;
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
    const close = doc.createElement('button');
    close.type = 'button';
    close.className = 'error-bar-close';
    close.setAttribute('aria-label', o.closeLabel);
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
    const gesture = () => { this.lastGesture = this.env.now(); };
    on(doc, 'click', gesture, { capture: true });
    on(doc, 'submit', gesture, { capture: true });
    on(doc, 'keydown', (ev) => { if ((ev as KeyboardEvent).key === 'Enter') gesture(); }, { capture: true });
    const moved = () => this.onMoved();
    on(win, 'scroll', moved, { capture: true, passive: true });
    on(win, 'resize', moved);
    on(win?.visualViewport, 'resize', moved);
    on(win?.visualViewport, 'scroll', moved);
    this.observer = new MutationObserver((records) => this.scan(records));
    this.observer.observe(doc.documentElement, {
      subtree: true, childList: true, characterData: true, attributes: true, attributeFilter: ['hidden', 'class', 'open'],
    });
    this.scan();
    return this;
  }

  stop(): void {
    this.observer?.disconnect();
    this.observer = null;
    for (const c of this.cleanups.splice(0)) c();
    this.end();
    this.bar.remove();
  }

  /** The text `el` shows as an error right now ('' when it shows none). */
  private shown(el: HTMLElement): string {
    return !el.isConnected || el.hidden ? '' : (el.textContent ?? '').trim();
  }

  private watched(): HTMLElement[] {
    return [...this.doc.querySelectorAll<HTMLElement>(ERROR_SELECTOR)].filter((el) => !el.closest(OFF));
  }

  /**
   * Reads the error elements again. With the mutation records of a change, an element they touch starts a new
   * episode even when its text is the same as before (the same refusal after another press), unless nothing
   * was pressed since its last one (a page that re-renders the same text every second is not a new error).
   */
  scan(records: MutationRecord[] = []): void {
    const touched = new Set<Element>();
    for (const r of records) {
      const n = r.target.nodeType === 1 ? r.target as Element : r.target.parentElement;
      if (!n || this.bar.contains(n)) continue;
      const el = n.closest(ERROR_SELECTOR);
      // a `hidden` / `class` change counts for the element itself only (an ancestor's does not rewrite it)
      if (el && (r.type !== 'attributes' || el === n)) touched.add(el);
    }
    let first: HTMLElement | null = null;
    for (const el of this.watched()) {
      const text = this.shown(el);
      const before = this.last.get(el) ?? '';
      this.last.set(el, text);
      const changed = text !== before;
      if (!text) {
        if (changed && this.active?.el === el) this.end();
        continue;
      }
      if (!changed && !touched.has(el)) continue;
      if (before && el.getAttribute('aria-live') === 'off') {
        // a countdown's tick: the same message, a second less
        if (this.active?.el === el) this.retext(text, true);
        continue;
      }
      if (!changed && this.lastGesture <= (this.episodeAt.get(el) ?? -Infinity)) continue;
      first ??= el;
    }
    const a = this.active;
    if (a?.el && !first) {
      // the element the bar speaks for is gone, or is no error any more (not watched, e.g. revealed by hand)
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

  /** A message without a place in the page (an unexpected failure): the bar is its only home. */
  show(text: string): void {
    const a = this.active;
    if (a && a.el === null && a.text === text && a.barred) return; // the same message does not stack or repeat
    this.serial++;
    this.active = { el: null, text, barred: false, dismissed: false, seenSince: null };
    this.raise();
  }

  /** Takes back the message of show(). */
  clear(): void {
    if (this.active?.el === null) this.end();
  }

  private episode(el: HTMLElement, o: RevealOptions): void {
    const env = this.env;
    const serial = ++this.serial;
    const now = env.now();
    this.episodeAt.set(el, now);
    this.active = { el, text: this.shown(el), barred: false, dismissed: false, seenSince: null };
    const state = seen(el, env);
    if (state === 'visible') return this.lower();
    const pressed = now - this.lastGesture <= GESTURE_MS;
    if (state === 'unrendered' || o.scroll === false || !pressed) return this.raise();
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
    // the inline element announces itself (role=alert) when it is rendered: the copy is for the eyes only.
    // Nothing inline to announce it (no home, not rendered, or outside the open modal, where the page is inert
    // to assistive technology): the bar's text is the alert.
    const host = this.bar.parentElement;
    const alone = a.el === null || this.env.rect(a.el) === null || (!!host && host !== this.doc.body && !host.contains(a.el));
    const t = this.textEl;
    if (alone) {
      t.removeAttribute('aria-hidden');
      t.removeAttribute('aria-live');
      t.setAttribute('role', 'alert');
    } else {
      t.removeAttribute('role');
      t.removeAttribute('aria-live');
      t.setAttribute('aria-hidden', 'true');
    }
    if (t.textContent !== a.text) t.textContent = a.text;
    this.place();
  }

  /** Takes the bar away (the message itself stays active inline). */
  private lower(): void {
    if (this.active) { this.active.barred = false; this.active.seenSince = null; }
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

  /** The bar belongs in the top layer's open modal dialog (outside it, it would be behind it), else in body. */
  private host(): Element {
    const doc = this.doc;
    let open = this.env.modals();
    if (!open.length) {
      // the apps' own modals: role=dialog aria-modal=true boxes (assistive technology stays inside them)
      open = [...doc.querySelectorAll('[aria-modal="true"]')].filter((d) => !d.closest('[hidden]') && !this.bar.contains(d));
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
    const typing = f && !this.bar.contains(f) && f.matches('input, textarea, select, [contenteditable]') ? env.rect(f) : null;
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

/**
 * A failure no code caught (a rejected promise, an exception in a handler) leaves a button that seems dead: the
 * bar says so, in the page's own generic wording. Errors of other origins' scripts (no error object) are not ours.
 */
export function catchUnexpected(win: Window, v: ErrorVisibility, text: (reason: unknown) => string): void {
  win.addEventListener('unhandledrejection', (ev) => v.show(text((ev as PromiseRejectionEvent).reason)));
  win.addEventListener('error', (ev) => { if ((ev as ErrorEvent).error instanceof Error) v.show(text((ev as ErrorEvent).error)); });
}
