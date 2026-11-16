// Order events from spec 02's transactional outbox (spec 06 §7.6). Only `order.paid` matters to the waiting
// room; `order.expired` / `order.cancelled` never free a checkout slot, so they are not even read.
import { randomUUID } from 'node:crypto';
import type { Pool } from 'pg';

export const ORDER_PAID = 'order.paid';

export interface OrderEvent {
  id: string;
  type: string;
  /** created_at as PG text: keeps the microseconds a JS Date would drop (the cursor compares on them). */
  createdAt: string;
  /** `payload.customerId`, lowercased; null when the payload has none. */
  customerId: string | null;
}

export interface OrderEventCursor { id: string; createdAt: string }

export interface OrderEventSource {
  /** Events of `types` strictly after `cursor` in (created_at, id) order. */
  after(cursor: OrderEventCursor | null, types: string[], limit: number): Promise<OrderEvent[]>;
}

/**
 * Reads the shared `outbox` table. Rows younger than `settleMs` are skipped for now: an outbox INSERT whose
 * transaction commits late can carry an earlier created_at than rows already read, and a keyset cursor
 * would step over it. The lag bounds that window (long-running order transactions are a known limit).
 */
export class PgOutboxSource implements OrderEventSource {
  constructor(private readonly pool: Pool, private readonly settleMs = 300) {}

  async after(cursor: OrderEventCursor | null, types: string[], limit: number): Promise<OrderEvent[]> {
    const r = await this.pool.query(
      `SELECT id, type, created_at::text AS created_at, payload->>'customerId' AS customer_id FROM outbox
       WHERE type = ANY($1::text[])
         AND ($2::timestamptz IS NULL OR (created_at, id) > ($2::timestamptz, $3::uuid))
         AND created_at < now() - make_interval(secs => $5::double precision / 1000)
       ORDER BY created_at, id LIMIT $4`,
      [types, cursor?.createdAt ?? null, cursor?.id ?? null, limit, this.settleMs]);
    return r.rows.map((x) => ({
      id: x.id, type: x.type, createdAt: x.created_at,
      customerId: typeof x.customer_id === 'string' && x.customer_id ? x.customer_id.toLowerCase() : null,
    }));
  }
}

/** Dev/test: what spec 02 writes when an order is paid (tools/dev/order-paid.ts). */
export async function insertOrderEvent(pool: Pool, type: string, payload: object, aggregate = 'order'): Promise<string> {
  const id = randomUUID();
  await pool.query(`INSERT INTO outbox (id, aggregate, type, payload) VALUES ($1, $2, $3, $4)`,
    [id, aggregate, type, JSON.stringify(payload)]);
  return id;
}
