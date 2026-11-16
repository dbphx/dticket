// Spec 06 §7.6: `order.paid` frees the buyer's checkout slot, so `active` keeps matching the number of
// people who may still create orders. Runs in the controller role (one instance) and only while leader.
import type { OrderEventSource } from '../adapters/order-events.js';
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
}

const silent: Logger = { info: () => {}, warn: () => {}, error: () => {} };

/**
 * Each batch: the live admissions that `order.paid` rows paid for (PgOutboxSource: new rows + a 30 s overlap
 * re-read for late commits) → ZREM their jti from `active` (non-leader Lua, only while e:{cid}.jti is that
 * jti); then ONE PG transaction marks them released and advances the cursor. A failure before the commit
 * replays the batch; both halves are idempotent, so each event takes effect once.
 */
export class OrderConsumer {
  private readonly d: OrderConsumerDeps;
  private readonly log: Logger;
  private readonly qid: string;
  private timer: NodeJS.Timeout | null = null;
  private running = false;
  private inflight: Promise<void> | null = null;

  constructor(d: OrderConsumerDeps) {
    this.d = d;
    this.log = d.logger ?? silent;
    this.qid = d.qid ?? 'main';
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

  /**
   * One batch: a set-based query (new events after the cursor + the overlap re-read, joined with the live
   * session's unreleased admissions), a pipelined ZREM, then one PG transaction for released_at + cursor.
   * Returns the number of new events consumed (the cursor moved past them).
   */
  async pollOnce(): Promise<number> {
    const cursor = await this.d.repo.outboxCursor(ORDER_CONSUMER);
    const session = await this.d.repo.liveSession(this.qid);
    const b = await this.d.source.pollPaid(cursor, session?.id ?? null, BATCH);
    if (b.releases.length === 0 && !b.last) return 0;
    await this.d.store.releaseActiveMany(b.releases);
    await this.d.repo.markReleasedAndAdvance(b.releases.map((x) => x.jti), ORDER_CONSUMER, b.last);
    if (b.releases.length > 0) this.log.info('order.paid: checkout slots released', { n: b.releases.length });
    return b.count;
  }
}
