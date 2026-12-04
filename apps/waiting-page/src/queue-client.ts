// Queue API client (spec 06 §7.1–7.5) plus the leader-only status poll and the gen watcher.
import { TabLeader, type TabMsg } from './tabs.js';
import { MAIN_QID, channelName, queuePath, statusPath, statusQid, ticketKey } from './queue-select.js';
import type { JoinResp, MeResp, RedeemResp, StatusJson, TicketView } from './types.js';

/** localStorage key of the main queue's TicketView, shared by every tab (ruling 5); an event queue's is `dt_wr_ticket:<qid>`. */
export const TICKET_KEY = ticketKey(MAIN_QID);
export const POLL_MS = 3_000;
const JITTER = 0.1;
/** A new tab waits this long for the leader's answer to its hello before fetching once itself. */
const HELLO_WAIT_MS = 400;
/** Consecutive failures stretch the poll (§9.2 "thử lại với backoff") up to this. */
const MAX_BACKOFF_MS = 10_000;
/** A follower whose leader asks another status URL (an event page under a main tab) checks its own this often. */
export const SOURCE_CHECK_MS = 10_000;
/** refreshStatus() fetches at most once per this gap; calls inside it are coalesced into one at its end. */
export const REFRESH_GAP_MS = 1_000;

/** The longest wait a Retry-After header can impose (s): a huge value must never lock a button or stall a poll. */
export const RETRY_AFTER_MAX_S = 300;

/**
 * The Retry-After header as whole seconds to wait: delta-seconds ("12") or an HTTP-date ("Wed, 03 Dec 2026
 * 15:00:00 GMT", counted from `nowMs`). Missing, unreadable, negative, zero or past → null (no wait named);
 * anything longer than RETRY_AFTER_MAX_S is cut to it.
 */
export function parseRetryAfter(raw: string | null | undefined, nowMs: number = Date.now()): number | null {
  const v = raw?.trim();
  if (!v) return null;
  let s: number;
  if (/^\d+(\.\d+)?$/.test(v)) s = Number(v);
  else if (/[a-z]/i.test(v)) s = (Date.parse(v) - nowMs) / 1000; // an HTTP-date always has a day / month name
  else return null; // "-5", "1e9", "soon!"…
  if (!Number.isFinite(s) || s <= 0) return null;
  return Math.min(RETRY_AFTER_MAX_S, Math.ceil(s));
}

export class WrApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    readonly details: Record<string, unknown> = {},
    /** The Retry-After header (seconds), when the answer had one. */
    readonly retryAfterS: number | null = null,
  ) {
    super(code);
    this.name = 'WrApiError';
  }
}

/** Reads `seq` (and `cid`) from a ticket's payload (base64url JSON before the dot); null if unreadable. */
export function ticketPayload(ticket: string): { seq: number | null; cid?: string } | null {
  try {
    const b64 = ticket.split('.')[0]!.replace(/-/g, '+').replace(/_/g, '/');
    const p = JSON.parse(atob(b64 + '='.repeat((4 - (b64.length % 4)) % 4))) as { seq?: unknown; cid?: unknown };
    return { seq: typeof p.seq === 'number' ? p.seq : null, cid: typeof p.cid === 'string' ? p.cid : undefined };
  } catch {
    return null;
  }
}

export interface QueueClientOpts {
  /** '' for same-origin relative URLs (ruling 3). */
  base: string;
  accessToken: () => Promise<string>;
  storage: Storage;
  /** Opens the BroadcastChannel of a queue (`channelName(qid)`); the client closes the ones it opened. */
  openChannel?: (name: string) => BroadcastChannel;
  /** One fixed channel, whatever the queue (tests); used only without `openChannel`. */
  channel?: BroadcastChannel;
  /** The event of the page URL (a validated lower-case uuid): status is asked by event; null/absent = main. */
  event?: string | null;
  /** The page now waits in `qid` (first status, or the status qid changed), on this channel. */
  onQueue?: (qid: string, channel: BroadcastChannel) => void;
  fetch?: typeof fetch;
  random?: () => number;
  /** The signed-in account (access token `sub`); the stored ticket is keyed by it. */
  subject?: () => string | null;
  /** This browser's device id, sent as X-Device-Hash (the edge limits join / redeem per device). */
  deviceHash?: () => string;
  /** `serverTime` (ms) of an origin response, with when the request started and the answer arrived. */
  onServerTime?: (serverTimeMs: number, sentAtMs: number, receivedAtMs: number) => void;
}

export class QueueClient {
  private readonly f: typeof fetch;
  private readonly random: () => number;
  /** The queue this page waits in: main without an event; unknown (null) until the first status with one. */
  private qid: string | null;
  private ch: BroadcastChannel | null = null;
  /** Fallback when storage throws (private mode, blocked site data); only ever for the current queue. */
  private mem: { q: string; v: TicketView | null } | null = null;
  private tabs: TabLeader | null = null;
  private refresh: (() => void) | null = null;
  private refreshAt = Number.NEGATIVE_INFINITY;
  private refreshTimer: ReturnType<typeof setTimeout> | null = null;
  /** Asked before pollStatus started: fetch as soon as it does. */
  private refreshWanted = false;

  constructor(private readonly o: QueueClientOpts) {
    this.f = o.fetch ?? ((...a: Parameters<typeof fetch>) => fetch(...a));
    this.random = o.random ?? Math.random;
    this.qid = o.event ? null : MAIN_QID;
  }

  /** The queue the page waits in (null before the first status of an event page). */
  queue(): string | null {
    return this.qid;
  }

  /** The current queue's channel (null before pollStatus picked one). */
  channel(): BroadcastChannel | null {
    return this.ch;
  }

  /** localStorage key of the current queue's ticket (null before the queue is known). */
  ticketKey(): string | null {
    return this.qid === null ? null : ticketKey(this.qid);
  }

  // ---------- ticket (localStorage, every access guarded) ----------

  /** The stored ticket of the current queue, only if it belongs to the signed-in account (keyed by `sub`). */
  ticket(): TicketView | null {
    return this.qid === null ? null : this.ticketOf(this.qid);
  }

  /** Stores the current queue's ticket for the signed-in account. The admission JWT never goes to shared storage. */
  setTicket(v: Omit<TicketView, 'sub'> | null): void {
    if (this.qid !== null) this.setTicketOf(this.qid, v);
  }

  private ticketOf(q: string): TicketView | null {
    const sub = this.o.subject?.() ?? null;
    const memV = this.mem?.q === q ? this.mem.v : null;
    let v: TicketView | null;
    try {
      const raw = this.o.storage.getItem(ticketKey(q));
      v = raw === null ? memV : (JSON.parse(raw) as TicketView);
    } catch {
      v = memV;
    }
    if (!v || typeof v.ticket !== 'string') return null;
    return v.sub === sub ? v : null;
  }

  /** A call answered after the queue switched still writes its own queue's key, never the new queue's memory. */
  private setTicketOf(q: string, v: Omit<TicketView, 'sub'> | null): void {
    const t: TicketView | null = v ? { sub: this.o.subject?.() ?? null, ticket: v.ticket, seq: v.seq, status: v.status } : null;
    if (q === this.qid) this.mem = { q, v: t };
    try {
      if (t) this.o.storage.setItem(ticketKey(q), JSON.stringify(t));
      else this.o.storage.removeItem(ticketKey(q));
    } catch {
      // kept in memory only
    }
  }

  private keep(q: string, r: JoinResp): JoinResp {
    this.setTicketOf(q, { ticket: r.ticket, seq: r.seq, status: r.status });
    return r;
  }

  private current(): string {
    if (this.qid === null) throw new Error('WR_QUEUE_UNKNOWN'); // before the first status (not a WrApiError: transient)
    return this.qid;
  }

  // ---------- API ----------

  private async call<T>(method: string, path: string, body?: unknown, extra: Record<string, string> = {}): Promise<T> {
    const headers: Record<string, string> = { authorization: `Bearer ${await this.o.accessToken()}`, ...extra };
    if (this.o.deviceHash) headers['x-device-hash'] = this.o.deviceHash();
    if (body !== undefined) headers['content-type'] = 'application/json';
    const sentAt = Date.now();
    const res = await this.f(`${this.o.base}${path}`, {
      method, headers, credentials: 'same-origin', body: body === undefined ? undefined : JSON.stringify(body),
    });
    if (res.status === 204) return undefined as T;
    let data: unknown = null;
    try {
      data = await res.json();
    } catch {
      data = null;
    }
    const st = (data as { serverTime?: unknown } | null)?.serverTime;
    if (typeof st === 'number') this.o.onServerTime?.(st, sentAt, Date.now());
    if (!res.ok) {
      const e = (data as { error?: { code?: string; details?: Record<string, unknown> } } | null)?.error;
      throw new WrApiError(res.status, e?.code ?? `HTTP_${res.status}`, e?.details ?? {}, parseRetryAfter(res.headers?.get?.('retry-after')));
    }
    return data as T;
  }

  /** §7.2 with a fresh Turnstile token (bot-check.ts: the widget's, or the dev token without a site key). */
  async join(turnstileToken: string): Promise<JoinResp> {
    const q = this.current();
    const existing = this.ticketOf(q)?.ticket;
    const body: Record<string, string> = { turnstileToken };
    if (existing) body.existingTicket = existing;
    return this.keep(q, await this.call<JoinResp>('POST', queuePath('/wr/v1/join', q), body));
  }

  async me(): Promise<MeResp> {
    const q = this.current();
    const t = this.ticketOf(q)?.ticket;
    try {
      return this.keep(q, await this.call<MeResp>('GET', queuePath('/wr/v1/me', q), undefined, t ? { 'x-queue-ticket': t } : {}));
    } catch (e) {
      // 404/410 NO_ENTRY: the account is not in this session's queue; any other expiry: the number is spent.
      // Written on the queue the call was for (q), never on the one the page may have moved to meanwhile.
      if (e instanceof WrApiError && e.code === 'WR_TICKET_EXPIRED') {
        this.setTicketOf(q, e.details.reason === 'NO_ENTRY' ? null : { ticket: '', seq: null, status: 'EXPIRED' });
      }
      if (e instanceof WrApiError && e.code === 'WR_REVOKED') this.setTicketOf(q, this.markStatus(q, 'REVOKED'));
      throw e;
    }
  }

  /**
   * §7.3. WR_TICKET_STALE: take `details.ticket` and retry (twice at most). Other errors go to the caller.
   * `turnstileToken`: sent when given (strict session, flagged buyer, or the dev token; bot-check.ts).
   */
  async redeem(turnstileToken?: string): Promise<RedeemResp> {
    const q = this.current();
    for (let attempt = 0; ; attempt++) {
      const cur = this.ticketOf(q);
      try {
        const body: Record<string, string> = { ticket: cur?.ticket ?? '' };
        if (turnstileToken !== undefined) body.turnstileToken = turnstileToken;
        const r = await this.call<RedeemResp>('POST', queuePath('/wr/v1/redeem', q), body);
        this.setTicketOf(q, { ticket: cur?.ticket ?? '', seq: cur?.seq ?? null, status: 'ADMITTED' });
        return r;
      } catch (e) {
        if (e instanceof WrApiError && e.code === 'WR_TICKET_STALE' && typeof e.details.ticket === 'string' && attempt < 2) {
          const ticket = e.details.ticket;
          this.setTicketOf(q, { ticket, seq: ticketPayload(ticket)?.seq ?? null, status: cur?.status === 'PRE' ? 'WAITING' : cur?.status ?? 'WAITING' });
          continue;
        }
        if (e instanceof WrApiError && e.code === 'WR_TICKET_EXPIRED') this.setTicketOf(q, this.markStatus(q, 'EXPIRED'));
        if (e instanceof WrApiError && e.code === 'WR_REVOKED') this.setTicketOf(q, this.markStatus(q, 'REVOKED'));
        throw e;
      }
    }
  }

  async leave(): Promise<void> {
    const q = this.current();
    await this.call<void>('DELETE', queuePath('/wr/v1/me', q));
    this.setTicketOf(q, null);
  }

  private markStatus(q: string, status: TicketView['status']): TicketView {
    const cur = this.ticketOf(q);
    return { ticket: cur?.ticket ?? '', seq: cur?.seq ?? null, status };
  }

  // ---------- status poll (leader only) ----------

  isLeader(): boolean {
    return this.tabs?.isLeader() ?? false;
  }

  /** Ask the status now (a call said WR_OFF: the OFF view sends the buyer back without waiting for the poll). */
  refreshStatus(): void {
    if (!this.refresh) {
      this.refreshWanted = true;
      return;
    }
    if (this.refreshTimer) return; // one is already scheduled at the end of the gap
    const wait = this.refreshAt + REFRESH_GAP_MS - Date.now();
    const run = () => {
      this.refreshTimer = null;
      this.refreshAt = Date.now();
      this.refresh?.();
    };
    // a me() → WR_OFF → status (still live) → me() … chain cannot run faster than once a second
    if (wait <= 0) run();
    else this.refreshTimer = setTimeout(run, wait);
  }

  private openChannel(name: string): BroadcastChannel {
    if (this.o.openChannel) return this.o.openChannel(name);
    if (!this.o.channel) throw new Error('QueueClient: no channel');
    return this.o.channel;
  }

  /**
   * GET /wr/v1/status (`?event=` on an event page) every 3 s ±10 %, from the leader tab of the queue only;
   * followers get each result over the queue's channel. A new tab asks the leader for its latest status
   * (hello) and fetches once itself only if nobody answers; an event page fetches first, to learn its queue.
   * When the status names another queue the page moves there: the old queue's in-memory ticket is dropped
   * (its stored one stays), the old channel is closed and the leader is elected anew on the new one.
   * Returns a stop function.
   */
  pollStatus(onStatus: (s: StatusJson, receivedAtMs: number) => void, onError?: () => void): () => void {
    const src = this.o.event ?? '';
    const url = `${this.o.base}${statusPath(this.o.event ?? null)}`;
    let stopped = false;
    let last: { s: StatusJson; at: number; src: string } | null = null;
    let heard = false;
    let timer: ReturnType<typeof setTimeout> | null = null;
    let helloTimer: ReturnType<typeof setTimeout> | null = null;
    let bootTimer: ReturnType<typeof setTimeout> | null = null;
    let failures = 0;
    /** When this tab last saw a status of its own source (its own URL): a follower of another source checks. */
    let lastOwnAt = Number.NEGATIVE_INFINITY;
    let ownCheck = false;
    let tabs: TabLeader | null = null;
    /** Several fetches can be in flight (hello timeout, own check, takeover, refresh): only the newest answer counts. */
    let fetchSeq = 0;
    let appliedSeq = 0;

    const nextDelay = () =>
      Math.min(MAX_BACKOFF_MS, POLL_MS * 2 ** Math.max(0, failures - 1)) * (1 - JITTER + 2 * JITTER * this.random());

    const deliver = (s: StatusJson, at: number, from: string) => {
      heard = true;
      last = { s, at, src: from };
      onStatus(s, at);
    };

    const fetchOnce = async () => {
      const mySeq = ++fetchSeq;
      let s: StatusJson | null = null;
      try {
        const res = await this.f(url, { cache: 'no-store', credentials: 'omit' });
        if (res.ok) s = (await res.json()) as StatusJson;
      } catch {
        s = null;
      }
      if (stopped || mySeq < appliedSeq) return; // a newer answer was applied already: this one is stale
      appliedSeq = mySeq;
      const at = Date.now();
      const q = s && typeof s.state === 'string' && typeof s.updatedAt === 'string' ? statusQid(s) : null;
      if (s && q !== null) {
        failures = 0;
        lastOwnAt = at;
        if (q !== this.qid || !tabs) enter(q);
        deliver(s, at, src);
        tabs!.post({ t: 'status', id: tabs!.id, s, at, src });
      } else if (!tabs || tabs.isLeader() || !heard) {
        // the leader's poll, an event page's first ask, or nobody answered our hello: tell (and, leading, every tab)
        failures++;
        heard = true;
        onError?.();
        if (tabs?.isLeader()) tabs.post({ t: 'status-error', id: tabs.id, at });
      }
      // else: a follower's own check / refresh failed while the leader keeps everyone informed: say nothing
    };

    const loop = async () => {
      timer = null;
      const t = tabs;
      if (stopped || !t?.isLeader()) return;
      await fetchOnce();
      if (stopped || tabs !== t || !t.isLeader()) return;
      timer = setTimeout(loop, nextDelay());
    };

    const checkOwn = () => {
      if (ownCheck || stopped || tabs?.isLeader() || Date.now() - lastOwnAt < SOURCE_CHECK_MS) return;
      ownCheck = true;
      void fetchOnce().finally(() => { ownCheck = false; });
    };

    const onMessage = (m: TabMsg) => {
      const t = tabs!;
      if (m.t === 'status') {
        const s = m.s as StatusJson;
        const from = m.src ?? '';
        const q = statusQid(s);
        if (q === null) return;
        if (q !== this.qid) {
          // a tab asking the same thing found the queue moved: move too; another source's queue is not ours
          if (from === src) {
            lastOwnAt = m.at;
            enter(q);
            deliver(s, m.at, from);
          }
          return;
        }
        deliver(s, m.at, from);
        if (from === src) lastOwnAt = m.at;
        else checkOwn(); // the leader asks another URL: it cannot see our event's queue go live
      } else if (m.t === 'status-error') {
        heard = true;
        onError?.();
      } else if (m.t === 'hello' && t.isLeader()) {
        t.post({ t: 'hb', id: t.id });
        if (last) t.post({ t: 'status', id: t.id, s: last.s, at: last.at, src: last.src });
      }
    };

    /** Wait in queue `q`: leave the old channel (its ticket stays stored), elect a leader on the new one. */
    const enter = (q: string) => {
      if (timer) clearTimeout(timer);
      if (helloTimer) clearTimeout(helloTimer);
      timer = null;
      helloTimer = null;
      const oldCh = this.ch;
      if (tabs) tabs.stop();
      if (oldCh && this.o.openChannel) {
        try {
          oldCh.close();
        } catch {
          // already closed
        }
      }
      this.qid = q;
      this.mem = null;
      last = null;
      heard = false;
      const ch = this.openChannel(channelName(q));
      this.ch = ch;
      const t: TabLeader = new TabLeader(ch, (leader) => {
        if (tabs !== t) return;
        if (leader && !timer && !stopped) void loop();
        if (!leader && timer) { clearTimeout(timer); timer = null; }
      }, { random: this.random, onMessage });
      tabs = t;
      this.tabs = t;
      t.start();
      t.post({ t: 'hello', id: t.id });
      helloTimer = setTimeout(() => { if (!heard && !stopped && tabs === t && !t.isLeader()) void fetchOnce(); }, HELLO_WAIT_MS);
      this.o.onQueue?.(q, ch);
    };

    /** An event page: ask its URL first (until it answers) to learn which queue to wait in. */
    const boot = async () => {
      bootTimer = null;
      if (stopped || tabs) return;
      await fetchOnce();
      if (stopped || tabs) return;
      bootTimer = setTimeout(boot, nextDelay());
    };

    if (this.qid === null) void boot();
    else enter(this.qid);
    this.refresh = () => { if (!stopped) void fetchOnce(); };
    if (this.refreshWanted) {
      this.refreshWanted = false;
      if (this.qid !== null) this.refreshStatus(); // an event page's boot is already fetching
    }

    return () => {
      stopped = true;
      this.refresh = null;
      if (this.refreshTimer) clearTimeout(this.refreshTimer);
      this.refreshTimer = null;
      if (helloTimer) clearTimeout(helloTimer);
      if (bootTimer) clearTimeout(bootTimer);
      if (timer) clearTimeout(timer);
      tabs?.stop();
    };
  }
}


/**
 * §7.1: when `gen` changes, call me() once after a random 0–maxDelay delay (20 s; `?fastgen=1` caps it
 * at 1 s for e2e). Further changes while a call is pending do not schedule another.
 */
export class GenWatcher {
  private seen: number | null = null;
  private pending: ReturnType<typeof setTimeout> | null = null;

  constructor(
    private readonly me: () => Promise<unknown>,
    private readonly o: { maxDelayMs: number; random?: () => number },
  ) {}

  observe(gen: number | null): void {
    if (gen === null) return;
    const prev = this.seen;
    this.seen = gen;
    if (prev === null || prev === gen || this.pending) return;
    const delay = Math.floor((this.o.random ?? Math.random)() * this.o.maxDelayMs);
    this.pending = setTimeout(() => {
      this.pending = null;
      this.me().catch(() => {});
    }, delay);
  }

  stop(): void {
    if (this.pending) clearTimeout(this.pending);
    this.pending = null;
  }
  /** The page moved to another queue: its gen is another series. */
  reset(): void {
    this.stop();
    this.seen = null;
  }
}
