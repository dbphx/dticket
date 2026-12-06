// DOM rendering of a ViewModel. All text goes through textContent (no HTML injection from status.message
// or event titles).
import { clamp } from './clamp.js';
import type { Strings } from './i18n.js';
import { setPose, type Pose } from './mascot.js';
import type { ViewKind, ViewModel } from './view.js';
import { pauseWhenHidden, walkPercent, walkState, walker, type Walker } from './walker.js';

/** Position updates reach screen readers at most this often (ruling 8); state changes go at once. */
export const LIVE_THROTTLE_MS = 30_000;

export class LiveAnnouncer {
  private lastKind: ViewKind | null = null;
  private lastAt = -Infinity;
  private lastText = '';

  constructor(private readonly el: HTMLElement, private readonly now: () => number = Date.now) {}

  update(kind: ViewKind, text: string): void {
    const t = this.now();
    const changedKind = kind !== this.lastKind;
    if (text === this.lastText && !changedKind) return;
    if (!changedKind && t - this.lastAt < LIVE_THROTTLE_MS) return;
    // countdown headlines tick every second: announce PREQUEUE only when entering it
    if (!changedKind && kind === 'PREQUEUE') return;
    this.lastKind = kind;
    this.lastAt = t;
    this.lastText = text;
    this.el.textContent = text;
  }
}

/** Bé Tích's pose per screen: waiting, celebrating when called, sleepy while paused, puzzled when refused. */
export const POSE: Record<ViewKind, Pose> = {
  OFF: 'party', SCHEDULED: 'wait', PREQUEUE: 'wait', OPENING: 'wait', JOIN: 'wait', WAITING: 'wait', CALLED: 'party', ADMITTED: 'party',
  PAUSED: 'sleepy', DRAINING: 'sleepy', RECOVERING: 'sorry', REVOKED: 'confused', EXPIRED: 'sleepy',
};

export interface UiHandlers {
  onJoin(): void;
  onLeave(): void;
  /** A follower tab: take the admission another tab received and open checkout here instead. */
  onOpenHere(): void;
  /** Called, the verification was refused: retry the redeem now (GO-API-132). */
  onRetryCheck?(): void;
}

export interface UiExtras {
  error?: string | null;
  notice?: string | null;
  seq?: number | null;
  busy?: boolean;
  /** The error's text only counts its wait down: not read out again every second. */
  errorTicking?: boolean;
  /** Our turn, and another tab of this account already opened checkout. */
  otherTab?: boolean;
  /** Why the buyer is here again (the checkout's time ran out); null = nothing to say. */
  requeued?: string | null;
  /** The event page ("Về trang sự kiện", shown next to "Vào lại hàng chờ" when the turn is over); null = none. */
  eventPage?: string | null;
  /** Our turn, the verification was refused and the automatic retry waits: show "Thử lại". */
  retryCheck?: boolean;
}

function $(id: string): HTMLElement {
  const el = document.getElementById(id);
  if (!el) throw new Error(`#${id} missing`);
  return el;
}

function show(el: HTMLElement, text: string | null | undefined): void {
  el.hidden = !text;
  if (el.textContent !== (text ?? '')) el.textContent = text ?? ''; // render runs every second: the same text is not written again
}

export class Ui {
  private readonly live: LiveAnnouncer;
  private readonly els = {
    headline: $('headline'), requeued: $('requeued'), detail: $('detail'), note: $('note'), waiting: $('waiting'), progress: $('progress'),
    bar: $('bar'), eta: $('eta'), message: $('message'), events: $('events'), error: $('error'),
    join: $('join') as HTMLButtonElement, toEvent: $('to-event') as HTMLButtonElement, openHere: $('open-here') as HTMLButtonElement, leave: $('leave') as HTMLButtonElement, confirm: $('confirm'),
    mySeq: $('my-seq'), serving: $('serving'), mascot: $('mascot'),
    confirmText: $('confirm-text'), confirmYes: $('confirm-yes') as HTMLButtonElement, confirmNo: $('confirm-no') as HTMLButtonElement,
    botCheck: $('bot-check-text'), retryCheck: $('retry-check') as HTMLButtonElement,
  };
  private lastEvents = '';
  private eventPage: string | null = null;
  private lastServing = '';
  /** Bé Tích walking on the progress bar (decorative). */
  private readonly walker: Walker;

  constructor(private readonly t: Strings, h: UiHandlers) {
    this.live = new LiveAnnouncer($('live'));
    clamp(this.els.note, 2); // a long note: two lines and "…"; the whole on hover / tap / focus, and to screen readers
    document.documentElement.lang = t.lang;
    document.title = t.docTitle;
    this.els.confirmText.textContent = t.leaveConfirm;
    this.els.confirmYes.textContent = t.leaveYes;
    this.els.confirmNo.textContent = t.leaveNo;
    this.els.leave.textContent = t.leave;
    this.els.progress.setAttribute('aria-label', t.progressLabel);
    this.walker = walker(document, t.almostTurn);
    this.els.progress.append(this.walker.root);
    pauseWhenHidden(document);
    this.els.openHere.textContent = t.openHere;
    this.els.toEvent.textContent = t.toEvent;
    $('room').textContent = t.room;
    $('lbl-mine').textContent = t.yourNumber;
    $('lbl-serving').textContent = t.nowServing;
    this.els.join.addEventListener('click', () => h.onJoin());
    this.els.toEvent.addEventListener('click', () => { if (this.eventPage) location.assign(this.eventPage); });
    this.els.openHere.addEventListener('click', () => h.onOpenHere());
    this.els.retryCheck.textContent = t.retryCheck;
    this.els.retryCheck.addEventListener('click', () => h.onRetryCheck?.());
    // in-page confirm (ruling 7: never window.confirm)
    this.els.leave.addEventListener('click', () => {
      this.els.confirm.hidden = false;
      this.els.confirmNo.focus();
    });
    this.els.confirmNo.addEventListener('click', () => this.closeConfirm());
    this.els.confirmYes.addEventListener('click', () => { this.closeConfirm(); h.onLeave(); });
    this.els.confirm.addEventListener('keydown', (e) => { if (e.key === 'Escape') this.closeConfirm(); });
  }

  /** The verification step's line (GO-API-132): checking, or "tick the check below"; null hides it. */
  botCheck(text: string | null): void {
    show(this.els.botCheck, text);
  }

  private closeConfirm(): void {
    this.els.confirm.hidden = true;
    if (!this.els.leave.hidden) this.els.leave.focus();
  }

  render(vm: ViewModel, x: UiExtras = {}): void {
    const e = this.els;
    document.body.dataset.view = vm.kind;
    if (x.seq != null) document.body.dataset.seq = String(x.seq);
    else delete document.body.dataset.seq;
    if (x.otherTab) document.body.dataset.otherTab = '1';
    else delete document.body.dataset.otherTab;

    e.headline.textContent = vm.headline;
    show(e.requeued, x.requeued ?? null);
    show(e.detail, x.otherTab ? this.t.otherTab : x.notice ?? vm.detail);
    e.openHere.hidden = !x.otherTab;
    e.retryCheck.hidden = !x.retryCheck;
    show(e.note, vm.note);
    if (vm.note) e.note.title = vm.note;
    show(e.message, vm.message);
    // announced when it appears (role=alert); the per-second countdown that follows is silent
    if (x.errorTicking && e.error.textContent && !e.error.hidden) e.error.setAttribute('aria-live', 'off');
    else e.error.removeAttribute('aria-live');
    show(e.error, x.error);
    setPose(e.mascot, x.error ? 'sorry' : vm.held ? 'wait' : POSE[vm.kind]);

    const waiting = vm.progress !== null && (vm.kind === 'WAITING' || vm.kind === 'PAUSED' || vm.kind === 'CALLED');
    e.waiting.hidden = !waiting;
    if (!waiting) this.walker.set(null, 0);
    if (waiting) {
      const pct = walkPercent(vm.progress);
      e.bar.style.width = `${pct}%`;
      e.progress.setAttribute('aria-valuenow', String(pct));
      this.walker.set(walkState(vm), pct);
      show(e.eta, vm.eta ? `${this.t.etaLabel}: ${vm.eta}` : null);
      const fmt = (n: number) => n.toLocaleString(this.t.lang === 'en' ? 'en-US' : 'vi-VN');
      const seq = x.seq ?? null;
      // serving = seq − people ahead; once called, the board has reached our number
      const serving = seq === null ? null : vm.position !== null ? seq - vm.position : seq;
      e.mySeq.textContent = seq === null ? '—' : fmt(seq);
      const servingText = serving === null ? '—' : fmt(serving);
      if (servingText !== this.lastServing) {
        e.serving.textContent = servingText;
        if (this.lastServing) {
          e.serving.classList.remove('tick');
          void e.serving.offsetWidth; // restart the CSS animation
          e.serving.classList.add('tick');
        }
        this.lastServing = servingText;
      }
    }

    const evKey = JSON.stringify(vm.events);
    if (evKey !== this.lastEvents) {
      this.lastEvents = evKey;
      e.events.replaceChildren(...vm.events.map((ev) => {
        const li = document.createElement('li');
        const name = clamp(document.createElement('span'), 1, ev.title); // a long title: one line, the whole on hover / tap
        li.append(name);
        if (ev.badge) {
          const b = document.createElement('span');
          b.className = ev.soldOut ? 'badge soldout' : 'badge';
          b.textContent = ev.badge;
          li.append(b);
        }
        return li;
      }));
      e.events.hidden = vm.events.length === 0;
    }

    e.join.hidden = !vm.canJoin;
    e.join.textContent = vm.kind === 'EXPIRED' ? this.t.rejoin : this.t.join;
    e.join.disabled = !!x.busy;
    this.eventPage = x.eventPage ?? null;
    e.toEvent.hidden = !(vm.kind === 'EXPIRED' && this.eventPage);
    e.leave.hidden = !vm.canLeave;
    if (!vm.canLeave) e.confirm.hidden = true;

    const liveText = vm.kind === 'WAITING' && vm.eta ? `${vm.headline}. ${this.t.etaLabel}: ${vm.eta}`
      : x.otherTab ? `${vm.headline} ${this.t.otherTab}` : vm.headline;
    this.live.update(x.otherTab ? 'ADMITTED' : vm.kind, liveText);
  }
}
