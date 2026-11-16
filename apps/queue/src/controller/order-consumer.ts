// Spec 06 §7.6: `order.paid` frees the buyer's checkout slot, so `active` keeps matching the number of
// people who may still create orders. Runs in the controller role (one instance) and only while leader.
import { ORDER_PAID, type OrderEventSource } from '../adapters/order-events.js';
import type { WrRepo } from '../pg/repo.js';
import type { WrStore } from '../redis/store.js';
import type { Logger } from './tick.js';

export const ORDER_CONSUMER = 'waiting-room';
const POLL_MS = 500;
const BATCH = 500;

export interface OrderConsumerDeps {
  store: WrStore;
  repo: WrRepo;
  source: OrderEventSource;
  /** Polls only while this says true (Controller.isLeader). */
  isLeader: () => boolean;
  qid?: string;
  logger?: Logger;
  pollMs?: number;
  clock?: () => number;
}

const silent: Logger = { info: () => {}, warn: () => {}, error: () => {} };

/**
 * Each batch: for every `order.paid` row, the customer's live admission in PG for the live session →
 * ZREM its jti from `active` (non-leader Lua, only while e:{cid}.jti is that jti); then ONE PG transaction
 * marks those admissions released and advances the cursor. A failure before the commit replays the
 * batch; both halves are idempotent, so each event takes effect once.
 */
export class OrderConsumer {
  private readonly d: OrderConsumerDeps;
  private readonly log: Logger;
  private readonly qid: string;
  private readonly clock: () => number;
  private timer: NodeJS.Timeout | null = null;
  private running = false;
  private inflight: Promise<void> | null = null;

  constructor(d: OrderConsumerDeps) {
    this.d = d;
    this.log = d.logger ?? silent;
    this.qid = d.qid ?? 'main';
    this.clock = d.clock ?? Date.now;
  }

  start(): void {
    if (this.running) return;
    this.running = true;
    this.schedule(0);
  }

  async stop(): Promise<void> {
    this.running = false;
    if (this.timer) clearTimeout(this.timer);
    this.timer = null;
    await this.inflight;
  }

  private schedule(ms: number): void {
    this.timer = setTimeout(() => {
      this.inflight = this.loop().finally(() => { this.inflight = null; });
    }, ms);
    this.timer.unref?.();
  }

  private async loop(): Promise<void> {
    if (!this.running) return;
    let full = false;
    if (this.d.isLeader()) {
      try {
        full = (await this.pollOnce()) >= BATCH;
      } catch (err) {
        this.log.warn('order consumer: poll failed; retrying', { err });
      }
    }
    if (this.running) this.schedule(full ? 0 : this.d.pollMs ?? POLL_MS);
  }

  /** One batch. Returns the number of events consumed (the cursor moved past them). */
  async pollOnce(): Promise<number> {
    const cursor = await this.d.repo.outboxCursor(ORDER_CONSUMER);
    const events = await this.d.source.after(cursor, [ORDER_PAID], BATCH);
    if (events.length === 0) return 0;
    const session = await this.d.repo.liveSession(this.qid);
    const now = new Date(this.clock());
    const released: string[] = [];
    for (const ev of events) {
      if (!session || !ev.customerId) continue;
      const adm = await this.d.repo.activeAdmissionFor(session.id, ev.customerId, now).catch((err: unknown) => {
        // a malformed customerId (not a uuid) is the event's problem, not a reason to stall the stream
        if ((err as { code?: string }).code === '22P02') return null;
        throw err;
      });
      if (!adm) continue;
      await this.d.store.releaseActive(adm.customerId, adm.jti);
      released.push(adm.jti);
    }
    const last = events[events.length - 1]!;
    await this.d.repo.markReleasedAndAdvance(released, ORDER_CONSUMER, { id: last.id, createdAt: last.createdAt });
    if (released.length > 0) this.log.info('order.paid: checkout slots released', { n: released.length });
    return events.length;
  }
}
