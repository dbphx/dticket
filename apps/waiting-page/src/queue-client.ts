// Queue API client (spec 06 §7.1–7.5) plus the leader-only status poll and the gen watcher.
import { TabLeader, type TabMsg } from './tabs.js';
import type { JoinResp, MeResp, RedeemResp, StatusJson, TicketView } from './types.js';

/** localStorage key holding the TicketView shared by every tab (ruling 5). */
export const TICKET_KEY = 'dt_wr_ticket';
export const POLL_MS = 3_000;
const JITTER = 0.1;
/** A new tab waits this long for the leader's answer to its hello before fetching once itself. */
const HELLO_WAIT_MS = 400;
/** Consecutive failures stretch the poll (§9.2 "thử lại với backoff") up to this. */
const MAX_BACKOFF_MS = 10_000;
// TODO(spec 06 §8.1): render the real Turnstile widget and send its token; the dev adapter accepts 'pass'.
export const MOCK_TURNSTILE_TOKEN = 'pass';

export class WrApiError extends Error {
  constructor(readonly status: number, readonly code: string, readonly details: Record<string, unknown> = {}) {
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
  channel: BroadcastChannel;
  fetch?: typeof fetch;
  random?: () => number;
  /** The signed-in account (access token `sub`); the stored ticket is keyed by it. */
  subject?: () => string | null;
  /** `serverTime` (ms) of an origin response, with when the request started and the answer arrived. */
  onServerTime?: (serverTimeMs: number, sentAtMs: number, receivedAtMs: number) => void;
}

export class QueueClient {
  private readonly f: typeof fetch;
  private readonly random: () => number;
  /** Fallback when storage throws (private mode, blocked site data). */
  private mem: TicketView | null = null;
  private tabs: TabLeader | null = null;

  constructor(private readonly o: QueueClientOpts) {
    this.f = o.fetch ?? ((...a: Parameters<typeof fetch>) => fetch(...a));
    this.random = o.random ?? Math.random;
  }

  // ---------- ticket (localStorage, every access guarded) ----------

  /** The stored ticket, only if it belongs to the signed-in account (review minor: keyed by `sub`). */
  ticket(): TicketView | null {
    const sub = this.o.subject?.() ?? null;
    let v: TicketView | null;
    try {
      const raw = this.o.storage.getItem(TICKET_KEY);
      v = raw === null ? this.mem : (JSON.parse(raw) as TicketView);
    } catch {
      v = this.mem;
    }
    if (!v || typeof v.ticket !== 'string') return null;
    return v.sub === sub ? v : null;
  }

  /** Stores the ticket for the signed-in account. The admission JWT never goes to shared storage. */
  setTicket(v: Omit<TicketView, 'sub'> | null): void {
    const t: TicketView | null = v ? { sub: this.o.subject?.() ?? null, ticket: v.ticket, seq: v.seq, status: v.status } : null;
    this.mem = t;
    try {
      if (t) this.o.storage.setItem(TICKET_KEY, JSON.stringify(t));
      else this.o.storage.removeItem(TICKET_KEY);
    } catch {
      // kept in memory only
    }
  }

  private keep(r: JoinResp): JoinResp {
    this.setTicket({ ticket: r.ticket, seq: r.seq, status: r.status });
    return r;
  }

  // ---------- API ----------

  private async call<T>(method: string, path: string, body?: unknown, extra: Record<string, string> = {}): Promise<T> {
    const headers: Record<string, string> = { authorization: `Bearer ${await this.o.accessToken()}`, ...extra };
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
      throw new WrApiError(res.status, e?.code ?? `HTTP_${res.status}`, e?.details ?? {});
    }
    return data as T;
  }

  async join(turnstileToken: string = MOCK_TURNSTILE_TOKEN): Promise<JoinResp> {
    const existing = this.ticket()?.ticket;
    const body: Record<string, string> = { turnstileToken };
    if (existing) body.existingTicket = existing;
    return this.keep(await this.call<JoinResp>('POST', '/wr/v1/join', body));
  }

  async me(): Promise<MeResp> {
    const t = this.ticket()?.ticket;
    try {
      return this.keep(await this.call<MeResp>('GET', '/wr/v1/me', undefined, t ? { 'x-queue-ticket': t } : {}));
    } catch (e) {
      // 404/410 NO_ENTRY: the account is not in this session's queue
      if (e instanceof WrApiError && e.code === 'WR_TICKET_EXPIRED' && e.details.reason === 'NO_ENTRY') this.setTicket(null);
      if (e instanceof WrApiError && e.code === 'WR_REVOKED') this.setTicket(this.markStatus('REVOKED'));
      throw e;
    }
  }

  /** §7.3. WR_TICKET_STALE: take `details.ticket` and retry (twice at most). Other errors go to the caller. */
  async redeem(): Promise<RedeemResp> {
    for (let attempt = 0; ; attempt++) {
      const cur = this.ticket();
      try {
        const r = await this.call<RedeemResp>('POST', '/wr/v1/redeem', { ticket: cur?.ticket ?? '', turnstileToken: MOCK_TURNSTILE_TOKEN });
        this.setTicket({ ticket: cur?.ticket ?? '', seq: cur?.seq ?? null, status: 'ADMITTED' });
        return r;
      } catch (e) {
        if (e instanceof WrApiError && e.code === 'WR_TICKET_STALE' && typeof e.details.ticket === 'string' && attempt < 2) {
          const ticket = e.details.ticket;
          this.setTicket({ ticket, seq: ticketPayload(ticket)?.seq ?? null, status: cur?.status === 'PRE' ? 'WAITING' : cur?.status ?? 'WAITING' });
          continue;
        }
        if (e instanceof WrApiError && e.code === 'WR_TICKET_EXPIRED') this.setTicket(this.markStatus('EXPIRED'));
        if (e instanceof WrApiError && e.code === 'WR_REVOKED') this.setTicket(this.markStatus('REVOKED'));
        throw e;
      }
    }
  }

  async leave(): Promise<void> {
    await this.call<void>('DELETE', '/wr/v1/me');
    this.setTicket(null);
  }

  private markStatus(status: TicketView['status']): TicketView {
    const cur = this.ticket();
    return { ticket: cur?.ticket ?? '', seq: cur?.seq ?? null, status };
  }

  // ---------- status poll (leader only) ----------

  isLeader(): boolean {
    return this.tabs?.isLeader() ?? false;
  }

  /**
   * GET /wr/v1/status every 3 s ±10 %, from the leader tab only; followers get each result over the
   * channel. A new tab asks the leader for its latest status (hello) and fetches once itself only if
   * nobody answers. Returns a stop function.
   */
  pollStatus(onStatus: (s: StatusJson, receivedAtMs: number) => void, onError?: () => void): () => void {
    let stopped = false;
    let last: { s: StatusJson; at: number } | null = null;
    let heard = false;
    let timer: ReturnType<typeof setTimeout> | null = null;
    let failures = 0;

    const deliver = (s: StatusJson, at: number) => {
      heard = true;
      last = { s, at };
      onStatus(s, at);
    };

    const fetchOnce = async () => {
      let s: StatusJson | null = null;
      try {
        const res = await this.f(`${this.o.base}/wr/v1/status`, { cache: 'no-store', credentials: 'omit' });
        if (res.ok) s = (await res.json()) as StatusJson;
      } catch {
        s = null;
      }
      if (stopped) return;
      const at = Date.now();
      if (s && typeof s.state === 'string' && typeof s.updatedAt === 'string') {
        failures = 0;
        deliver(s, at);
        tabs.post({ t: 'status', id: tabs.id, s, at });
      } else {
        failures++;
        heard = true;
        onError?.();
        tabs.post({ t: 'status-error', id: tabs.id, at });
      }
    };

    const loop = async () => {
      timer = null;
      if (stopped || !tabs.isLeader()) return;
      await fetchOnce();
      if (stopped || !tabs.isLeader()) return;
      const base = Math.min(MAX_BACKOFF_MS, POLL_MS * 2 ** Math.max(0, failures - 1));
      timer = setTimeout(loop, base * (1 - JITTER + 2 * JITTER * this.random()));
    };

    const onMessage = (m: TabMsg) => {
      if (m.t === 'status') deliver(m.s as StatusJson, m.at);
      else if (m.t === 'status-error') { heard = true; onError?.(); }
      else if (m.t === 'hello' && tabs.isLeader()) {
        tabs.post({ t: 'hb', id: tabs.id });
        if (last) tabs.post({ t: 'status', id: tabs.id, s: last.s, at: last.at });
      }
    };

    const tabs = new TabLeader(this.o.channel, (leader) => {
      if (leader && !timer && !stopped) void loop();
      if (!leader && timer) { clearTimeout(timer); timer = null; }
    }, { random: this.random, onMessage });
    this.tabs = tabs;
    tabs.start();
    tabs.post({ t: 'hello', id: tabs.id });
    const helloTimer = setTimeout(() => { if (!heard && !stopped && !tabs.isLeader()) void fetchOnce(); }, HELLO_WAIT_MS);

    return () => {
      stopped = true;
      clearTimeout(helloTimer);
      if (timer) clearTimeout(timer);
      tabs.stop();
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
}
