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
    const r = await c.redeem();
    expect(r.admission).toBe('jwt');
    expect(bodies).toEqual([
      { ticket: ticketFor(5), turnstileToken: 'pass' },
      { ticket: ticketFor(9), turnstileToken: 'pass' },
    ]);
    expect(c.ticket()).toMatchObject({ seq: 9, status: 'ADMITTED' });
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
