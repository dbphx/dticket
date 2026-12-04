import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { GenWatcher, QueueClient, WrApiError, TICKET_KEY } from '../src/queue-client.js';
import type { StatusJson } from '../src/types.js';

/** In-memory BroadcastChannel: delivers to every other channel of the same name, asynchronously. */
class Bus {
  readonly members = new Set<FakeChannel>();
}
class FakeChannel {
  private listeners = new Set<(e: MessageEvent) => void>();
  closed = false;
  constructor(private readonly bus: Bus) { bus.members.add(this); }
  postMessage(data: unknown): void {
    if (this.closed) return;
    for (const m of this.bus.members) {
      if (m !== this && !m.closed) setTimeout(() => m.deliver(data), 0);
    }
  }
  addEventListener(_t: 'message', fn: (e: MessageEvent) => void): void { this.listeners.add(fn); }
  removeEventListener(_t: 'message', fn: (e: MessageEvent) => void): void { this.listeners.delete(fn); }
  close(): void { this.closed = true; this.bus.members.delete(this); }
  private deliver(data: unknown): void {
    if (this.closed) return;
    for (const fn of this.listeners) fn({ data } as MessageEvent);
  }
}

class MemStorage implements Storage {
  private m = new Map<string, string>();
  get length() { return this.m.size; }
  clear() { this.m.clear(); }
  getItem(k: string) { return this.m.get(k) ?? null; }
  key(i: number) { return [...this.m.keys()][i] ?? null; }
  removeItem(k: string) { this.m.delete(k); }
  setItem(k: string, v: string) { this.m.set(k, String(v)); }
}

let gen = 1;
const statusBody = (): StatusJson => ({
  qid: 'main', ep: 1, gen, state: 'ACTIVE', hardPause: false, serving: 1, issued: 9, advancePerSec: 1,
  opensAt: null, redeemWindowSec: 600, message: { vi: null, en: null }, events: [],
  updatedAt: new Date(Date.now()).toISOString(),
});

const json = (status: number, body: unknown) =>
  new Response(body === undefined ? null : JSON.stringify(body), { status, headers: { 'content-type': 'application/json' } });

function statusFetch() {
  return vi.fn(async (url: string | URL | Request) => {
    expect(String(url)).toBe('/wr/v1/status');
    return json(200, statusBody());
  });
}

function makeTab(bus: Bus, fetchImpl: typeof fetch, storage: Storage = new MemStorage(), extra: Partial<ConstructorParameters<typeof QueueClient>[0]> = {}) {
  return new QueueClient({
    base: '', accessToken: async () => 'tok', storage, channel: new FakeChannel(bus) as unknown as BroadcastChannel,
    fetch: fetchImpl, subject: () => 'c1', ...extra,
  });
}

describe('QueueClient.pollStatus (leader election over BroadcastChannel)', () => {
  beforeEach(() => { vi.useFakeTimers(); gen = 1; });
  afterEach(() => { vi.useRealTimers(); });

  it('only the leader tab polls (BroadcastChannel)', async () => {
    const bus = new Bus();
    const fa = statusFetch();
    const fb = statusFetch();
    const a = makeTab(bus, fa as unknown as typeof fetch);
    const b = makeTab(bus, fb as unknown as typeof fetch);
    const seenA: StatusJson[] = [];
    const seenB: StatusJson[] = [];
    const stopA = a.pollStatus((s) => seenA.push(s));
    await vi.advanceTimersByTimeAsync(5_000); // A alone: it becomes the leader
    const stopB = b.pollStatus((s) => seenB.push(s));
    await vi.advanceTimersByTimeAsync(1_000);
    expect(seenB.length).toBeGreaterThan(0); // B renders at once from A's reply to its hello
    const aBefore = fa.mock.calls.length;
    await vi.advanceTimersByTimeAsync(30_000);
    // 30 s at 3 s ±10 %: 9–12 polls by A, none by B; B still sees every status
    const polls = fa.mock.calls.length - aBefore;
    expect(polls).toBeGreaterThanOrEqual(9);
    expect(polls).toBeLessThanOrEqual(12);
    expect(fb).not.toHaveBeenCalled();
    expect(seenB.length).toBeGreaterThanOrEqual(polls);
    expect(a.isLeader()).toBe(true);
    expect(b.isLeader()).toBe(false);
    stopA();
    stopB();
  });

  it('polls every 3 s ±10 %', async () => {
    const bus = new Bus();
    const times: number[] = [];
    const f = vi.fn(async () => { times.push(Date.now()); return json(200, statusBody()); });
    const a = makeTab(bus, f as unknown as typeof fetch);
    const stop = a.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(40_000);
    stop();
    const gaps = times.slice(2).map((t, i) => t - times[i + 1]!);
    expect(gaps.length).toBeGreaterThan(8);
    for (const g of gaps) {
      expect(g).toBeGreaterThanOrEqual(2700);
      expect(g).toBeLessThanOrEqual(3300);
    }
  });

  it('a follower takes over after 3 s of leader silence (crashed tab)', async () => {
    const bus = new Bus();
    const fa = statusFetch();
    const fb = statusFetch();
    const chA = new FakeChannel(bus);
    const a = new QueueClient({ base: '', accessToken: async () => 'tok', storage: new MemStorage(), channel: chA as unknown as BroadcastChannel, fetch: fa as unknown as typeof fetch });
    const b = makeTab(bus, fb as unknown as typeof fetch);
    a.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(5_000);
    b.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(5_000);
    expect(fb).not.toHaveBeenCalled();
    chA.close(); // A dies without a goodbye; its timers may keep firing into a dead channel
    await vi.advanceTimersByTimeAsync(2_500);
    expect(fb).not.toHaveBeenCalled();
    await vi.advanceTimersByTimeAsync(5_000);
    expect(b.isLeader()).toBe(true);
    expect(fb.mock.calls.length).toBeGreaterThan(0);
  });

  it('two tabs started together settle on one leader', async () => {
    const bus = new Bus();
    const fa = statusFetch();
    const fb = statusFetch();
    const a = makeTab(bus, fa as unknown as typeof fetch);
    const b = makeTab(bus, fb as unknown as typeof fetch);
    a.pollStatus(() => {});
    b.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(10_000);
    expect([a.isLeader(), b.isLeader()].filter(Boolean)).toHaveLength(1);
    const before = fa.mock.calls.length + fb.mock.calls.length;
    await vi.advanceTimersByTimeAsync(30_000);
    const after = fa.mock.calls.length + fb.mock.calls.length;
    expect(after - before).toBeLessThanOrEqual(12);
  });

  it('a failed poll is reported to every tab', async () => {
    const bus = new Bus();
    let fail = false;
    const fa = vi.fn(async () => (fail ? json(503, { error: { code: 'WR_RECOVERING' } }) : json(200, statusBody())));
    const a = makeTab(bus, fa as unknown as typeof fetch);
    const b = makeTab(bus, statusFetch() as unknown as typeof fetch);
    const errA = vi.fn();
    const errB = vi.fn();
    a.pollStatus(() => {}, errA);
    await vi.advanceTimersByTimeAsync(5_000);
    b.pollStatus(() => {}, errB);
    await vi.advanceTimersByTimeAsync(1_000);
    fail = true;
    await vi.advanceTimersByTimeAsync(4_000);
    expect(errA).toHaveBeenCalled();
    expect(errB).toHaveBeenCalled();
  });
});

describe('GenWatcher', () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it('gen change triggers one me() within 0–20s', async () => {
    for (const r of [0, 0.37, 0.999]) {
      const me = vi.fn(async () => {});
      const w = new GenWatcher(me, { maxDelayMs: 20_000, random: () => r });
      w.observe(3); // first sighting: no call
      await vi.advanceTimersByTimeAsync(25_000);
      expect(me).not.toHaveBeenCalled();
      w.observe(4);
      w.observe(4);
      w.observe(5); // a second change inside the window does not schedule another call
      await vi.advanceTimersByTimeAsync(Math.floor(r * 20_000));
      expect(me).toHaveBeenCalledTimes(1);
      await vi.advanceTimersByTimeAsync(30_000);
      expect(me).toHaveBeenCalledTimes(1);
      w.stop();
    }
  });

  it('a later gen change schedules another call; null gen (OFF) is ignored', async () => {
    const me = vi.fn(async () => {});
    const w = new GenWatcher(me, { maxDelayMs: 20_000, random: () => 0.5 });
    w.observe(1);
    w.observe(2);
    await vi.advanceTimersByTimeAsync(10_000);
    w.observe(null);
    w.observe(2);
    await vi.advanceTimersByTimeAsync(20_000);
    expect(me).toHaveBeenCalledTimes(1);
    w.observe(3);
    await vi.advanceTimersByTimeAsync(20_000);
    expect(me).toHaveBeenCalledTimes(2);
  });

  it('reset() (another queue): drops the pending call; the new queue\'s first gen is a first sighting', async () => {
    const me = vi.fn(async () => {});
    const w = new GenWatcher(me, { maxDelayMs: 20_000, random: () => 0.5 });
    w.observe(1);
    w.observe(2);
    w.reset();
    w.observe(40);
    await vi.advanceTimersByTimeAsync(30_000);
    expect(me).not.toHaveBeenCalled();
  });

  it('?fastgen=1 caps the delay at 1 s', async () => {
    const me = vi.fn(async () => {});
    const w = new GenWatcher(me, { maxDelayMs: 1_000, random: () => 0.999 });
    w.observe(1);
    w.observe(2);
    await vi.advanceTimersByTimeAsync(1_000);
    expect(me).toHaveBeenCalledTimes(1);
  });
});

describe('QueueClient API calls', () => {
  const ticketFor = (seq: number | null) => `${btoa(JSON.stringify({ v: 1, cid: 'c1', seq })).replace(/=+$/, '')}.sig`;

  it('join sends the bearer token and turnstile token, stores the ticket in localStorage', async () => {
    const storage = new MemStorage();
    const f = vi.fn(async (_u: string | URL | Request, init?: RequestInit) => {
      expect((init?.headers as Record<string, string>).authorization).toBe('Bearer tok');
      expect(JSON.parse(String(init?.body))).toEqual({ turnstileToken: 'pass' });
      return json(200, { ticket: ticketFor(null), status: 'PRE', seq: null, admission: null, pollAfterMs: 3000 });
    });
    const c = makeTab(new Bus(), f as unknown as typeof fetch, storage);
    const r = await c.join('pass');
    expect(r.status).toBe('PRE');
    expect(f.mock.calls[0]![0]).toBe('/wr/v1/join');
    expect(JSON.parse(storage.getItem(TICKET_KEY)!)).toMatchObject({ sub: 'c1', ticket: ticketFor(null), seq: null, status: 'PRE' });
    expect(c.ticket()).toMatchObject({ seq: null, status: 'PRE' });
  });

  // GO-API-124 review round 1, item 7: the edge limits join / redeem per device (IP + X-Device-Hash), so buyers
  // behind one carrier NAT IP do not share one bucket. The page sends the browser's device id with every call.
  it('sends X-Device-Hash on join and redeem when a device id is given', async () => {
    const seen: Record<string, string>[] = [];
    const f = vi.fn(async (u: string | URL | Request, init?: RequestInit) => {
      seen.push(init?.headers as Record<string, string>);
      if (String(u).startsWith('/wr/v1/join')) return json(200, { ticket: ticketFor(1), status: 'WAITING', seq: 1, admission: null, pollAfterMs: 3000 });
      return json(200, { admission: 'adm', expiresAt: new Date(Date.now() + 60_000).toISOString(), serverTime: Date.now() });
    });
    const c = makeTab(new Bus(), f as unknown as typeof fetch, new MemStorage(), { deviceHash: () => 'd'.repeat(32) });
    await c.join('pass');
    await c.redeem();
    expect(seen.map((h) => h['x-device-hash'])).toEqual(['d'.repeat(32), 'd'.repeat(32)]);
  });

  it('join sends existingTicket when one is stored', async () => {
    const storage = new MemStorage();
    storage.setItem(TICKET_KEY, JSON.stringify({ sub: 'c1', ticket: ticketFor(5), seq: 5, status: 'WAITING' }));
    const f = vi.fn(async (_u: string | URL | Request, init?: RequestInit) => {
      expect(JSON.parse(String(init?.body)).existingTicket).toBe(ticketFor(5));
      return json(200, { ticket: ticketFor(5), status: 'WAITING', seq: 5, admission: null, pollAfterMs: 3000 });
    });
    await makeTab(new Bus(), f as unknown as typeof fetch, storage).join('pass');
    expect(f).toHaveBeenCalledOnce();
  });

  it('errors become WrApiError with code and details', async () => {
    const f = vi.fn(async () => json(429, { error: { code: 'WR_BUSY', message: 'busy', details: { retryAfterMs: 700 } } }));
    const c = makeTab(new Bus(), f as unknown as typeof fetch);
    await expect(c.redeem()).rejects.toMatchObject({ status: 429, code: 'WR_BUSY', details: { retryAfterMs: 700 } });
    await expect(c.redeem()).rejects.toBeInstanceOf(WrApiError);
  });

  it('redeem on WR_TICKET_STALE stores details.ticket and retries with it', async () => {
    const storage = new MemStorage();
    storage.setItem(TICKET_KEY, JSON.stringify({ sub: 'c1', ticket: ticketFor(5), seq: 5, status: 'WAITING' }));
    const bodies: unknown[] = [];
    const f = vi.fn(async (_u: string | URL | Request, init?: RequestInit) => {
      bodies.push(JSON.parse(String(init?.body)));
      if (bodies.length === 1) return json(409, { error: { code: 'WR_TICKET_STALE', details: { ticket: ticketFor(9) } } });
      return json(200, { admission: 'jwt', expiresAt: '2026-12-01T10:30:00.000Z' });
    });
    const c = makeTab(new Bus(), f as unknown as typeof fetch, storage);
    const r = await c.redeem('pass');
    expect(r.admission).toBe('jwt');
    expect(bodies).toEqual([
      { ticket: ticketFor(5), turnstileToken: 'pass' },
      { ticket: ticketFor(9), turnstileToken: 'pass' },
    ]);
    expect(c.ticket()).toMatchObject({ seq: 9, status: 'ADMITTED' });
  });

  // GO-API-132: redeem carries a Turnstile token only when the page has one for it (bot-check.ts)
  it('redeem without a token sends none; with one sends it', async () => {
    const storage = new MemStorage();
    storage.setItem(TICKET_KEY, JSON.stringify({ sub: 'c1', ticket: ticketFor(5), seq: 5, status: 'WAITING' }));
    const bodies: unknown[] = [];
    const f = vi.fn(async (_u: string | URL | Request, init?: RequestInit) => {
      bodies.push(JSON.parse(String(init?.body)));
      return json(200, { admission: 'jwt', expiresAt: '2026-12-01T10:30:00.000Z' });
    });
    const c = makeTab(new Bus(), f as unknown as typeof fetch, storage);
    await c.redeem();
    await c.redeem('tok-r');
    expect(bodies).toEqual([{ ticket: ticketFor(5) }, { ticket: ticketFor(5), turnstileToken: 'tok-r' }]);
  });

  it('me() sends the stored ticket in X-Queue-Ticket; a 404 NO_ENTRY clears the stored ticket', async () => {
    const storage = new MemStorage();
    storage.setItem(TICKET_KEY, JSON.stringify({ sub: 'c1', ticket: ticketFor(5), seq: 5, status: 'WAITING' }));
    const f = vi.fn(async (_u: string | URL | Request, init?: RequestInit) => {
      expect((init?.headers as Record<string, string>)['x-queue-ticket']).toBe(ticketFor(5));
      return json(404, { error: { code: 'WR_TICKET_EXPIRED', details: { reason: 'NO_ENTRY' } } });
    });
    const c = makeTab(new Bus(), f as unknown as typeof fetch, storage);
    await expect(c.me()).rejects.toMatchObject({ code: 'WR_TICKET_EXPIRED' });
    expect(c.ticket()).toBeNull();
  });

  it('leave() calls DELETE /wr/v1/me and forgets the ticket', async () => {
    const storage = new MemStorage();
    storage.setItem(TICKET_KEY, JSON.stringify({ sub: 'c1', ticket: ticketFor(5), seq: 5, status: 'WAITING' }));
    const f = vi.fn(async (u: string | URL | Request, init?: RequestInit) => {
      expect(u).toBe('/wr/v1/me');
      expect(init?.method).toBe('DELETE');
      return new Response(null, { status: 204 });
    });
    const c = makeTab(new Bus(), f as unknown as typeof fetch, storage);
    await c.leave();
    expect(c.ticket()).toBeNull();
  });

  it('a throwing storage never breaks the client', async () => {
    const broken = new MemStorage();
    broken.getItem = () => { throw new Error('SecurityError'); };
    broken.setItem = () => { throw new Error('QuotaExceeded'); };
    const f = vi.fn(async () => json(200, { ticket: ticketFor(1), status: 'WAITING', seq: 1, admission: null }));
    const c = makeTab(new Bus(), f as unknown as typeof fetch, broken);
    await expect(c.me()).resolves.toMatchObject({ seq: 1 });
    expect(c.ticket()).toMatchObject({ seq: 1 }); // kept in memory
  });

  it('a ticket stored for another account is ignored and never sent as existingTicket', async () => {
    const storage = new MemStorage();
    storage.setItem(TICKET_KEY, JSON.stringify({ sub: 'someone-else', ticket: ticketFor(5), seq: 5, status: 'WAITING' }));
    const f = vi.fn(async (_u: string | URL | Request, init?: RequestInit) => {
      expect(JSON.parse(String(init?.body))).toEqual({ turnstileToken: 'pass' });
      return json(200, { ticket: ticketFor(8), status: 'WAITING', seq: 8, admission: null });
    });
    const c = makeTab(new Bus(), f as unknown as typeof fetch, storage);
    expect(c.ticket()).toBeNull();
    await c.join('pass');
    expect(JSON.parse(storage.getItem(TICKET_KEY)!)).toMatchObject({ sub: 'c1', seq: 8 });
  });

  it('me() does not send another account\'s ticket either; a ticket without sub is ignored', async () => {
    const storage = new MemStorage();
    storage.setItem(TICKET_KEY, JSON.stringify({ ticket: ticketFor(5), seq: 5, status: 'WAITING' }));
    const f = vi.fn(async (_u: string | URL | Request, init?: RequestInit) => {
      expect((init?.headers as Record<string, string>)['x-queue-ticket']).toBeUndefined();
      return json(200, { ticket: ticketFor(5), status: 'WAITING', seq: 5, admission: null });
    });
    await makeTab(new Bus(), f as unknown as typeof fetch, storage).me();
    expect(f).toHaveBeenCalledOnce();
  });

  it('never writes the admission JWT to localStorage (shared by every tab)', async () => {
    const storage = new MemStorage();
    const f = vi.fn(async () => json(200, { ticket: ticketFor(3), status: 'ADMITTED', seq: 3, admission: 'secret.jwt.x' }));
    const c = makeTab(new Bus(), f as unknown as typeof fetch, storage);
    const r = await c.me();
    expect(r.admission).toBe('secret.jwt.x');
    expect(storage.getItem(TICKET_KEY)).not.toContain('secret.jwt.x');
    expect(c.ticket()).toMatchObject({ status: 'ADMITTED', seq: 3 });
  });

  it('onServerTime receives serverTime with the request start and receipt times, from ok and error bodies', async () => {
    const seen: [number, number, number][] = [];
    let n = 0;
    const f = vi.fn(async () => (++n === 1
      ? json(200, { ticket: ticketFor(1), status: 'WAITING', seq: 1, admission: null, serverTime: 123_456 })
      : json(429, { error: { code: 'WR_BUSY', details: { retryAfterMs: 500 } }, serverTime: 223_456 })));
    const c = makeTab(new Bus(), f as unknown as typeof fetch, new MemStorage(), {
      onServerTime: (st, sent, recv) => seen.push([st, sent, recv]),
    });
    const t0 = Date.now();
    await c.me();
    await expect(c.redeem()).rejects.toMatchObject({ code: 'WR_BUSY' });
    const t1 = Date.now();
    expect(seen.map((x) => x[0])).toEqual([123_456, 223_456]);
    for (const [, sent, recv] of seen) {
      expect(sent).toBeGreaterThanOrEqual(t0);
      expect(recv).toBeGreaterThanOrEqual(sent);
      expect(recv).toBeLessThanOrEqual(t1);
    }
  });
});

describe('QueueClient per-event queues', () => {
  beforeEach(() => { vi.useFakeTimers(); gen = 1; });
  afterEach(() => { vi.useRealTimers(); });

  const EV = '0b9c3f6e-8f1a-4c2d-9e7b-1a2b3c4d5e6f';
  const EV2 = '7d1e2f3a-4b5c-4d6e-8f9a-0b1c2d3e4f5a';
  const ticketFor = (seq: number) => `${btoa(JSON.stringify({ v: 1, cid: 'c1', seq })).replace(/=+$/, '')}.sig`;
  const entry = (seq: number) => ({ ticket: ticketFor(seq), status: 'WAITING', seq, admission: null });

  /** Channels by name on one bus each (what `new BroadcastChannel(name)` does). */
  function channels() {
    const buses = new Map<string, Bus>();
    const opened: string[] = [];
    const open = (name: string) => {
      opened.push(name);
      if (!buses.has(name)) buses.set(name, new Bus());
      return new FakeChannel(buses.get(name)!) as unknown as BroadcastChannel;
    };
    return { open, opened, buses };
  }

  /** A fake origin: status answers `qidNow()`; the API answers per queue. */
  function origin(qidNow: () => string, seqs: Record<string, number> = {}) {
    const urls: string[] = [];
    const f = vi.fn(async (u: string | URL | Request, init?: RequestInit) => {
      const url = String(u);
      urls.push(`${init?.method ?? 'GET'} ${url}`);
      if (url.startsWith('/wr/v1/status')) return json(200, { ...statusBody(), qid: qidNow() });
      const q = new URL(url, 'http://x').searchParams.get('q') ?? 'main';
      if (init?.method === 'DELETE') return new Response(null, { status: 204 });
      if (url.startsWith('/wr/v1/redeem')) return json(200, { admission: `adm-${q}`, expiresAt: '2026-12-01T10:30:00.000Z' });
      return json(200, entry(seqs[q] ?? 1));
    });
    return { f, urls };
  }

  it('with an event: polls status?event=, then sends ?q=<qid> on join / me / redeem / leave', async () => {
    const { f, urls } = origin(() => EV, { [EV]: 4 });
    const ch = channels();
    const c = new QueueClient({ base: '', accessToken: async () => 'tok', storage: new MemStorage(), openChannel: ch.open, fetch: f as unknown as typeof fetch, subject: () => 'c1', event: EV });
    const stop = c.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(100);
    expect(urls[0]).toBe(`GET /wr/v1/status?event=${EV}`);
    expect(c.queue()).toBe(EV);
    expect(ch.opened).toEqual([`dt-wr:${EV}`]);
    await c.join('pass');
    await c.me();
    await c.redeem();
    await c.leave();
    expect(urls.slice(1)).toEqual([
      `POST /wr/v1/join?q=${EV}`, `GET /wr/v1/me?q=${EV}`, `POST /wr/v1/redeem?q=${EV}`, `DELETE /wr/v1/me?q=${EV}`,
    ]);
    await vi.advanceTimersByTimeAsync(10_000); // alone: it leads and keeps polling by event
    expect(urls.filter((u) => u.includes('status')).every((u) => u === `GET /wr/v1/status?event=${EV}`)).toBe(true);
    stop();
  });

  it('without an event (or when the event falls back to main): no ?q= at all, legacy key and channel', async () => {
    const { f, urls } = origin(() => 'main');
    const storage = new MemStorage();
    const ch = channels();
    const c = new QueueClient({ base: '', accessToken: async () => 'tok', storage, openChannel: ch.open, fetch: f as unknown as typeof fetch, subject: () => 'c1' });
    const stop = c.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(5_000);
    await c.join('pass');
    await c.me();
    await c.redeem();
    await c.leave();
    expect(urls.filter((u) => !u.includes('status'))).toEqual(['POST /wr/v1/join', 'GET /wr/v1/me', 'POST /wr/v1/redeem', 'DELETE /wr/v1/me']);
    expect(urls.filter((u) => u.includes('status')).every((u) => u === 'GET /wr/v1/status')).toBe(true);
    expect(ch.opened).toEqual(['dt-wr']);
    stop();
  });

  it('two qids keep two tickets (two tabs, two events, one account)', async () => {
    const storage = new MemStorage();
    const ch = channels();
    const a = origin(() => EV, { [EV]: 4 });
    const b = origin(() => EV2, { [EV2]: 9 });
    const ca = new QueueClient({ base: '', accessToken: async () => 'tok', storage, openChannel: ch.open, fetch: a.f as unknown as typeof fetch, subject: () => 'c1', event: EV });
    const cb = new QueueClient({ base: '', accessToken: async () => 'tok', storage, openChannel: ch.open, fetch: b.f as unknown as typeof fetch, subject: () => 'c1', event: EV2 });
    const stopA = ca.pollStatus(() => {});
    const stopB = cb.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(5_000);
    await ca.join('pass');
    await cb.join('pass');
    expect(ca.ticket()).toMatchObject({ seq: 4 });
    expect(cb.ticket()).toMatchObject({ seq: 9 });
    expect(JSON.parse(storage.getItem(`dt_wr_ticket:${EV}`)!)).toMatchObject({ seq: 4 });
    expect(JSON.parse(storage.getItem(`dt_wr_ticket:${EV2}`)!)).toMatchObject({ seq: 9 });
    expect(storage.getItem(TICKET_KEY)).toBeNull();
    // separate channels: each leads its own queue
    expect(ca.isLeader()).toBe(true);
    expect(cb.isLeader()).toBe(true);
    // B's join sent no existingTicket from A's queue
    const joinB = b.f.mock.calls.find((c) => String(c[0]).startsWith('/wr/v1/join'))!;
    expect(JSON.parse(String(joinB[1]!.body))).toEqual({ turnstileToken: 'pass' });
    stopA();
    stopB();
  });

  it('a status qid switch drops the old queue\'s in-memory ticket, keeps its stored one, and moves the channel', async () => {
    let qid = 'main';
    const { f, urls } = origin(() => qid, { main: 3, [EV]: 7 });
    const storage = new MemStorage();
    const ch = channels();
    const switches: string[] = [];
    const c = new QueueClient({
      base: '', accessToken: async () => 'tok', storage, openChannel: ch.open, fetch: f as unknown as typeof fetch, subject: () => 'c1', event: EV,
      onQueue: (q) => switches.push(q),
    });
    const seen: string[] = [];
    const stop = c.pollStatus((s) => seen.push(s.qid));
    await vi.advanceTimersByTimeAsync(5_000);
    expect(c.queue()).toBe('main');
    expect(ch.opened).toEqual(['dt-wr']);
    await c.join('pass');
    expect(c.ticket()).toMatchObject({ seq: 3 });
    expect(c.isLeader()).toBe(true);

    qid = EV; // the event's own queue went live
    await vi.advanceTimersByTimeAsync(3_500);
    expect(c.queue()).toBe(EV);
    expect(switches).toEqual(['main', EV]);
    expect(ch.opened).toEqual(['dt-wr', `dt-wr:${EV}`]);
    expect(ch.buses.get('dt-wr')!.members.size).toBe(0); // the old channel was closed
    expect(c.ticket()).toBeNull(); // nothing for the new queue yet
    expect(JSON.parse(storage.getItem(TICKET_KEY)!)).toMatchObject({ seq: 3 }); // the main ticket survives
    expect(seen.at(-1)).toBe(EV);
    // re-elected on the new channel, alone: leads again and polls
    await vi.advanceTimersByTimeAsync(4_000);
    expect(c.isLeader()).toBe(true);
    await c.join('pass');
    expect(urls.at(-1)).toBe(`POST /wr/v1/join?q=${EV}`);
    expect(c.ticket()).toMatchObject({ seq: 7 });
    stop();
  });

  it('a follower of another source still notices its own queue going live', async () => {
    // tab M (no event) leads 'dt-wr'; tab E (event, queue not live yet → main) follows it
    let evQid = 'main';
    const m = origin(() => 'main');
    const e = origin(() => evQid);
    const ch = channels();
    const cm = new QueueClient({ base: '', accessToken: async () => 'tok', storage: new MemStorage(), openChannel: ch.open, fetch: m.f as unknown as typeof fetch, subject: () => 'c1' });
    const stopM = cm.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(5_000);
    const ce = new QueueClient({ base: '', accessToken: async () => 'tok', storage: new MemStorage(), openChannel: ch.open, fetch: e.f as unknown as typeof fetch, subject: () => 'c1', event: EV });
    const stopE = ce.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(5_000);
    expect(ce.queue()).toBe('main');
    expect(cm.isLeader()).toBe(true);
    expect(ce.isLeader()).toBe(false);
    evQid = EV;
    await vi.advanceTimersByTimeAsync(20_000);
    expect(ce.queue()).toBe(EV);
    expect(ce.isLeader()).toBe(true);
    expect(cm.queue()).toBe('main');
    stopM();
    stopE();
  });

  it('fix 1: a me() for the old queue that fails WR_TICKET_EXPIRED after a switch leaves the new queue\'s ticket alone', async () => {
    let qid = EV;
    const storage = new MemStorage();
    const ch = channels();
    let releaseMe!: () => void;
    const f = vi.fn(async (u: string | URL | Request, init?: RequestInit) => {
      const url = String(u);
      if (url.startsWith('/wr/v1/status')) return json(200, { ...statusBody(), qid });
      if (url.startsWith('/wr/v1/me')) {
        await new Promise<void>((r) => { releaseMe = r; });
        return json(410, { error: { code: 'WR_TICKET_EXPIRED', details: {} } });
      }
      expect(init?.method).toBe('POST');
      return json(200, entry(url.includes(EV2) ? 9 : 4));
    });
    const c = new QueueClient({ base: '', accessToken: async () => 'tok', storage, openChannel: ch.open, fetch: f as unknown as typeof fetch, subject: () => 'c1', event: EV });
    const stop = c.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(5_000);
    await c.join('pass');
    const pending = c.me(); // for EV
    await vi.advanceTimersByTimeAsync(10);
    qid = EV2;
    await vi.advanceTimersByTimeAsync(3_500);
    expect(c.queue()).toBe(EV2);
    await c.join('pass');
    expect(c.ticket()).toMatchObject({ seq: 9 });
    releaseMe();
    await expect(pending).rejects.toMatchObject({ code: 'WR_TICKET_EXPIRED' });
    expect(c.ticket()).toMatchObject({ seq: 9, status: 'WAITING' });
    expect(JSON.parse(storage.getItem(`dt_wr_ticket:${EV2}`)!)).toMatchObject({ seq: 9, status: 'WAITING' });
    expect(JSON.parse(storage.getItem(`dt_wr_ticket:${EV}`)!)).toMatchObject({ status: 'EXPIRED' }); // spent on its own queue
    stop();
  });

  it('fix 2: status answers arriving out of order never flip the queue back', async () => {
    let n = 0;
    const ch = channels();
    const switches: string[] = [];
    const f = vi.fn(async () => {
      const i = ++n;
      if (i === 1) { // the hello-timeout fetch: slow, and its (older) answer names another queue
        await new Promise((r) => setTimeout(r, 5_000));
        return json(200, { ...statusBody(), qid: EV });
      }
      return json(200, { ...statusBody(), qid: 'main' });
    });
    const c = new QueueClient({ base: '', accessToken: async () => 'tok', storage: new MemStorage(), openChannel: ch.open, fetch: f as unknown as typeof fetch, subject: () => 'c1', onQueue: (q) => switches.push(q) });
    const stop = c.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(4_000); // takeover at ~3 s: the leader's fetch answers main first
    expect(n).toBeGreaterThanOrEqual(2);
    await vi.advanceTimersByTimeAsync(5_000);
    expect(c.queue()).toBe('main');
    expect(switches).toEqual(['main']);
    stop();
  });

  it('fix 3: a follower\'s failed own check is not reported (the leader is healthy)', async () => {
    const m = origin(() => 'main');
    let failE = false;
    const e = vi.fn(async () => (failE ? json(503, {}) : json(200, { ...statusBody(), qid: 'main' })));
    const ch = channels();
    const cm = new QueueClient({ base: '', accessToken: async () => 'tok', storage: new MemStorage(), openChannel: ch.open, fetch: m.f as unknown as typeof fetch, subject: () => 'c1' });
    const errM = vi.fn();
    const errE = vi.fn();
    const stopM = cm.pollStatus(() => {}, errM);
    await vi.advanceTimersByTimeAsync(5_000);
    const ce = new QueueClient({ base: '', accessToken: async () => 'tok', storage: new MemStorage(), openChannel: ch.open, fetch: e as unknown as typeof fetch, subject: () => 'c1', event: EV });
    const stopE = ce.pollStatus(() => {}, errE);
    await vi.advanceTimersByTimeAsync(2_000);
    failE = true;
    const before = e.mock.calls.length;
    await vi.advanceTimersByTimeAsync(25_000);
    expect(e.mock.calls.length).toBeGreaterThan(before); // it did check
    expect(errE).not.toHaveBeenCalled();
    expect(errM).not.toHaveBeenCalled();
    stopM();
    stopE();
  });

  it('fix 4: refreshStatus() asks the status at once (after a WR_OFF)', async () => {
    const { f, urls } = origin(() => 'main');
    const c = new QueueClient({ base: '', accessToken: async () => 'tok', storage: new MemStorage(), openChannel: channels().open, fetch: f as unknown as typeof fetch, subject: () => 'c1' });
    const seen: number[] = [];
    const stop = c.pollStatus(() => seen.push(Date.now()));
    await vi.advanceTimersByTimeAsync(3_500); // leader, first poll done
    const count = urls.length;
    c.refreshStatus();
    await vi.advanceTimersByTimeAsync(10);
    expect(urls.length).toBe(count + 1);
    expect(urls.at(-1)).toBe('GET /wr/v1/status');
    stop();
  });

  it('fix round 2: 5 rapid WR_OFF refreshes cause at most 2 status requests within 1.5 s', async () => {
    const { f, urls } = origin(() => 'main');
    const c = new QueueClient({ base: '', accessToken: async () => 'tok', storage: new MemStorage(), openChannel: channels().open, fetch: f as unknown as typeof fetch, subject: () => 'c1' });
    const stop = c.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(3_500); // leader; its next poll is ≥ 2.7 s away
    const count = urls.length;
    for (let i = 0; i < 5; i++) {
      c.refreshStatus();
      await vi.advanceTimersByTimeAsync(100);
    }
    await vi.advanceTimersByTimeAsync(1_000); // 1.5 s since the first
    expect(urls.length - count).toBeGreaterThanOrEqual(1);
    expect(urls.length - count).toBeLessThanOrEqual(2);
    stop();
  });

  it('fix round 2: refreshStatus() before polling starts fetches as soon as it does', async () => {
    const { f, urls } = origin(() => 'main');
    const c = new QueueClient({ base: '', accessToken: async () => 'tok', storage: new MemStorage(), openChannel: channels().open, fetch: f as unknown as typeof fetch, subject: () => 'c1' });
    c.refreshStatus();
    expect(urls).toEqual([]);
    const stop = c.pollStatus(() => {});
    await vi.advanceTimersByTimeAsync(10); // well before the 400 ms hello timeout
    expect(urls).toEqual(['GET /wr/v1/status']);
    stop();
  });
});

