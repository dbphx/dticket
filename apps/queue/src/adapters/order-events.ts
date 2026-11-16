// Order events from spec 02's transactional outbox (spec 06 §7.6). Only `order.paid` matters to the waiting
// room; `order.expired` / `order.cancelled` never free a checkout slot, so they are not even read.
import { randomUUID } from 'node:crypto';
import type { Pool } from 'pg';

export const ORDER_PAID = 'order.paid';

export interface OrderEventCursor {
  id: string;
  /** created_at as PG text: keeps the microseconds a JS Date would drop (the cursor compares on them). */
  createdAt: string;
}

/** One poll of `order.paid`. */
export interface OrderPaidBatch {
  /** New events after the cursor in this batch. */
  count: number;
  /** The cursor after this batch; null = no new events. */
  last: OrderEventCursor | null;
  /** Live admissions (of the given session) that the batch or the overlap window has paid for. */
  releases: { customerId: string; jti: string }[];
}

export interface OrderEventSource {
  pollPaid(cursor: OrderEventCursor | null, sessionId: string | null, limit: number): Promise<OrderPaidBatch>;
}

/** Re-read window behind the cursor (see PgOutboxSource). */
export const OUTBOX_OVERLAP_MS = 30_000;
const UUID_RE = '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$';

/**
 * Reads the shared `outbox` table, one set-based query per batch.
 *
 * `outbox.created_at` is `DEFAULT now()`, i.e. the START of the writing transaction: a row whose
 * transaction commits late carries a created_at older than rows already consumed, so a plain keyset cursor
 * would step over it and the customer's slot would stay held until the admission expires (≤ 900 s). Each
 * poll therefore also re-reads `[cursor.created_at − 30 s, cursor]`. Re-reads are idempotent and cheap: only
 * admissions still unreleased, unrevoked and unexpired in the live session match, and only those redeemed
 * before the paying order began (a customer re-admitted after paying is never freed by the old order).
 * LIMIT: an order transaction that commits more than 30 s after it began is still missed.
 * TODO(spec 02): give `outbox` a commit-ordered sequence (e.g. a bigserial assigned at commit, or
 * pg_current_xact_id snapshots) and drop the overlap.
 * Rows younger than `settleMs` wait one more poll, which keeps most late commits inside the batch itself.
 */
export class PgOutboxSource implements OrderEventSource {
  constructor(
    private readonly pool: Pool, private readonly settleMs = 300, private readonly overlapMs = OUTBOX_OVERLAP_MS,
  ) {}

  async pollPaid(cursor: OrderEventCursor | null, sessionId: string | null, limit: number): Promise<OrderPaidBatch> {
    const r = await this.pool.query(
      `WITH batch AS (
         SELECT id, created_at, payload->>'customerId' AS cid FROM outbox
         WHERE type = $7
           AND ($1::timestamptz IS NULL OR (created_at, id) > ($1::timestamptz, $2::uuid))
           AND created_at < now() - make_interval(secs => $5::double precision / 1000)
         ORDER BY created_at, id LIMIT $3
       ), overlap AS (
         SELECT id, created_at, payload->>'customerId' AS cid FROM outbox
         WHERE type = $7 AND $1::timestamptz IS NOT NULL
           AND created_at >= $1::timestamptz - make_interval(secs => $6::double precision / 1000)
           AND (created_at, id) <= ($1::timestamptz, $2::uuid)
       ), ev AS (
         SELECT created_at, CASE WHEN cid ~* $8 THEN cid::uuid END AS cid FROM batch
         UNION ALL
         SELECT created_at, CASE WHEN cid ~* $8 THEN cid::uuid END AS cid FROM overlap
       ), rel AS (
         SELECT DISTINCT a.jti, a.customer_id FROM ev
         JOIN waiting_room_admission a ON a.customer_id = ev.cid
         WHERE a.session_id = $4::uuid AND a.released_at IS NULL AND a.revoked_at IS NULL
           AND a.expires_at > now() AND a.redeemed_at <= ev.created_at
       ), last AS (
         SELECT id, created_at FROM batch ORDER BY created_at DESC, id DESC LIMIT 1
       )
       SELECT 'r' AS k, jti::text AS a, customer_id::text AS b FROM rel
       UNION ALL SELECT 'l', id::text, created_at::text FROM last
       UNION ALL SELECT 'n', count(*)::text, NULL FROM batch`,
      [cursor?.createdAt ?? null, cursor?.id ?? null, limit, sessionId, this.settleMs, this.overlapMs, ORDER_PAID, UUID_RE]);
    const out: OrderPaidBatch = { count: 0, last: null, releases: [] };
    for (const x of r.rows as { k: string; a: string; b: string | null }[]) {
      if (x.k === 'r') out.releases.push({ jti: x.a, customerId: x.b! });
      else if (x.k === 'l') out.last = { id: x.a, createdAt: x.b! };
      else out.count = Number(x.a);
    }
    return out;
  }
}

/** Dev/test: what spec 02 writes when an order is paid (tools/dev/order-paid.ts). */
export async function insertOrderEvent(pool: Pool, type: string, payload: object, aggregate = 'order'): Promise<string> {
  const id = randomUUID();
  await pool.query(`INSERT INTO outbox (id, aggregate, type, payload) VALUES ($1, $2, $3, $4)`,
    [id, aggregate, type, JSON.stringify(payload)]);
  return id;
}
