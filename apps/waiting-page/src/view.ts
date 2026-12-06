// The pure state → screen mapping (ruling 6). No DOM, no timers: ui.ts renders the ViewModel.
import type { ServerClock } from './clock.js';
import { VI, type Strings } from './i18n.js';
import type { StatusJson, TicketView } from './types.js';

/**
 * `updatedAt` older than this (by server time) → "Đang kết nối lại…" (§7.1). By design an origin outage
 * shorter than about 15 s shows no reconnecting message: the CDN keeps serving the last body
 * (stale-if-error) and the queue resumes before anyone needs telling. A failed poll (no body at all)
 * shows it at once.
 */
export const STALE_AFTER_MS = 15_000;

export type ViewKind =
  | 'OFF' | 'SCHEDULED' | 'PREQUEUE' | 'OPENING' | 'JOIN' | 'WAITING' | 'CALLED' | 'ADMITTED'
  | 'PAUSED' | 'DRAINING' | 'RECOVERING' | 'REVOKED' | 'EXPIRED';

export interface EventBadge { title: string; badge: string | null; soldOut: boolean }

export interface ViewModel {
  kind: ViewKind;
  headline: string;
  detail: string | null;
  note: string | null;
  /** People ahead (seq − serving), when waiting with a number. */
  position: number | null;
  eta: string | null;
  /** 0..1, when waiting with a number. */
  progress: number | null;
  canJoin: boolean;
  canLeave: boolean;
  /** Leave the page for `return` now (OFF, ADMITTED). */
  redirect: boolean;
  message: string | null;
  events: EventBadge[];
  /**
   * CALLED but held for a place in the checkout (WR_BUSY CHECKOUT_FULL / QUEUE_AHEAD): "almost your turn", not
   * "taking you to checkout" (GO-API-142): no celebration yet.
   */
  held?: boolean;
}

export interface ViewOpts {
  strings?: Strings;
  /** The latest status poll failed (origin down, 5xx, network). */
  pollFailed?: boolean;
}

export function formatCountdown(ms: number): string {
  const total = Math.max(0, Math.ceil(ms / 1000));
  const m = Math.floor(total / 60);
  const s = total % 60;
  return `${String(m).padStart(2, '0')}:${String(s).padStart(2, '0')}`;
}

/** opensAt as a local date and time in Vietnam (dd/mm/yyyy hh:mm, 24 h). */
export function formatOpensAt(iso: string, lang: 'vi' | 'en'): string {
  return new Intl.DateTimeFormat(lang === 'en' ? 'en-GB' : 'vi-VN', {
    timeZone: 'Asia/Ho_Chi_Minh', hour: '2-digit', minute: '2-digit', day: '2-digit', month: '2-digit', year: 'numeric',
    hour12: false,
  }).format(new Date(iso));
}

/** ETA ≈ position / advancePerSec, shown as a rounded minute range ("khoảng 3–5 phút"). */
export function etaText(position: number, advancePerSec: number, t: Strings): string | null {
  if (!(advancePerSec > 0) || position <= 0) return null;
  const min = position / advancePerSec / 60;
  if (min < 1) return t.etaUnderMinute;
  const lo = Math.floor(min);
  const hi = Math.max(lo + 1, Math.ceil(min * 1.3));
  return t.eta(lo, hi);
}

/** How long "Phòng chờ đã tắt — bạn có thể mua ngay." stays on screen before the page goes to the checkout. */
export const GATE_OFF_NOTICE_MS = 1_500;

/**
 * The queue went OFF while this page had seen it live (`sawQueue`): staff switched the event's waiting room off,
 * so the buyer is told before being sent on. A page that finds it OFF on arrival passes straight through.
 */
export function switchedOff(vm: ViewModel, sawQueue: boolean, t: Strings = VI): ViewModel {
  return vm.kind === 'OFF' && sawQueue ? { ...vm, headline: t.gateOff } : vm;
}

/**
 * Whether this page has seen its current queue live. `see()` rewrites an OFF after that into the switched-off
 * notice; `reset()` forgets it when the page moves to another queue (a new queue's OFF is not a switch-off).
 */
export class GateOffWatch {
  private saw = false;
  get sawQueue(): boolean { return this.saw; }
  see(vm: ViewModel, hasStatus: boolean, t: Strings = VI): ViewModel {
    const out = switchedOff(vm, this.saw, t);
    if (hasStatus && vm.kind !== 'OFF') this.saw = true;
    return out;
  }
  reset(): void { this.saw = false; }
}

export function view(s: StatusJson | null, ticket: TicketView | null, clock: ServerClock, opts: ViewOpts = {}): ViewModel {
  const t = opts.strings ?? VI;
  const base: ViewModel = {
    kind: 'RECOVERING', headline: t.reconnecting, detail: t.reconnectingDetail, note: null,
    position: null, eta: null, progress: null, canJoin: false, canLeave: false, redirect: false,
    message: s ? (t.lang === 'en' ? s.message.en ?? s.message.vi : s.message.vi) : null,
    // an event's own queue (qid = its event id) shows only that event, never the whole catalogue
    events: (s?.events ?? []).filter((e) => !s || s.qid === 'main' || e.eventId === s.qid).map((e) => ({
      title: e.title,
      badge: e.status === 'SOLD_OUT' ? t.soldOut : e.status === 'LOW' ? t.low : null,
      soldOut: e.status === 'SOLD_OUT',
    })),
  };
  const vm = (p: Partial<ViewModel>): ViewModel => ({ ...base, detail: null, ...p });

  if (!s) return base;
  // an event's own queue, scheduled and not open yet (OFF with its opensAt to come): the checkout refuses
  // orders until it opens (SALES_CLOSED QUEUE_NOT_OPEN), so stay and show when it opens. main's own
  // schedule never holds buyers back.
  if (s.state === 'OFF' && s.qid !== 'main' && s.opensAt && Date.parse(s.opensAt) > clock.now()) {
    return vm({ kind: 'SCHEDULED', headline: t.scheduled(formatOpensAt(s.opensAt, t.lang)) });
  }
  if (s.state === 'OFF') return vm({ kind: 'OFF', headline: t.off, redirect: true });

  // the customer's own outcome wins over the queue state
  if (ticket?.status === 'REVOKED') return vm({ kind: 'REVOKED', headline: t.revoked });
  if (ticket?.status === 'ADMITTED') return vm({ kind: 'ADMITTED', headline: t.admitted, redirect: true });
  // USED_UP: the turn is finished (paid — order.paid ends the admission —, given back, or ran out): neutral
  // wording; both offer the rejoin button (kind EXPIRED)
  if (ticket?.status === 'USED_UP') {
    return vm({ kind: 'EXPIRED', headline: t.usedUp, detail: t.usedUpDetail, canJoin: s.state !== 'DRAINING' });
  }
  if (ticket?.status === 'EXPIRED') {
    return vm({ kind: 'EXPIRED', headline: t.expired, detail: t.expiredDetail, canJoin: s.state !== 'DRAINING' });
  }
  const mine = ticket && (ticket.status === 'PRE' || ticket.status === 'WAITING') ? ticket : null;

  const stale = clock.now() - Date.parse(s.updatedAt) > STALE_AFTER_MS;
  if (opts.pollFailed || s.state === 'RECOVERING' || stale) return { ...base, canLeave: !!mine };

  if (s.state === 'PREQUEUE') {
    const left = s.opensAt ? Date.parse(s.opensAt) - clock.now() : 0;
    return vm({
      kind: 'PREQUEUE', headline: t.countdown(formatCountdown(left)), detail: mine ? t.inPrequeue : null,
      note: t.prequeueNote, canJoin: !mine, canLeave: !!mine,
    });
  }
  if (s.state === 'OPENING' || (mine && mine.seq === null)) {
    return vm({ kind: 'OPENING', headline: t.opening, detail: t.dontReload, canLeave: !!mine });
  }

  // ACTIVE, PAUSED, DRAINING
  if (!mine) {
    if (s.state === 'DRAINING') return vm({ kind: 'DRAINING', headline: t.draining });
    return vm({ kind: 'JOIN', headline: t.joinPrompt, canJoin: true });
  }
  const seq = mine.seq as number;
  if (seq <= s.serving) return vm({ kind: 'CALLED', headline: t.called, detail: t.calledDetail, progress: 1 });
  const position = seq - s.serving;
  const waitingFields = {
    position, progress: Math.min(1, Math.max(0, s.serving / seq)), canLeave: true,
    eta: etaText(position, s.advancePerSec, t),
  };
  if (s.state === 'PAUSED' || s.hardPause) {
    // a hard pause without PAUSED is the queue's own (a technical fault, GO-API-136): it resumes by itself.
    // The organiser's pause (soft or hard) always moves the state to PAUSED.
    const detail = s.state === 'PAUSED' ? t.pausedDetail : t.pausedTechDetail;
    return vm({ kind: 'PAUSED', headline: t.paused, detail, ...waitingFields, eta: null });
  }
  return vm({ kind: 'WAITING', headline: t.position(position.toLocaleString(t.lang === 'en' ? 'en-US' : 'vi-VN')), detail: t.dontReload, ...waitingFields });
}
