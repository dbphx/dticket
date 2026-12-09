// pnpm dev:k8s:smoke: one mock order end to end through the dev-hpa gateway (deploy/k8s/overlays/dev-hpa): a fresh
// ON_SALE event (venue by SQL, the rest by the backoffice API on :18081, X-Dev-Staff), a /dev/token buyer (:14020),
// order, MOCK payment and its signed success IPN on :18080, then PAID and one issued ticket per item (ticketing
// consumed order.paid from Kafka: proves the pods' K8S listener). Same steps as e2e/checkout-fixtures.ts, without
// Playwright. Writes one event and one order to the dev databases (nothing is deleted). Exit 1 on any failure.
// SQL on three service databases (tools/dev/servicedb.mjs: <DB>_OWNER_DATABASE_URL, default the dticket-full instances).
import { randomUUID } from 'node:crypto';
import pg from 'pg';
import { ownerClient } from '../servicedb.mjs';

const EDGE = process.env.DEV_HPA_EDGE ?? 'http://localhost:18080';
const ADMIN = process.env.DEV_HPA_ADMIN ?? 'http://localhost:18081';
const FACADE = process.env.DEV_HPA_FACADE ?? 'http://localhost:14020';
const STAFF_ID = '00000000-0000-4000-8000-0000000000e2';
const CATEGORY = '01900000-0000-7000-8000-000000000001'; // dev seed "Âm nhạc"
const COVER = '01900000-0000-7000-8000-000000000031'; // dev seed cover
const DAY = 86_400_000;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

if (process.env.APP_ENV === 'production' || process.env.NODE_ENV === 'production') {
  console.error('dev:k8s:smoke refuses to run in production');
  process.exit(1);
}

async function call(base, method, path, { body, headers = {}, form } = {}) {
  const r = await fetch(`${base}${path}`, {
    method,
    headers: { ...(body !== undefined ? { 'content-type': 'application/json' } : {}), ...(form ? { 'content-type': 'application/x-www-form-urlencoded' } : {}), ...headers },
    body: form ? form.toString() : body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(30_000),
  });
  const text = await r.text();
  let json = null;
  try { json = text ? JSON.parse(text) : null; } catch { json = text; }
  return { status: r.status, body: json, text };
}

async function admin(method, path, body) {
  const a = await call(ADMIN, method, path, { body, headers: { 'x-dev-staff': STAFF_ID } });
  if (a.status >= 300) throw new Error(`admin ${method} ${path} → ${a.status} ${a.text}`);
  return a.body ?? {};
}

async function until(what, fn, ok, timeoutMs = 90_000) {
  const end = Date.now() + timeoutMs;
  for (;;) {
    const v = await fn();
    if (ok(v)) return v;
    if (Date.now() > end) throw new Error(`${what}: gave up, last ${JSON.stringify(v)}`);
    await sleep(500);
  }
}

const dbs = { catalog: ownerClient(pg, 'catalog'), commerce: ownerClient(pg, 'commerce'), ticketing: ownerClient(pg, 'ticketing') };
await Promise.all(Object.values(dbs).map((c) => c.connect()));
const one = async (db, sql, args) => (await dbs[db].query(sql, args)).rows[0];
try {
  const before = (await one('commerce', 'SELECT count(*)::int AS n FROM commerce.orders')).n;
  // event: venue (no venue admin route), event, show, GA type, publish, start sale
  const venueId = randomUUID();
  await dbs.catalog.query('INSERT INTO catalog.venue (id, name, province_code) VALUES ($1, $2, $3)', [venueId, `dev-hpa smoke ${venueId.slice(0, 8)}`, '79']);
  const now = Date.now();
  const slug = `dev-hpa-smoke-${now.toString(36)}`;
  const ev = await admin('POST', '/v1/admin/events', {
    slug, title: `dev-hpa smoke ${slug}`, summary: 'dev-hpa smoke', categoryId: CATEGORY, organizerName: 'dticket dev-hpa',
    saleOpensAt: new Date(now - 60_000).toISOString(), coverMediaId: COVER,
  });
  const show = await admin('POST', `/v1/admin/events/${ev.id}/shows`, {
    venueId, startsAt: new Date(now + 7 * DAY).toISOString(), endsAt: new Date(now + 7 * DAY + 3 * 3600_000).toISOString(),
  });
  const tt = await admin('POST', `/v1/admin/shows/${show.id}/ticket-types`, {
    code: 'GA', name: 'Vé thường', price: 500_000, capacity: 10,
    saleStartsAt: new Date(now - 60_000).toISOString(), saleEndsAt: new Date(now + 6 * DAY).toISOString(),
  });
  await admin('POST', `/v1/admin/events/${ev.id}/publish`, {});
  await admin('POST', `/v1/admin/events/${ev.id}/start-sale`, {});
  console.log(`event ${ev.id} show ${show.id} ticket type ${tt.id}`);

  // buyer
  const tok = await call(FACADE, 'POST', '/dev/token', { body: { customerId: randomUUID() } });
  if (tok.status !== 200) throw new Error(`/dev/token → ${tok.status} ${tok.text}`);
  const auth = { authorization: `Bearer ${tok.body.accessToken}`, 'x-device-hash': randomUUID().replace(/-/g, '') };

  // order (retried with the same key while commerce's sale projection catches up with the new event)
  const key = randomUUID();
  const order = await until('order', () => call(EDGE, 'POST', '/v1/me/orders', {
    body: { showId: show.id, items: [{ ticketTypeId: tt.id, qty: 2 }] }, headers: { ...auth, 'idempotency-key': key },
  }), (a) => a.status === 201 || (a.status < 500 && a.status !== 409 && a.status !== 429 && a.status !== 404));
  if (order.status !== 201) throw new Error(`order → ${order.status} ${order.text}`);
  const orderId = order.body.orderId;
  console.log(`order ${orderId} ${order.body.status}`);

  // MOCK payment, then the success IPN behind the mock pay page's "pay" form
  const pay = await call(EDGE, 'POST', `/v1/me/orders/${orderId}/payments`, { body: { method: 'MOCK' }, headers: { ...auth, 'idempotency-key': randomUUID() } });
  if (pay.status !== 200) throw new Error(`pay → ${pay.status} ${pay.text}`);
  const u = new URL(pay.body.payUrl, EDGE);
  const html = (await call(EDGE, 'GET', `${u.pathname}${u.search}`)).text;
  const formHtml = [...html.matchAll(/<form[^>]*>([\s\S]*?)<\/form>/g)].find((f) => /class="pay"/.test(f[1]));
  if (!formHtml) throw new Error(`mock pay page has no pay form: ${html.slice(0, 200)}`);
  const fields = new URLSearchParams();
  for (const m of formHtml[1].matchAll(/<input type="hidden" name="([^"]+)" value="([^"]*)">/g)) {
    fields.set(m[1], m[2].replace(/&amp;/g, '&').replace(/&#34;/g, '"').replace(/&#39;/g, "'").replace(/&lt;/g, '<').replace(/&gt;/g, '>'));
  }
  fields.delete('browser');
  const ipn = await call(EDGE, 'POST', '/v1/payments/mock/ipn', { form: fields });
  if (ipn.status !== 200) throw new Error(`IPN → ${ipn.status} ${ipn.text}`);

  const paid = await until('PAID', () => call(EDGE, 'GET', `/v1/me/orders/${orderId}`, { headers: auth }), (a) => a.body?.status === 'PAID', 60_000);
  console.log(`order ${orderId} ${paid.body.status}`);
  const items = (await one('commerce', 'SELECT count(*)::int AS n FROM commerce.order_item WHERE order_id = $1', [orderId])).n;
  const tickets = await until('tickets issued', async () => (await one('ticketing', 'SELECT count(*)::int AS n FROM ticketing.ticket WHERE order_id = $1', [orderId])).n, (n) => n >= items && items > 0, 90_000);
  const mine = await call(EDGE, 'GET', '/v1/me/tickets', { headers: auth });
  console.log(`tickets issued ${tickets}/${items} items; GET /v1/me/tickets → ${mine.status}`);
  const after = (await one('commerce', 'SELECT count(*)::int AS n FROM commerce.orders')).n;
  console.log(JSON.stringify({ ok: true, orderId, status: 'PAID', tickets, ordersBefore: before, ordersAfter: after }));
} catch (e) {
  console.error(`dev:k8s:smoke FAILED: ${e.message}`);
  process.exitCode = 1;
} finally {
  await Promise.all(Object.values(dbs).map((c) => c.end()));
}
