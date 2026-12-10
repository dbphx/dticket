// wr-checkout (GO-API-31, 07 §5 / §9): VUS (default 100) buyers buy a GA ticket type of CAPACITY (default 1 000)
// tickets split into BUCKETS (default 8) inventory buckets, through the AdmissionGuard: each customer joins the
// waiting room, is called, redeems, then POST /v1/me/orders with the admission (X-Admission-Token) and pays it
// with the MOCK gateway (POST …/payments → the mock pay page's signed IPN form → POST /v1/payments/mock/ipn).
//   pnpm load:stack                       # the bench stack; the api needs PAYMENT_METHODS=MOCK in .env.local
//   pnpm load wr-checkout                 # TOKENS defaults to 1 500 here (run-scenario.sh)
//   K6_VUS=100 CAPACITY=1000 BUCKETS=8 QTY=2 pnpm load wr-checkout
//
// One iteration = one customer (shared-iterations, at most CUSTOMERS = TOKENS − 100): wait, redeem, order QTY
// tickets (INSUFFICIENT_QUANTITY → retry with what is left, 503 INVENTORY_BUSY / 409 IDEMPOTENCY_IN_PROGRESS →
// retry after Retry-After with the same Idempotency-Key, at most 5 times), pay. SOLD_OUT ends the customer.
// The event is created in setup() through the backoffice API on catalog's own listener (API, :4022,
// X-Dev-Staff; STAFF_AUTH_MODE=mock): it is not the seeded show, so runs do not share inventory.
//
// Pass:
//   - k6: checkout_hold_ms p(95) < HOLD_P95_MS (default 500): POST /v1/me/orders latency of the 201s (the hold);
//     checkout_5xx rate < 0.1 %; checkout_unexpected = 0; checkout_tickets_paid == CAPACITY (threshold).
//   - analyze.mjs (checkout): sold_count = CAPACITY, held_count = 0 on the ticket type and its buckets, and
//     the ten checks of backend/internal/inventory/invariants.sql (the file the api embeds) return no row.
import http from 'k6/http';
import { sleep } from 'k6';
import exec from 'k6/execution';
import { Counter, Rate, Trend } from 'k6/metrics';
import {
  BASE, COMMON_OPTIONS, customer, endSession, env, envNum, errCode, freshSession, parse, tokens, waitAndRedeem,
} from './common.js';

const VUS = envNum('VUS', 100);
const CAPACITY = envNum('CAPACITY', 1000);
const BUCKETS = envNum('BUCKETS', 8);
const QTY = envNum('QTY', 2);
const RATE = envNum('RATE', 200);
const HOLD_RATE = envNum('HOLD_RATE', 300);
const HOLD_P95_MS = envNum('HOLD_P95_MS', 500);
const PAY = env('PAY', '1') === '1';
const API = env('API', 'http://host.docker.internal:4022');
const STAFF = '00000000-0000-4000-8000-00000000b001';
const CATEGORY = '01900000-0000-7000-8000-000000000001'; // dev seed
const VENUE = '01900000-0000-7000-8000-000000000002'; // dev seed (GA only: no seat map needed)
const COVER = '01900000-0000-7000-8000-000000000031'; // dev seed cover (publish needs one)
const CUSTOMERS = Math.max(1, Math.min(envNum('CUSTOMERS', tokens.length - 100), tokens.length));

const holdMs = new Trend('checkout_hold_ms', true);
const payMs = new Trend('checkout_pay_ms', true);
const ipnMs = new Trend('checkout_ipn_ms', true); // POST /v1/payments/mock/ipn answered 200 (the IPN apply latency)
const e5xx = new Rate('checkout_5xx');
const unexpectedC = new Counter('checkout_unexpected');
const ticketsHeld = new Counter('checkout_tickets_held');
const ticketsPaid = new Counter('checkout_tickets_paid');
const soldOut = new Counter('checkout_sold_out');
const busy = new Counter('checkout_inventory_busy');

export const options = {
  ...COMMON_OPTIONS,
  scenarios: {
    buyers: { executor: 'shared-iterations', exec: 'buyer', vus: VUS, iterations: CUSTOMERS, maxDuration: env('MAX_DURATION', '10m') },
  },
  thresholds: {
    checkout_hold_ms: [`p(95)<${HOLD_P95_MS}`],
    checkout_5xx: ['rate<0.001'],
    checkout_unexpected: ['count==0'],
    ...(PAY ? { checkout_tickets_paid: [`count==${CAPACITY}`] } : { checkout_tickets_held: [`count==${CAPACITY}`] }),
  },
};

const JSON_H = { 'content-type': 'application/json' };
const auth = (c, extra = {}) => ({ authorization: `Bearer ${c.t}`, ...extra });
const key = () => `ck-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`;

function admin(method, path, body) {
  const res = http.request(method, `${API}${path}`, body === undefined ? null : JSON.stringify(body),
    { headers: { 'x-dev-staff': STAFF, ...(body === undefined ? {} : JSON_H) }, tags: { name: 'admin' }, timeout: '30s' });
  if (res.status >= 300) throw new Error(`admin ${method} ${path} → ${res.status} ${res.body}`);
  return parse(res) || {};
}

function note(res, name) {
  e5xx.add(res.status === 0 || res.status >= 500, { name });
}

export function setup() {
  const now = Date.now();
  const iso = (ms) => new Date(now + ms).toISOString();
  const slug = `lt-checkout-${now.toString(36)}`;
  const ev = admin('POST', '/v1/admin/events', {
    slug, title: `Load test ${slug}`, categoryId: CATEGORY, organizerName: 'dticket load test', saleOpensAt: iso(-60_000), coverMediaId: COVER,
  });
  const show = admin('POST', `/v1/admin/events/${ev.id}/shows`, { venueId: VENUE, startsAt: iso(7 * 86_400_000), endsAt: iso(7 * 86_400_000 + 3 * 3_600_000) });
  const tt = admin('POST', `/v1/admin/shows/${show.id}/ticket-types`, {
    code: 'GA', name: 'Vé thường', price: 100000, capacity: CAPACITY, saleStartsAt: iso(-60_000), saleEndsAt: iso(6 * 86_400_000),
  });
  if (BUCKETS > 1) admin('PATCH', `/v1/admin/ticket-types/${tt.id}`, { inventoryBuckets: BUCKETS });
  admin('POST', `/v1/admin/events/${ev.id}/publish`, {});
  admin('POST', `/v1/admin/events/${ev.id}/start-sale`, {});
  console.log(`CHECKOUT_EVENT ${show.id} ${tt.id} ${CAPACITY} ${BUCKETS} ${slug}`);
  const s = freshSession('ACTIVE', { rate: RATE, holdRate: HOLD_RATE });
  return { ...s, showId: show.id, ttId: tt.id };
}

export function teardown(data) {
  endSession(data);
}

/** POST /v1/me/orders: one key per intent, the same key on 503 / IN_PROGRESS / no answer (apps/web intent.ts). */
function order(c, admission, data, qty) {
  const k = key();
  const body = JSON.stringify({ showId: data.showId, items: [{ ticketTypeId: data.ttId, qty }] });
  for (let i = 0; i < 6; i++) {
    const res = http.post(`${BASE}/v1/me/orders`, body,
      { headers: auth(c, { ...JSON_H, 'x-admission-token': admission, 'idempotency-key': k }), tags: { name: 'order' }, timeout: '30s' });
    const code = errCode(res);
    if (res.status === 503 && code === 'INVENTORY_BUSY') {
      busy.add(1);
      sleep(Number(res.headers['Retry-After'] || 1));
      continue;
    }
    note(res, 'order');
    if (res.status === 0 || res.status >= 500 || code === 'IDEMPOTENCY_IN_PROGRESS') {
      sleep(Number(res.headers['Retry-After'] || 1));
      continue;
    }
    if (res.status === 201) holdMs.add(res.timings.duration);
    return { res, code };
  }
  return { res: null, code: 'GAVE_UP' };
}

/** MOCK payment: create the attempt, read the signed success form off the pay page, post it as the gateway's IPN. */
function pay(c, orderId) {
  const t0 = Date.now();
  const a = http.post(`${BASE}/v1/me/orders/${orderId}/payments`, JSON.stringify({ method: 'MOCK' }),
    { headers: auth(c, { ...JSON_H, 'idempotency-key': key() }), tags: { name: 'pay' }, timeout: '30s' });
  note(a, 'pay');
  if (a.status !== 200) return false;
  const u = parse(a).payUrl;
  const path = u.replace(/^https?:\/\/[^/]+/, '');
  const page = http.get(`${BASE}${path}`, { tags: { name: 'mock_page' }, timeout: '30s' });
  note(page, 'mock_page');
  const form = /<form[^>]*>([\s\S]*?)<\/form>/g;
  let fields = null;
  for (let m = form.exec(page.body); m; m = form.exec(page.body)) {
    if (/class="pay"/.test(m[1])) {
      fields = {};
      const input = /<input type="hidden" name="([^"]+)" value="([^"]*)">/g;
      for (let f = input.exec(m[1]); f; f = input.exec(m[1])) fields[f[1]] = f[2].replace(/&amp;/g, '&');
    }
  }
  if (!fields) return false;
  delete fields.browser;
  const ipn = http.post(`${BASE}/v1/payments/mock/ipn`, fields, { tags: { name: 'ipn' }, timeout: '30s' });
  note(ipn, 'ipn');
  if (ipn.status === 200) ipnMs.add(ipn.timings.duration);
  payMs.add(Date.now() - t0);
  return ipn.status === 200;
}

export function buyer(data) {
  const c = customer(exec.scenario.iterationInTest);
  if (!c) return;
  const w = waitAndRedeem(c, { pollS: 1, maxWaitS: 300 });
  if (!w.admission) {
    unexpectedC.add(1, { where: 'admission', outcome: w.outcome });
    return;
  }
  let qty = QTY;
  for (let attempt = 0; attempt < 3; attempt++) {
    const { res, code } = order(c, w.admission, data, qty);
    if (!res) {
      unexpectedC.add(1, { where: 'order', outcome: code });
      return;
    }
    if (res.status === 201) {
      ticketsHeld.add(qty);
      if (!PAY) return;
      if (pay(c, parse(res).orderId)) ticketsPaid.add(qty);
      else unexpectedC.add(1, { where: 'pay' });
      return;
    }
    if (code === 'SOLD_OUT') {
      soldOut.add(1);
      return;
    }
    const spacing = code === 'HOLD_BUDGET_EXCEEDED' ? parse(res)?.error?.details?.retryAfterMs : null;
    if (typeof spacing === 'number') {
      // valve 2's spacing between two holds of one admission: wait, then the retry below
      sleep(spacing / 1000);
      attempt--;
      continue;
    }
    if (code === 'INSUFFICIENT_QUANTITY' && qty > 1) {
      // what is left in this customer's bucket is less than QTY: take one
      qty = 1;
      continue;
    }
    if (code === 'INSUFFICIENT_QUANTITY') {
      soldOut.add(1);
      return;
    }
    unexpectedC.add(1, { where: 'order', status: String(res.status), code: String(code) });
    return;
  }
}
