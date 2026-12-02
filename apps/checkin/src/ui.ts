// DOM helpers and the result screen (spec 03 §4.5): OK closes by itself after 1.5 s, an error waits for a tap so
// staff can read the reason; a new result replaces the one on screen.
import type { Result } from './scan.js';

export const OK_CLOSE_MS = 1500;
export const STALE_WARN_MS = 2 * 60_000;
export const STALE_DANGER_MS = 10 * 60_000;

type Child = Node | string | null | undefined | false;

export function h<K extends keyof HTMLElementTagNameMap>(tag: K, attrs: Record<string, string | boolean | ((e: Event) => void)> = {}, ...kids: Child[]): HTMLElementTagNameMap[K] {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (typeof v === 'function') el.addEventListener(k.replace(/^on/, ''), v);
    else if (v === true) el.setAttribute(k, '');
    else if (v !== false) el.setAttribute(k, v);
  }
  for (const c of kids) if (c) el.append(c);
  return el;
}

export function fmtClock(ms: number): string {
  const d = new Date(ms);
  const p = (n: number) => String(n).padStart(2, '0');
  return `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
}

/** The status bar colour of "Đồng bộ lúc …": orange after 2 min without a sync, red after 10 (scanning still works). */
export function syncLevel(now: number, lastSyncAt: number | null): 'none' | 'ok' | 'warn' | 'danger' {
  if (lastSyncAt === null) return 'none';
  const age = now - lastSyncAt;
  return age > STALE_DANGER_MS ? 'danger' : age > STALE_WARN_MS ? 'warn' : 'ok';
}

export class ResultView {
  private timer: ReturnType<typeof setTimeout> | null = null;
  private title: HTMLElement;
  private detail: HTMLElement;
  private code: HTMLElement;

  constructor(private readonly el: HTMLElement, private readonly onClose: () => void = () => {}) {
    this.title = el.querySelector('[data-r="title"]')!;
    this.detail = el.querySelector('[data-r="detail"]')!;
    this.code = el.querySelector('[data-r="code"]')!;
    el.addEventListener('click', () => this.close());
  }

  /** An error result is on screen waiting for a tap: camera frames are not read meanwhile. */
  get blocking(): boolean {
    return !this.el.hidden && this.el.dataset.tone !== 'green';
  }

  show(r: Result, code?: string | null): void {
    if (this.timer) clearTimeout(this.timer);
    this.title.textContent = r.title;
    this.detail.textContent = r.detail;
    this.code.textContent = code ?? r.ticket?.code ?? '';
    this.el.dataset.kind = r.kind;
    this.el.dataset.tone = r.tone;
    this.el.hidden = false;
    if (r.tone === 'green') this.timer = setTimeout(() => this.close(), OK_CLOSE_MS);
    else this.vibrate();
  }

  close(): void {
    if (this.timer) clearTimeout(this.timer);
    this.timer = null;
    if (this.el.hidden) return;
    this.el.hidden = true;
    delete this.el.dataset.kind;
    delete this.el.dataset.tone;
    this.onClose();
  }

  private vibrate(): void {
    try {
      navigator.vibrate?.(this.el.dataset.kind === 'ALREADY' ? [400] : [120, 60, 120]);
    } catch { /* no vibration */ }
  }
}

let audio: AudioContext | null = null;
/** 1 beep for OK, 2 for an error (spec 03 §4.5); silent where audio is not allowed yet. */
export function beep(times: number): void {
  try {
    audio ??= new AudioContext();
    for (let i = 0; i < times; i++) {
      const o = audio.createOscillator();
      const g = audio.createGain();
      o.connect(g).connect(audio.destination);
      g.gain.value = 0.15;
      const t = audio.currentTime + i * 0.2;
      o.frequency.value = times === 1 ? 880 : 330;
      o.start(t);
      o.stop(t + 0.12);
    }
  } catch { /* no audio */ }
}
