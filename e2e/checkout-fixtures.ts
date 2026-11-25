// Fixtures of the checkout e2e (e2e/checkout.spec.ts) and chaos CH-16..18 (e2e/chaos/ch16-18.spec.ts), against
// `pnpm full:up` (compose project dticket-full: PAYMENT_METHODS=MOCK, CHECKOUT_TURNSTILE=off, STAFF_AUTH_MODE=mock).
// Each test gets its own event: a fresh venue (SQL: there is no venue admin route), then the backoffice API
// (:8081, X-Dev-Staff) for the event, show, ticket types, seat map, publish and sale start — the way staff do it.
import { randomUUID } from 'node:crypto';
import { EDGE_URL, token } from '../apps/waiting-page/e2e/helpers.js';
import { psql } from './chaos/harness.js';

export const ADMIN_URL = process.env.E2E_ADMIN_URL ?? 'http://localhost:8081';
const STAFF_ID = '00000000-0000-4000-8000-0000000000e2';
const CATEGORY = '01900000-0000-7000-8000-000000000001'; // dev seed "Âm nhạc"
const COVER = '01900000-0000-7000-8000-000000000031'; // dev seed cover (publish needs one, 01 §1.3)
const DAY = 86_400_000;

export async function admin<T = Record<string, unknown>>(method: string, path: string, body?: unknown): Promise<T> {
  const r = await fetch(`${ADMIN_URL}${path}`, {
    method,
    headers: { 'x-dev-staff': STAFF_ID, ...(body !== undefined ? { 'content-type': 'application/json' } : {}) },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(30_000),
  });
  const text = await r.text();
  if (!r.ok) throw new Error(`admin ${method} ${path} → ${r.status} ${text}`);
  return (text ? JSON.parse(text) : {}) as T;
}

export interface SaleEvent {
  eventId: string; slug: string; showId: string; venueId: string;
  gaId: string | null; seatedId: string | null;
}

export interface SaleEventOptions {
  /** A GA ticket type "GA" (Vé thường). */
  ga?: { capacity: number; price?: number; buckets?: number; maxPerOrder?: number };
  /** A SEATED ticket type "VIP" over one section "A" with one row of this many seats. */
  seats?: number;
  /** event.hold_ttl_seconds (120 … 1800; default 600). */
  holdTtlSeconds?: number;
  slugPrefix?: string;
}

/** A published, ON_SALE event with one show; returns its ids. */
export async function createSaleEvent(o: SaleEventOptions): Promise<SaleEvent> {
  const venueId = randomUUID();
  await psql(`INSERT INTO venue (id, name, province_code) VALUES ('${venueId}', 'E2E venue ${venueId.slice(0, 8)}', '79')`);
  if (o.seats) {
    const r = await fetch(`${ADMIN_URL}/v1/admin/venues/${venueId}/seatmap`, {
      method: 'PUT',
      headers: { 'x-dev-staff': STAFF_ID, 'content-type': 'application/json' },
      body: JSON.stringify({
        format: 'seatmap/v1', viewBox: [0, 0, 60 + 40 * o.seats, 160],
        sections: [{ code: 'A', name: 'Khu A', priority: 0, sortOrder: 0, geometry: `M10 20H${50 + 40 * o.seats}V140H10Z`, color: '#d97706',
          rows: [{ label: 'A', count: o.seats, start: 1, x: 50, y: 80, dx: 40 }] }],
      }),
    });
    if (!r.ok) throw new Error(`seatmap → ${r.status} ${await r.text()}`);
  }
  const slug = `${o.slugPrefix ?? 'e2e-checkout'}-${Date.now().toString(36)}-${randomUUID().slice(0, 4)}`;
  const now = Date.now();
  const ev = await admin<{ id: string }>('POST', '/v1/admin/events', {
    slug, title: `E2E ${slug}`, summary: 'Checkout e2e', categoryId: CATEGORY, organizerName: 'dticket e2e',
    saleOpensAt: new Date(now - 60_000).toISOString(), coverMediaId: COVER,
    ...(o.holdTtlSeconds ? { holdTtlSeconds: o.holdTtlSeconds } : {}),
  });
  const show = await admin<{ id: string }>('POST', `/v1/admin/events/${ev.id}/shows`, {
    venueId, startsAt: new Date(now + 7 * DAY).toISOString(), endsAt: new Date(now + 7 * DAY + 3 * 3600_000).toISOString(),
  });
  const sale = { saleStartsAt: new Date(now - 60_000).toISOString(), saleEndsAt: new Date(now + 6 * DAY).toISOString() };
  let gaId: string | null = null;
  if (o.ga) {
    const tt = await admin<{ id: string }>('POST', `/v1/admin/shows/${show.id}/ticket-types`, {
      code: 'GA', name: 'Vé thường', price: o.ga.price ?? 500_000, capacity: o.ga.capacity, ...sale,
      ...(o.ga.maxPerOrder ? { maxPerOrder: o.ga.maxPerOrder } : {}),
    });
    gaId = tt.id;
    if (o.ga.buckets && o.ga.buckets > 1) await admin('PATCH', `/v1/admin/ticket-types/${gaId}`, { inventoryBuckets: o.ga.buckets });
  }
  let seatedId: string | null = null;
  if (o.seats) {
    const tt = await admin<{ id: string }>('POST', `/v1/admin/shows/${show.id}/ticket-types`, {
      code: 'VIP', name: 'Ghế VIP', price: 1_500_000, mode: 'SEATED', ...sale,
    });
    seatedId = tt.id;
    await admin('POST', `/v1/admin/shows/${show.id}/seats/materialize`, {});
    await admin('POST', `/v1/admin/shows/${show.id}/seats/assign`, { ticketTypeId: seatedId, sectionCodes: ['A'] });
  }
  await admin('POST', `/v1/admin/events/${ev.id}/publish`, {});
  await admin('POST', `/v1/admin/events/${ev.id}/start-sale`, {});
  return { eventId: ev.id, slug, showId: show.id, venueId, gaId, seatedId };
}

export interface ApiAnswer<T = Record<string, unknown>> { status: number; body: T; code: string | null; retryAfter: number | null }

/** A buyer calling the api through the edge (:8080) with a /dev/token access token. */
export class BuyerApi {
  readonly device = randomUUID().replace(/-/g, '');
  private constructor(readonly cid: string, readonly accessToken: string) {}

  static async create(cid: string = randomUUID()): Promise<BuyerApi> {
    return new BuyerApi(cid, await token(cid));
  }

  /** status 0 = no HTTP answer (connection refused / reset / timeout). */
  async call<T = Record<string, unknown>>(method: string, path: string, body?: unknown, headers: Record<string, string> = {}, timeoutMs = 20_000): Promise<ApiAnswer<T>> {
    try {
      const r = await fetch(`${EDGE_URL}${path}`, {
        method,
        headers: {
          authorization: `Bearer ${this.accessToken}`, 'x-device-hash': this.device,
          ...(body !== undefined ? { 'content-type': 'application/json' } : {}), ...headers,
        },
        body: body === undefined ? undefined : JSON.stringify(body),
        signal: AbortSignal.timeout(timeoutMs),
      });
      const text = await r.text();
      let parsed: unknown = null;
      try { parsed = text ? JSON.parse(text) : null; } catch { parsed = text; }
      const code = (parsed as { error?: { code?: string } } | null)?.error?.code ?? null;
      const ra = Number(r.headers.get('retry-after'));
      return { status: r.status, body: parsed as T, code, retryAfter: Number.isFinite(ra) && ra > 0 ? ra : null };
    } catch {
      return { status: 0, body: null as T, code: 'NETWORK', retryAfter: null };
    }
  }

  order(body: unknown, key: string): Promise<ApiAnswer<{ orderId: string; status: string }>> {
    return this.call('POST', '/v1/me/orders', body, { 'idempotency-key': key });
  }

  pay(orderId: string, method = 'MOCK', key = randomUUID()): Promise<ApiAnswer<{ attemptId: string; payUrl: string }>> {
    return this.call('POST', `/v1/me/orders/${orderId}/payments`, { method }, { 'idempotency-key': key });
  }

  get(orderId: string): Promise<ApiAnswer<{ orderId: string; status: string; refunds: { kind: string; status: string }[] }>> {
    return this.call('GET', `/v1/me/orders/${orderId}`);
  }
}

/** The signed IPN form behind the mock pay page's "Thanh toán" (success) or "Thất bại" button. */
export async function mockIpnForm(payUrl: string, outcome: 'pay' | 'fail' = 'pay'): Promise<URLSearchParams> {
  const u = new URL(payUrl, EDGE_URL);
  const html = await (await fetch(`${EDGE_URL}${u.pathname}${u.search}`)).text();
  const forms = [...html.matchAll(/<form[^>]*>([\s\S]*?)<\/form>/g)];
  const form = forms.find((f) => new RegExp(`class="${outcome}"`).test(f[1]!));
  if (!form) throw new Error(`mock pay page has no "${outcome}" form: ${html.slice(0, 300)}`);
  const fields = new URLSearchParams();
  for (const m of form[1]!.matchAll(/<input type="hidden" name="([^"]+)" value="([^"]*)">/g)) {
    fields.set(m[1]!, m[2]!.replace(/&amp;/g, '&').replace(/&#34;/g, '"').replace(/&#39;/g, "'").replace(/&lt;/g, '<').replace(/&gt;/g, '>'));
  }
  fields.delete('browser'); // server-to-server: the JSON answer, not the browser redirect
  return fields;
}

/** POSTs one IPN form to the mock gateway's IPN endpoint; returns the HTTP status (0 = none). */
export async function postIpn(fields: URLSearchParams): Promise<number> {
  try {
    const r = await fetch(`${EDGE_URL}/v1/payments/mock/ipn`, {
      method: 'POST', headers: { 'content-type': 'application/x-www-form-urlencoded' }, body: fields.toString(),
      signal: AbortSignal.timeout(30_000),
    });
    await r.arrayBuffer();
    return r.status;
  } catch {
    return 0;
  }
}

// The inventory invariants of backend/internal/inventory/invariants.go (01 §8.3, I1–I4, I6; I5 skipped: no
// tickets). Keep in sync with that file. Each query returns the offending rows; empty = healthy.
const INVARIANTS: [string, string][] = [
  ['I1 GA oversold', `SELECT id::text FROM ticket_type WHERE mode = 'GA' AND held_count + sold_count > capacity`],
  ['I1 bucket oversold', `SELECT ticket_type_id::text || '/' || bucket_no FROM ticket_type_bucket WHERE held_count + sold_count > capacity`],
  ['I1 buckets ≠ ticket_type', `SELECT tt.id::text FROM ticket_type tt
      LEFT JOIN (SELECT ticket_type_id, count(*) n, sum(capacity) c FROM ticket_type_bucket GROUP BY 1) b ON b.ticket_type_id = tt.id
     WHERE tt.mode = 'GA' AND tt.inventory_buckets > 1
       AND (coalesce(b.n, 0) <> tt.inventory_buckets OR coalesce(b.c, 0) <> tt.capacity OR tt.held_count <> 0 OR tt.sold_count <> 0)`],
  ['I2 held_count ≠ ACTIVE holds', `SELECT tt.id::text FROM ticket_type tt
      LEFT JOIN (SELECT hl.ticket_type_id, sum(hl.qty) q FROM hold_line hl JOIN hold h ON h.id = hl.hold_id
                  WHERE h.status = 'ACTIVE' GROUP BY 1) a ON a.ticket_type_id = tt.id
     WHERE tt.mode = 'GA' AND tt.inventory_buckets = 1 AND tt.held_count <> coalesce(a.q, 0)`],
  ['I2 bucket held_count ≠ ACTIVE holds', `SELECT b.ticket_type_id::text || '/' || b.bucket_no FROM ticket_type_bucket b
      JOIN ticket_type tt ON tt.id = b.ticket_type_id
      LEFT JOIN (SELECT hl.ticket_type_id, hl.bucket_no, sum(hl.qty) q FROM hold_line hl JOIN hold h ON h.id = hl.hold_id
                  WHERE h.status = 'ACTIVE' GROUP BY 1, 2) a ON a.ticket_type_id = b.ticket_type_id AND a.bucket_no = b.bucket_no
     WHERE tt.inventory_buckets > 1 AND b.held_count <> coalesce(a.q, 0)`],
  ['I2 hold line on a missing bucket', `SELECT DISTINCT hl.ticket_type_id::text || '/' || hl.bucket_no FROM hold_line hl
      JOIN hold h ON h.id = hl.hold_id JOIN ticket_type tt ON tt.id = hl.ticket_type_id
      LEFT JOIN ticket_type_bucket b ON b.ticket_type_id = hl.ticket_type_id AND b.bucket_no = hl.bucket_no
     WHERE h.status = 'ACTIVE' AND tt.mode = 'GA' AND tt.inventory_buckets > 1 AND b.ticket_type_id IS NULL`],
  ['I3 sold_count ≠ paid order items', `SELECT tt.id::text FROM ticket_type tt
      LEFT JOIN (SELECT ticket_type_id, sum(sold_count) s FROM ticket_type_bucket GROUP BY 1) b
             ON b.ticket_type_id = tt.id AND tt.inventory_buckets > 1
      LEFT JOIN (SELECT oi.ticket_type_id, count(*) n FROM order_item oi JOIN orders o ON o.id = oi.order_id
                  WHERE o.status IN ('PAID','FULFILLED','PARTIALLY_REFUNDED') AND oi.status <> 'REFUNDED'
                  GROUP BY 1) a ON a.ticket_type_id = tt.id
     WHERE tt.mode = 'GA' AND coalesce(b.s, tt.sold_count) <> coalesce(a.n, 0)`],
  ['I4 held seat without ACTIVE hold', `SELECT s.id::text FROM show_seat s LEFT JOIN hold h ON h.id = s.hold_id
     WHERE s.status = 'held' AND (h.id IS NULL OR h.status <> 'ACTIVE')`],
  ['I4 SEATED line ≠ held seats', `SELECT h.id::text FROM hold h JOIN hold_line hl ON hl.hold_id = h.id
      JOIN ticket_type tt ON tt.id = hl.ticket_type_id
     WHERE h.status = 'ACTIVE' AND tt.mode = 'SEATED'
       AND hl.qty <> (SELECT count(*) FROM show_seat WHERE hold_id = h.id AND ticket_type_id = tt.id)`],
  ['I6 quota ≠ ACTIVE holds', `SELECT q.show_id::text || '/' || q.customer_id FROM customer_show_quota q
      LEFT JOIN (SELECT show_id, customer_id, sum(total_qty) q FROM hold WHERE status = 'ACTIVE' GROUP BY 1, 2) a
             USING (show_id, customer_id)
     WHERE q.held_qty <> coalesce(a.q, 0)`],
];

/** Every invariant violation as "name: row" (empty = healthy). */
export async function invariantViolations(): Promise<string[]> {
  const sql = INVARIANTS.map(([name, q]) => `SELECT ${pgText(name)} || ': ' || v FROM (${q}) AS t(v)`).join('\nUNION ALL\n');
  return (await psql(sql)).map((r) => r.join('|'));
}

function pgText(s: string): string {
  return `'${s.replace(/'/g, "''")}'`;
}

/** One column of one row (psql -At). */
export async function sqlValue(sql: string): Promise<string> {
  return (await psql(sql))[0]?.[0] ?? '';
}
