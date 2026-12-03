// Shared k6 helpers of the wr-stress scenarios: the customer API of ONE per-event queue (?q=<qid>) through the
// compose gateway, plus counters by HTTP status / error code. Plain k6 JavaScript.
//
// Env: BASE (gateway, default http://host.docker.internal:8080), Q (qid = eventId of the [TEST-WR] event),
//      SHOW_ID, TT_ID, TOKENS_FILE (default ./tokens.json), TOKEN_OFFSET
import http from 'k6/http';
import { SharedArray } from 'k6/data';
import { Counter, Rate, Trend } from 'k6/metrics';

export const env = (n, d) => (__ENV[n] !== undefined && __ENV[n] !== '' ? __ENV[n] : d);
export const num = (n, d) => Number(env(n, d));
export const BASE = env('BASE', 'http://host.docker.internal:8080');
export const Q = env('Q', '');
export const SHOW_ID = env('SHOW_ID', '');
export const TT_ID = env('TT_ID', '');
export const TOKEN_OFFSET = num('TOKEN_OFFSET', 0);
const qs = Q ? `?q=${Q}` : '';

export const tokens = new SharedArray('tokens', () => JSON.parse(open(env('TOKENS_FILE', './tokens.json'))));
export function customer(i) {
  const k = TOKEN_OFFSET + i;
  return k < tokens.length ? tokens[k] : null;
}

// every answer, tagged by route + status + error code (the summary breaks them down)
export const answers = new Counter('wr_answers');
export const e5xx = new Rate('wr_5xx');
export const netErr = new Counter('wr_net_err');
export const statusAge = new Trend('wr_status_age_ms', true);

const JSON_H = { 'content-type': 'application/json' };

export function parse(res) {
  try {
    return res.body ? JSON.parse(res.body) : null;
  } catch (_) {
    return null;
  }
}
export function code(res) {
  const b = parse(res);
  return b && b.error ? b.error.code : '';
}
function note(route, res) {
  const c = res.status >= 400 ? code(res) : '';
  answers.add(1, { route, st: String(res.status), code: c });
  e5xx.add(res.status >= 500 || res.status === 0, { route });
  if (res.status === 0) netErr.add(1, { route, err: String(res.error_code) });
}
const auth = (c, extra = {}) => ({ authorization: `Bearer ${c.t}`, ...extra });

export function join(c, body = {}, headers = {}) {
  const res = http.post(`${BASE}/wr/v1/join${qs}`, JSON.stringify({ turnstileToken: 'pass', ...body }),
    { headers: auth(c, { ...JSON_H, ...headers }), tags: { name: 'join' }, timeout: '30s' });
  note('join', res);
  return res;
}
export function status() {
  const res = http.get(`${BASE}/wr/v1/status${qs}`, { tags: { name: 'status' }, timeout: '30s' });
  note('status', res);
  const b = res.status === 200 ? parse(res) : null;
  if (b && b.updatedAt) statusAge.add(Math.max(0, Date.now() - Date.parse(b.updatedAt)));
  return b;
}
export function me(c, ticket) {
  const res = http.get(`${BASE}/wr/v1/me${qs}`, { headers: auth(c, ticket ? { 'x-queue-ticket': ticket } : {}), tags: { name: 'me' }, timeout: '30s' });
  note('me', res);
  return res;
}
export function redeem(c, ticket, body = {}) {
  // the waiting page sends its Turnstile token on redeem (dev: 'pass'); GO-API-124 F7 challenges flagged accounts
  const res = http.post(`${BASE}/wr/v1/redeem${qs}`, JSON.stringify({ ticket, turnstileToken: 'pass', ...body }),
    { headers: auth(c, JSON_H), tags: { name: 'redeem' }, timeout: '30s' });
  note('redeem', res);
  return res;
}
export function release(c) {
  const res = http.post(`${BASE}/wr/v1/release${qs}`, null, { headers: auth(c), tags: { name: 'release' }, timeout: '30s' });
  note('release', res);
  return res;
}
export const idemKey = () => `wrs-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`;
/** POST /v1/me/orders for one GA ticket; admission may be null (no header) */
export function order(c, admission, opts = {}) {
  const h = auth(c, { ...JSON_H, 'idempotency-key': opts.key || idemKey() });
  if (admission) h['x-admission-token'] = admission;
  if (opts.device) h['x-device-hash'] = opts.device;
  const res = http.post(`${BASE}/v1/me/orders`, JSON.stringify({ showId: SHOW_ID, items: [{ ticketTypeId: TT_ID, qty: opts.qty || 1 }] }),
    { headers: h, tags: { name: 'order' }, timeout: '30s' });
  note(opts.route || 'order', res);
  return res;
}
export function cancel(c, orderId) {
  const res = http.post(`${BASE}/v1/me/orders/${orderId}/cancel`, null,
    { headers: auth(c, { 'idempotency-key': idemKey() }), tags: { name: 'cancel' }, timeout: '30s' });
  note('cancel', res);
  return res;
}
export const jitter = (s, f = 0.3) => s * (1 - f + Math.random() * 2 * f);

export const SUMMARY_STATS = ['avg', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'];
