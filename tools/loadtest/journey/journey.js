// k6 buyer journey for `pnpm dev:autoscale` (tools/dev/autoscale/run.sh): every iteration is one new buyer who
// opens the event page, logs in with the dev token, joins the waiting room, waits to be called, redeems, orders,
// pays with the MOCK gateway (signed IPN) and reads their tickets. Load goes up in steps (default 100 -> 1000 -> 3000
// VU, 3 min each, then 2 min down). The event is made by prep.mjs (capacity below the number of buyers), so the
// later buyers meet SOLD_OUT, as on a real sale.
//   env: BASE (edge), FACADE (/dev/token), SLUG, SHOW_ID, TT_ID, VU1/VU2/VU3, STAGE_S (hold seconds per step),
//        DOWN_S (ramp-down seconds), QTY, OUT (summary dir, default /out)
import http from 'k6/http';
import { sleep } from 'k6';
import { Counter, Rate, Trend } from 'k6/metrics';

const env = (n, d) => (__ENV[n] !== undefined && __ENV[n] !== '' ? __ENV[n] : d);
const num = (n, d) => Number(env(n, d));
const BASE = env('BASE', 'http://host.orb.internal:18080');
const FACADE = env('FACADE', 'http://host.orb.internal:14020');
const SLUG = env('SLUG', '');
const SHOW_ID = env('SHOW_ID', '');
const TT_ID = env('TT_ID', '');
const QTY = num('QTY', 2);
const VU1 = num('VU1', 100);
const VU2 = num('VU2', 1000);
const VU3 = num('VU3', 3000);
const STAGE_S = num('STAGE_S', 180);
const DOWN_S = num('DOWN_S', 120);
const RAMP_S = Math.min(30, Math.floor(STAGE_S / 4));

export const options = {
  scenarios: {
    buyers: {
      executor: 'ramping-vus',
      startVUs: 0,
      gracefulRampDown: '30s',
      gracefulStop: '90s',
      stages: [
        { duration: `${RAMP_S}s`, target: VU1 }, { duration: `${STAGE_S - RAMP_S}s`, target: VU1 },
        { duration: `${RAMP_S}s`, target: VU2 }, { duration: `${STAGE_S - RAMP_S}s`, target: VU2 },
        { duration: `${RAMP_S}s`, target: VU3 }, { duration: `${STAGE_S - RAMP_S}s`, target: VU3 },
        { duration: `${DOWN_S}s`, target: 0 },
      ],
    },
  },
  summaryTrendStats: ['avg', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
  // journey_5xx: server errors per request < 1 %; journey_failed: a journey that hit an unexpected answer < 0.1 % of journeys
  thresholds: { journey_5xx: ['rate<0.01'], journey_failed: ['rate<0.001'] },
};

const journeys = new Counter('journey_started');
const paid = new Counter('journey_paid');
const ticketsPaid = new Counter('journey_tickets_paid');
const soldOut = new Counter('journey_sold_out');
const gaveUp = new Counter('journey_gave_up');
const unexpected = new Counter('journey_unexpected');
const e5xx = new Rate('journey_5xx');
const failedRate = new Rate('journey_failed');
let failedNow = false;
const orderMs = new Trend('journey_order_ms', true);
const waitS = new Trend('journey_wait_s');

const JSON_H = { 'content-type': 'application/json' };
// 4xx answers are part of a sale (sold out, rate limited, not yet): only 5xx and network errors count as failed
http.setResponseCallback(http.expectedStatuses({ min: 200, max: 499 }));
let logged = 0;
const warn = (what, res) => { if (__VU <= 20 && logged++ < 2) console.warn(`${what}: ${res.request.method} ${res.url.replace(/[0-9a-f-]{36}/g, ':id')} -> ${res.status} ${String(res.body).slice(0, 160)} ${res.error || ''}`); };
const bad = (tags) => { failedNow = true; unexpected.add(1, tags); if (__VU <= 20 && logged++ < 2) console.warn(`unexpected ${JSON.stringify(tags)}`); };
const designed503 = (res) => res.status === 503 && /WR_PAUSED|WR_RECOVERING|INVENTORY_BUSY/.test(String(res.body));
const note = (res) => { const bad = (res.status === 0 || res.status >= 500) && !designed503(res); if (bad) warn('5xx', res); e5xx.add(bad); };
const parse = (res) => { try { return res.body ? JSON.parse(res.body) : null; } catch (_) { return null; } };
const code = (res) => { const b = parse(res); return b && b.error ? b.error.code : null; };
const hex = (n) => Array.from({ length: n }, () => Math.floor(Math.random() * 16).toString(16)).join('');
const uuid = () => `${hex(8)}-${hex(4)}-4${hex(3)}-a${hex(3)}-${hex(12)}`;
const think = (lo, hi) => sleep(lo + Math.random() * (hi - lo));

/** The dev token, with a fresh id per attempt on a network error or 5xx (as e2e/chaos/harness.ts mint): /dev/token
 * derives a synthetic phone from the id (identity DevPhone, 10^8 values), so once the dev database holds ~10^5
 * customers about 0.1 % of new ids collide on customer_phone_key and answer 500 every time; a dev-route artefact,
 * not a buyer failure. Every failed attempt still counts in journey_5xx. */
function login() {
  for (let attempt = 0; attempt < 3; attempt++) {
    const res = http.post(`${FACADE}/dev/token`, JSON.stringify({ customerId: uuid() }), { headers: JSON_H, tags: { name: 'dev_token' }, timeout: '30s' });
    note(res);
    const b = res.status === 200 ? parse(res) : null;
    if (b) return { authorization: `Bearer ${b.accessToken}`, 'x-device-hash': hex(32) };
    if (res.status !== 0 && res.status < 500) return null;
    sleep(1 + Math.random());
  }
  return null;
}

/** Join, poll /status like the waiting page (every ~3 s), redeem when called. Returns the admission or null. */
function waitForAdmission(auth) {
  const t0 = Date.now();
  const deadline = t0 + 240_000;
  let j = http.post(`${BASE}/wr/v1/join`, JSON.stringify({ turnstileToken: 'pass' }), { headers: { ...auth, ...JSON_H }, tags: { name: 'join' }, timeout: '30s' });
  note(j);
  while (j.status >= 500 && Date.now() < deadline) {
    sleep(3 + Math.random() * 3);
    j = http.post(`${BASE}/wr/v1/join`, JSON.stringify({ turnstileToken: 'pass' }), { headers: { ...auth, ...JSON_H }, tags: { name: 'join' }, timeout: '30s' });
    note(j);
  }
  const jb = j.status === 200 ? parse(j) : null;
  if (!jb) return null;
  if (jb.status === 'ADMITTED' && jb.admission) return jb.admission;
  let ticket = jb.ticket;
  const seq = jb.seq;
  while (Date.now() < deadline) {
    const s = http.get(`${BASE}/wr/v1/status`, { tags: { name: 'status' }, timeout: '30s' });
    note(s);
    const sb = s.status === 200 ? parse(s) : null;
    if (sb && sb.serving >= seq && (sb.state === 'ACTIVE' || sb.state === 'PAUSED' || sb.state === 'DRAINING')) {
      for (let k = 0; k < 30 && Date.now() < deadline; k++) {
        const r = http.post(`${BASE}/wr/v1/redeem`, JSON.stringify({ ticket }), { headers: { ...auth, ...JSON_H }, tags: { name: 'redeem' }, timeout: '30s' });
        note(r);
        if (r.status === 200) { waitS.add((Date.now() - t0) / 1000); return parse(r).admission; }
        const rb = parse(r);
        if (r.status === 429) { sleep(((rb && rb.error && rb.error.details && rb.error.details.retryAfterMs) || 1000) / 1000); continue; }
        if (code(r) === 'WR_TICKET_STALE') { const t = rb.error.details && rb.error.details.ticket; if (t) ticket = t; continue; }
        if (code(r) === 'WR_NOT_YET') break;
        if (r.status >= 500) { sleep(1 + Math.random() * 2); continue; }
        bad({ where: 'redeem', status: String(r.status), code: String(code(r)) });
        return null;
      }
    }
    sleep(3 * (0.8 + Math.random() * 0.4));
  }
  return null;
}

/** POST /v1/me/orders: one Idempotency-Key per intent, the same key on 503 / in-progress (as apps/web does). */
function createOrder(auth, admission, qty) {
  const k = `jy-${uuid()}`;
  const body = JSON.stringify({ showId: SHOW_ID, items: [{ ticketTypeId: TT_ID, qty }] });
  for (let i = 0; i < 6; i++) {
    const res = http.post(`${BASE}/v1/me/orders`, body, { headers: { ...auth, ...JSON_H, 'x-admission-token': admission, 'idempotency-key': k }, tags: { name: 'order' }, timeout: '30s' });
    const c = code(res);
    if (res.status === 503 && c === 'INVENTORY_BUSY') { sleep(Number(res.headers['Retry-After'] || 1)); continue; }
    note(res);
    if (res.status === 0 || res.status >= 500 || c === 'IDEMPOTENCY_IN_PROGRESS') { sleep(Number(res.headers['Retry-After'] || 1)); continue; }
    if (res.status === 201) orderMs.add(res.timings.duration);
    return { res, c };
  }
  return { res: null, c: 'GAVE_UP' };
}

/** MOCK payment: the attempt, the signed success form off the mock pay page, posted as the gateway's IPN. */
function pay(auth, orderId) {
  const a = http.post(`${BASE}/v1/me/orders/${orderId}/payments`, JSON.stringify({ method: 'MOCK' }), { headers: { ...auth, ...JSON_H, 'idempotency-key': `jy-${uuid()}` }, tags: { name: 'pay' }, timeout: '30s' });
  note(a);
  if (a.status !== 200) { warn(`pay ${a.status}`, a); return false; }
  const path = parse(a).payUrl.replace(/^https?:\/\/[^/]+/, '');
  const page = http.get(`${BASE}${path}`, { tags: { name: 'mock_page' }, timeout: '30s' });
  note(page);
  const form = /<form[^>]*>([\s\S]*?)<\/form>/g;
  let fields = null;
  for (let m = form.exec(page.body); m; m = form.exec(page.body)) {
    if (/class="pay"/.test(m[1])) {
      fields = {};
      const input = /<input type="hidden" name="([^"]+)" value="([^"]*)">/g;
      for (let f = input.exec(m[1]); f; f = input.exec(m[1])) fields[f[1]] = f[2].replace(/&amp;/g, '&').replace(/&#34;/g, '"').replace(/&#39;/g, "'").replace(/&lt;/g, '<').replace(/&gt;/g, '>');
    }
  }
  if (!fields) { warn('pay page', page); return false; }
  delete fields.browser;
  const ipn = http.post(`${BASE}/v1/payments/mock/ipn`, fields, { tags: { name: 'ipn' }, timeout: '30s' });
  note(ipn);
  if (ipn.status !== 200) warn('ipn', ipn);
  return ipn.status === 200;
}

export default function () {
  failedNow = false;
  journey();
  failedRate.add(failedNow);
}

function journey() {
  journeys.add(1);
  // 1 look at the event page
  const page = http.get(`${BASE}/v1/events/${SLUG}`, { tags: { name: 'event_page' }, timeout: '30s' });
  note(page);
  if (page.status !== 200) bad({ where: 'event_page', status: String(page.status) });
  think(1, 4);
  // 2 log in (dev token)
  const auth = login();
  if (!auth) { bad({ where: 'login' }); think(5, 10); return; }
  // 3-4 queue
  const admission = waitForAdmission(auth);
  if (!admission) { gaveUp.add(1); bad({ where: 'admission' }); think(5, 10); return; }
  think(1, 3);
  // 5 order (INSUFFICIENT_QUANTITY: take one, then give up)
  let qty = QTY;
  let orderId = null;
  for (let attempt = 0; attempt < 3 && !orderId; attempt++) {
    const { res, c } = createOrder(auth, admission, qty);
    if (!res) { bad({ where: 'order', code: c }); return; }
    if (res.status === 201) { orderId = parse(res).orderId; break; }
    if (c === 'SOLD_OUT') { soldOut.add(1); think(10, 20); return; }
    const spacing = c === 'HOLD_BUDGET_EXCEEDED' ? (parse(res) && parse(res).error && parse(res).error.details && parse(res).error.details.retryAfterMs) : null;
    if (typeof spacing === 'number') { sleep(spacing / 1000); attempt--; continue; }
    if (c === 'INSUFFICIENT_QUANTITY') { if (qty > 1) { qty = 1; continue; } soldOut.add(1); think(10, 20); return; }
    bad({ where: 'order', status: String(res.status), code: String(c) });
    return;
  }
  if (!orderId) return;
  think(1, 3);
  // 6 pay (the mock gateway's IPN), 7 look at the tickets
  if (!pay(auth, orderId)) { bad({ where: 'pay' }); return; }
  let status = null;
  for (let i = 0; i < 20 && status !== 'PAID'; i++) {
    const o = http.get(`${BASE}/v1/me/orders/${orderId}`, { headers: auth, tags: { name: 'order_status' }, timeout: '30s' });
    note(o);
    if (o.status !== 200) { bad({ where: 'order_status', status: String(o.status) }); return; }
    status = (parse(o) || {}).status;
    if (status !== 'PAID') sleep(1);
  }
  if (status !== 'PAID') { bad({ where: 'paid_status' }); return; }
  paid.add(1);
  ticketsPaid.add(qty);
  think(2, 4);
  // the tickets are issued from order.paid (Kafka): allow a few seconds, then the list must hold this show's tickets
  let got = 0;
  for (let i = 0; i < 15 && got === 0; i++) {
    const t = http.get(`${BASE}/v1/me/tickets`, { headers: auth, tags: { name: 'tickets' }, timeout: '30s' });
    note(t);
    if (t.status !== 200) { bad({ where: 'tickets', status: String(t.status) }); return; }
    const b = parse(t);
    got = ((b && b.shows) || []).reduce((n, sh) => n + ((sh.tickets && sh.tickets.length) || 0), 0);
    if (got === 0) sleep(1);
  }
  if (got === 0) { bad({ where: 'tickets_empty' }); return; }
  think(5, 10);
}

export function handleSummary(data) {
  const out = env('OUT', '/out');
  const m = (n, k) => (data.metrics[n] && data.metrics[n].values[k]) || 0;
  const brief = {
    requests: m('http_reqs', 'count'),
    reqPerSec: Number(m('http_reqs', 'rate').toFixed(1)),
    httpFailedRate: Number(m('http_req_failed', 'rate').toFixed(5)),
    fiveXxRate: Number(m('journey_5xx', 'rate').toFixed(5)),
    p95ms: Number(m('http_req_duration', 'p(95)').toFixed(1)),
    p99ms: Number(m('http_req_duration', 'p(99)').toFixed(1)),
    orderP95ms: Number(m('journey_order_ms', 'p(95)').toFixed(1)),
    journeys: m('journey_started', 'count'), paidOrders: m('journey_paid', 'count'), ticketsPaid: m('journey_tickets_paid', 'count'),
    soldOut: m('journey_sold_out', 'count'), gaveUp: m('journey_gave_up', 'count'), unexpected: m('journey_unexpected', 'count'), failedJourneyRate: Number(m('journey_failed', 'rate').toFixed(5)),
    peakVUs: m('vus_max', 'max'),
  };
  return { [`${out}/k6-summary.json`]: JSON.stringify({ brief, data }, null, 1), [`${out}/k6-brief.json`]: JSON.stringify(brief, null, 1), stdout: `\nK6_BRIEF ${JSON.stringify(brief)}\n` };
}
