import type { WrRepo } from './repo.js';
import type { TicketRow } from './types.js';

interface Buffered {
  row: TicketRow;
  /** Wall-clock ms the oldest still-unflushed version of this row was enqueued. */
  since: number;
}

const CHUNK = 5000;

/** Batches ticket upserts to PG. Keeps rows in memory while PG is down and retries on the next interval. */
export class TicketWriter {
  private buf = new Map<string, Map<string, Buffered>>();
  private count = 0;
  private timer: NodeJS.Timeout | null = null;
  private chain: Promise<void> = Promise.resolve();
  private readonly intervalMs: number;
  private readonly maxBuffer: number;
  private readonly onError: (err: unknown) => void;

  constructor(
    private readonly repo: WrRepo,
    opts: { intervalMs?: number; maxBuffer?: number; onError?: (err: unknown) => void } = {},
  ) {
    this.intervalMs = opts.intervalMs ?? 1000;
    this.maxBuffer = opts.maxBuffer ?? 500_000;
    this.onError = opts.onError ?? ((e) => console.error('[TicketWriter] flush failed', e));
  }

  /** Throws when the buffer is full (the HTTP layer maps this to 503). */
  enqueue(sessionId: string, row: TicketRow): void {
    this.put(sessionId, row, Date.now(), true);
  }

  size(): number {
    return this.count;
  }

  private put(sessionId: string, row: TicketRow, since: number, enforceMax: boolean, incomingIsOlder = false): void {
    let m = this.buf.get(sessionId);
    if (!m) this.buf.set(sessionId, (m = new Map()));
    const cur = m.get(row.customerId);
    if (!cur) {
      if (enforceMax && this.count >= this.maxBuffer) {
        throw new Error(`TicketWriter buffer full (${this.maxBuffer})`);
      }
      m.set(row.customerId, { row, since });
      this.count++;
      return;
    }
    // Newest updatedAt wins; on a tie the later arrival wins. The oldest enqueue time is kept for lag.
    const d = row.updatedAt.getTime() - cur.row.updatedAt.getTime();
    // On a tie the later arrival wins, except a restored (older) snapshot, which never beats what is buffered.
    const keep = d > 0 || (d === 0 && !incomingIsOlder) ? row : cur.row;
    m.set(row.customerId, { row: keep, since: Math.min(cur.since, since) });
  }

  lagMs(): number {
    let oldest = Infinity;
    for (const m of this.buf.values()) for (const b of m.values()) if (b.since < oldest) oldest = b.since;
    return oldest === Infinity ? 0 : Date.now() - oldest;
  }

  /** Flushes everything buffered; calls are serialised. Errors go to onError and the rows are kept. */
  flush(): Promise<void> {
    const run = this.chain.then(() => this.doFlush());
    this.chain = run.catch(() => {});
    return run;
  }

  private async doFlush(): Promise<void> {
    const snap = this.buf;
    if (this.count === 0) return;
    this.buf = new Map();
    this.count = 0;
    let failed = false;
    for (const [sessionId, m] of snap) {
      const items = [...m.values()];
      for (let i = 0; i < items.length; i += CHUNK) {
        if (failed) {
          this.restore(sessionId, items.slice(i));
          break;
        }
        const chunk = items.slice(i, i + CHUNK);
        try {
          await this.repo.upsertTicketsSync(sessionId, chunk.map((b) => b.row));
        } catch (err) {
          failed = true;
          this.onError(err);
          this.restore(sessionId, items.slice(i));
          break;
        }
      }
    }
  }

  /** Puts unflushed rows back, merged with anything enqueued meanwhile (latest wins). */
  private restore(sessionId: string, items: Buffered[]): void {
    for (const b of items) this.put(sessionId, b.row, b.since, false, true);
  }

  start(): void {
    if (this.timer) return;
    this.timer = setInterval(() => void this.flush(), this.intervalMs);
    this.timer.unref();
  }

  async stop(): Promise<void> {
    if (this.timer) clearInterval(this.timer);
    this.timer = null;
    await this.flush();
  }
}
