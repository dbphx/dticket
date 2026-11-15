import net from 'node:net';
import { afterAll, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { Pool } from 'pg';
import { WrRepo } from '../../src/pg/repo.js';
import { TicketWriter } from '../../src/pg/ticket-writer.js';
import { seedSession, startPgCtx, stopPgCtx, ticket, truncateAll, type PgCtx } from './helpers.js';

let ctx: PgCtx;
let repo: WrRepo;
let sid: string;

beforeAll(async () => {
  ctx = await startPgCtx();
  repo = new WrRepo(ctx.pool);
}, 180_000);
afterAll(() => stopPgCtx(ctx));
beforeEach(async () => {
  await truncateAll(ctx.pool);
  sid = await seedSession(ctx.pool);
});

const count = async () => (await ctx.pool.query('SELECT count(*)::int AS n FROM waiting_room_ticket')).rows[0].n as number;

/** TCP proxy in front of PG; close() severs every connection and refuses new ones (a real network outage). */
class Proxy {
  private server?: net.Server;
  private socks = new Set<net.Socket>();
  constructor(private target: URL, readonly port: number) {}
  static async freePort(): Promise<number> {
    const s = net.createServer();
    await new Promise<void>((r) => s.listen(0, '127.0.0.1', r));
    const p = (s.address() as net.AddressInfo).port;
    await new Promise((r) => s.close(r));
    return p;
  }
  async open(): Promise<void> {
    this.server = net.createServer((c) => {
      const u = net.connect(Number(this.target.port), this.target.hostname);
      for (const s of [c, u]) {
        this.socks.add(s);
        s.on('error', () => s.destroy());
        s.on('close', () => { this.socks.delete(s); (s === c ? u : c).destroy(); });
      }
      c.pipe(u); u.pipe(c);
    });
    await new Promise<void>((r) => this.server!.listen(this.port, '127.0.0.1', r));
  }
  async close(): Promise<void> {
    for (const s of this.socks) s.destroy();
    await new Promise((r) => this.server!.close(r));
  }
}

describe('TicketWriter', () => {
  it('coalesces multiple updates for same cid to the latest', async () => {
    const w = new TicketWriter(repo);
    const t0 = Date.now();
    const a = ticket({ status: 'WAITING', updatedAt: new Date(t0) });
    w.enqueue(sid, a);
    w.enqueue(sid, { ...a, status: 'ADMITTED', updatedAt: new Date(t0 + 10) });
    w.enqueue(sid, { ...a, status: 'ABANDONED', updatedAt: new Date(t0 + 5) }); // older: ignored
    await w.flush();
    expect(await count()).toBe(1);
    expect((await repo.ticket(sid, a.customerId))?.status).toBe('ADMITTED');
    expect(w.lagMs()).toBe(0);
  });

  it('flushes rows of several sessions', async () => {
    const sid2 = await seedSession(ctx.pool, { state: 'ENDED' });
    const w = new TicketWriter(repo);
    w.enqueue(sid, ticket());
    w.enqueue(sid2, ticket());
    await w.flush();
    expect(await count()).toBe(2);
  });

  it('background interval flushes and stop() flushes once more', async () => {
    const w = new TicketWriter(repo, { intervalMs: 50 });
    w.start();
    w.enqueue(sid, ticket());
    await vi.waitFor(async () => expect(await count()).toBe(1), { timeout: 5000 });
    w.enqueue(sid, ticket());
    await w.stop();
    expect(await count()).toBe(2);
  });

  it('throws when maxBuffer is exceeded', () => {
    const w = new TicketWriter(repo, { maxBuffer: 2 });
    w.enqueue(sid, ticket());
    w.enqueue(sid, ticket());
    expect(() => w.enqueue(sid, ticket())).toThrow(/buffer/i);
  });

  it('reports flush errors via onError and keeps rows', async () => {
    const onError = vi.fn();
    const bad = { upsertTicketsSync: async () => { throw new Error('boom'); } } as unknown as WrRepo;
    const w = new TicketWriter(bad, { onError });
    w.enqueue(sid, ticket());
    await w.flush();
    expect(onError).toHaveBeenCalledTimes(1);
    expect(w.lagMs()).toBeGreaterThanOrEqual(0);
    expect(w.size()).toBe(1);
  });

  it('keeps rows while PG is down and flushes them after it returns', async () => {
    const real = new URL(ctx.svc.url);
    const px = new Proxy(real, await Proxy.freePort());
    await px.open();
    const via = new URL(ctx.svc.url);
    via.hostname = '127.0.0.1';
    via.port = String(px.port);
    const pool = new Pool({ connectionString: via.toString(), connectionTimeoutMillis: 500 });
    pool.on('error', () => {});
    const errors: unknown[] = [];
    const w = new TicketWriter(new WrRepo(pool), { onError: (e) => errors.push(e) });
    try {
      w.enqueue(sid, ticket());
      await w.flush();
      expect(await count()).toBe(1);

      await px.close(); // outage
      for (let i = 0; i < 100; i++) w.enqueue(sid, ticket());
      await w.flush();
      expect(errors.length).toBeGreaterThan(0);
      expect(await count()).toBe(1);
      await new Promise((r) => setTimeout(r, 60));
      const lag = w.lagMs();
      expect(lag).toBeGreaterThanOrEqual(50);
      await w.flush(); // still down
      expect(w.lagMs()).toBeGreaterThanOrEqual(lag);

      w.enqueue(sid, ticket()); // enqueued while down, merges
      await px.open(); // PG back
      await w.flush();
      expect(await count()).toBe(102);
      expect(w.lagMs()).toBe(0);
    } finally {
      await pool.end().catch(() => {});
      await px.close().catch(() => {});
    }
  }, 60_000);
});
