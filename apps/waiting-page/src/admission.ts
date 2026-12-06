// Leader-only redeem (review fix 3). Exactly one tab of an account redeems and navigates to checkout; it
// broadcasts the admission so the other tabs show "opened in another tab" (with a button to open it there
// instead) rather than redeeming and creating a second order. If the leader dies while CALLED, the next
// leader redeems (redeem is idempotent server-side). One coordinator per queue, on that queue's channel
// ('dt-wr' / 'dt-wr:<qid>'): tabs waiting for different events never see each other's admissions.
import { RETRY_AFTER_MAX_S, WrApiError } from './queue-client.js';
import type { ChannelLike } from './tabs.js';
import type { RedeemResp } from './types.js';

export const MIN_RETRY_AFTER_MS = 250;
export const BACKOFF_BASE_MS = 3_000;
export const BACKOFF_CAP_MS = 15_000;
const NOT_YET_COOLDOWN_MS = 3_000;
/**
 * A refused verification at redeem (BOT_CHECK_*, not a 5xx) waits this long before the next automatic try,
 * doubling to BOT_CHECK_COOLDOWN_MAX_MS (GO-API-132 review I5): no token / siteverify call / script load every
 * render. retryNow() (the page's "Thử lại") tries at once.
 */
export const BOT_CHECK_COOLDOWN_MS = 5_000;
export const BOT_CHECK_COOLDOWN_MAX_MS = 30_000;

/** A refusal of the verification itself (BOT_CHECK_FAILED / _UNAVAILABLE / _PENDING), not a 5xx. */
export function isBotCheckRefusal(e: unknown): boolean {
  return e instanceof WrApiError && e.status < 500 && e.code.startsWith('BOT_CHECK_');
}

/** Exponential back-off with ±20 % jitter: 3 s, 6 s, 12 s, then 15 s. */
export function backoffMs(attempt: number, random: () => number = Math.random): number {
  const raw = BACKOFF_BASE_MS * 2 ** Math.max(0, attempt) * (0.8 + 0.4 * random());
  return Math.round(Math.min(BACKOFF_CAP_MS, raw));
}

/** 5xx, WR_RECOVERING / WR_PAUSED, or no HTTP answer at all. */
export function isTransient(e: unknown): boolean {
  return !(e instanceof WrApiError) || e.status >= 500 || e.code === 'WR_RECOVERING' || e.code === 'WR_PAUSED';
}

export interface AdmissionInfo { admission: string; expiresAt: string | null }
interface AdmissionMsg { t: 'admission'; admission: string; expiresAt: string | null }

const isAdmissionMsg = (d: unknown): d is AdmissionMsg =>
  !!d && typeof d === 'object' && (d as { t?: unknown }).t === 'admission' && typeof (d as { admission?: unknown }).admission === 'string';

export interface AdmissionDeps {
  redeem(): Promise<RedeemResp>;
  isLeader(): boolean;
  channel: ChannelLike;
  /** Leader: the admission is ours; store it and go to checkout. */
  onAdmitted(r: RedeemResp): void;
  /** Follower: another tab of this account took the admission. */
  onOtherTab(a: AdmissionInfo): void;
  onAuth(): void;
  /** The server says not yet: re-sync the entry. */
  onNotYet(): void;
  onError(e: unknown): void;
  /**
   * Called but held: the checkout already has maxActive buyers (WR_BUSY CHECKOUT_FULL), or its free places are
   * kept for lower called numbers still coming (QUEUE_AHEAD, GO-API-142), with the cap; null once that is over
   * (admitted, or another answer).
   */
  onFull?(full: CheckoutFull | null): void;
  random?: () => number;
}

/** Why a called buyer is held for a place in the checkout, and the cap the session runs (if given). */
export interface CheckoutFull {
  maxActive: number | null;
  /** QUEUE_AHEAD: a place is free but kept for someone with a lower number who is coming (FIFO, GO-API-142). */
  ahead: boolean;
}

/** WR_BUSY because of the checkout's places (not the per-second valve): CHECKOUT_FULL or QUEUE_AHEAD. */
export function checkoutFull(e: unknown): CheckoutFull | null {
  if (!(e instanceof WrApiError) || e.code !== 'WR_BUSY') return null;
  const r = e.details.reason;
  if (r !== 'CHECKOUT_FULL' && r !== 'QUEUE_AHEAD') return null;
  return { maxActive: typeof e.details.maxActive === 'number' ? e.details.maxActive : null, ahead: r === 'QUEUE_AHEAD' };
}

export class AdmissionCoordinator {
  private running = false;
  private notBefore = 0;
  private other: AdmissionInfo | null = null;
  private done = false;
  /** Stopped (pagehide, or the page moved to another queue): nothing more is redeemed or handed off. */
  private stopped = false;
  /** Consecutive verification refusals (the cooldown doubles); 0 = not held. */
  private botRefusals = 0;
  private readonly onMsg = (e: MessageEvent) => {
    if (!isAdmissionMsg(e.data) || this.done) return;
    this.other = { admission: e.data.admission, expiresAt: e.data.expiresAt ?? null };
    this.d.onOtherTab(this.other);
  };

  constructor(private readonly d: AdmissionDeps) {}

  start(): void {
    this.d.channel.addEventListener('message', this.onMsg);
  }

  stop(): void {
    this.stopped = true;
    this.d.channel.removeEventListener('message', this.onMsg);
  }

  /** The admission another tab took, if any. */
  otherTab(): AdmissionInfo | null {
    return this.other;
  }

  /** A verification refusal holds the automatic retries (cooldown): the page offers "Thử lại". */
  botCheckHeld(): boolean {
    return this.botRefusals > 0 && !this.done;
  }

  /** "Thử lại": try the redeem now, whatever is left of the cooldown. */
  retryNow(): void {
    this.notBefore = 0;
    this.want();
  }

  /** Called on every render while the view is CALLED/ADMITTED. Redeems only as the leader. */
  want(): void {
    if (this.stopped || this.running || this.done || this.other || !this.d.isLeader() || Date.now() < this.notBefore) return;
    this.running = true;
    void this.loop().finally(() => { this.running = false; });
  }

  private async loop(): Promise<void> {
    for (let attempt = 0; ; ) {
      if (this.stopped || !this.d.isLeader() || this.other) return;
      try {
        const r = await this.d.redeem();
        if (this.stopped) return; // an admission of the queue we left: not ours to use
        this.botRefusals = 0;
        this.d.onFull?.(null);
        this.done = true;
        try {
          this.d.channel.postMessage({ t: 'admission', admission: r.admission, expiresAt: r.expiresAt } satisfies AdmissionMsg);
        } catch {
          // no channel: the other tabs simply keep waiting
        }
        this.d.onAdmitted(r);
        return;
      } catch (e) {
        if (this.stopped) return;
        if (e instanceof WrApiError && e.status === 401) return this.d.onAuth();
        if (e instanceof WrApiError && e.status === 429) {
          this.d.onFull?.(checkoutFull(e));
          const ms = typeof e.details.retryAfterMs === 'number' ? e.details.retryAfterMs : e.retryAfterS ? e.retryAfterS * 1000 : 1_000;
          await sleep(Math.min(RETRY_AFTER_MAX_S * 1000, Math.max(MIN_RETRY_AFTER_MS, ms)));
          continue;
        }
        if (e instanceof WrApiError && (e.code === 'WR_NOT_YET' || e.code === 'WR_TICKET_INVALID')) {
          this.notBefore = Date.now() + NOT_YET_COOLDOWN_MS;
          return this.d.onNotYet();
        }
        if (isBotCheckRefusal(e)) {
          this.notBefore = Date.now() + Math.min(BOT_CHECK_COOLDOWN_MAX_MS, BOT_CHECK_COOLDOWN_MS * 2 ** this.botRefusals);
          this.botRefusals++;
          return this.d.onError(e);
        }
        if (isTransient(e)) {
          // a 503 that names its wait (Retry-After: the brake, an overloaded backend) is not asked sooner
          const ra = e instanceof WrApiError && e.retryAfterS ? e.retryAfterS * 1000 : 0;
          await sleep(Math.max(ra, backoffMs(attempt++, this.d.random)));
          continue;
        }
        return this.d.onError(e);
      }
    }
  }
}

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
