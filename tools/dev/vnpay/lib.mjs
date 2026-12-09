// VNPay sandbox test helpers for the compose stack (dev only). Secrets come from the environment:
// VNPAY_TMN_CODE, VNPAY_HASH_SECRET, VNPAY_API_URL (or VNPAY_ENV_FILE=path/to/.env to load them from a file).
// Nothing here prints the hash secret or a full signature.
import { createHmac, randomUUID } from 'node:crypto';
import { readFileSync, mkdirSync, writeFileSync } from 'node:fs';
import pg from 'pg';
import { ownerClient } from '../servicedb.mjs';

export const EDGE = process.env.EDGE ?? 'http://localhost:8080';
export const ADMIN = process.env.ADMIN ?? 'http://localhost:8081';
export const FACADE = process.env.FACADE ?? 'http://localhost:4020';
export const PUBLIC = process.env.PUBLIC_BASE ?? 'https://dticket-dev.dcompa.online';
export const OUT = process.env.VNPAY_OUT ?? '.dev/vnpay/runs';
const STAFF = process.env.DEV_STAFF ?? '00000000-0000-4000-8000-0000000000e2';
const CATEGORY = '01900000-0000-7000-8000-000000000001', COVER = '01900000-0000-7000-8000-000000000031';
const DAY = 86_400_000;
export const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

export function env() {
  const e = { ...process.env };
  if (process.env.VNPAY_ENV_FILE) {
    for (const l of readFileSync(process.env.VNPAY_ENV_FILE, 'utf8').split('\n')) {
      if (!l.includes('=') || l.trimStart().startsWith('#')) continue;
      const k = l.slice(0, l.indexOf('=')).trim();
      if (e[k] === undefined) e[k] = l.slice(l.indexOf('=') + 1).trim().replace(/^"(.*)"$/, '$1');
    }
  }
  return e;
}

export const sign = (data) => createHmac('sha512', env().VNPAY_HASH_SECRET).update(data, 'utf8').digest('hex');
// PHP urlencode, as backend/internal/payments/vnpay.go phpURLEncode
export const phpEnc = (s) => Array.from(Buffer.from(String(s), 'utf8')).map((c) => {
  const ch = String.fromCharCode(c);
  if (/[A-Za-z0-9._-]/.test(ch)) return ch;
  if (ch === ' ') return '+';
  return '%' + c.toString(16).toUpperCase().padStart(2, '0');
}).join('');
export const hashData = (params) => Object.keys(params)
  .filter((k) => k.startsWith('vnp_') && k !== 'vnp_SecureHash' && k !== 'vnp_SecureHashType' && params[k] !== '' && params[k] != null)
  .sort().map((k) => phpEnc(k) + '=' + phpEnc(params[k])).join('&');
export const signedQuery = (params) => { const d = hashData(params); return d + '&vnp_SecureHash=' + sign(d); };
export const vnDate = (t = Date.now()) => new Date(t + 7 * 3600e3).toISOString().replace(/[-:T]/g, '').slice(0, 14);
export const redact = (s) => String(s).replace(/vnp_SecureHash=[0-9a-fA-F]+/g, 'vnp_SecureHash=<redacted>');

export async function call(base, method, path, { body, headers = {} } = {}) {
  const r = await fetch(base + path, { method, redirect: 'manual',
    headers: { ...(body !== undefined ? { 'content-type': 'application/json' } : {}), ...headers },
    body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text(); let json = null; try { json = text ? JSON.parse(text) : null; } catch { json = text; }
  return { status: r.status, body: json, text, location: r.headers.get('location') };
}
export async function admin(m, p, b) {
  const a = await call(ADMIN, m, p, { body: b, headers: { 'x-dev-staff': STAFF } });
  if (a.status >= 300) throw new Error(`admin ${m} ${p} → ${a.status} ${a.text}`);
  return a.body ?? {};
}

// one client per service database (tools/dev/servicedb.mjs: <DB>_OWNER_DATABASE_URL, search_path = its schema); a
// query reads one database, so unqualified names are that service's tables
const _dbs = new Map();
export async function db(name = 'commerce') {
  if (!_dbs.has(name)) {
    const c = ownerClient(pg, name);
    _dbs.set(name, c.connect().then(() => c));
  }
  return _dbs.get(name);
}
export async function q(sql, args = [], dbName = 'commerce') { return (await (await db(dbName)).query(sql, args)).rows; }
export async function closeDb() { const all = [..._dbs.values()]; _dbs.clear(); await Promise.all(all.map(async (c) => (await c).end())); }

// createEvent: a published, on-sale [TEST-PAY] event with one show and one GA ticket type.
export async function createEvent({ holdTtlSeconds, price = 150_000, capacity = 10 } = {}) {
  const venueId = randomUUID();
  await q('INSERT INTO catalog.venue (id, name, province_code) VALUES ($1,$2,$3)', [venueId, `[TEST-PAY] venue ${venueId.slice(0, 8)}`, '79'], 'catalog');
  const now = Date.now(), slug = `test-pay-${now.toString(36)}`;
  const ev = await admin('POST', '/v1/admin/events', { slug, title: `[TEST-PAY] VNPay sandbox ${slug}`, summary: 'VNPay sandbox test',
    categoryId: CATEGORY, organizerName: 'dticket test', saleOpensAt: new Date(now - 60_000).toISOString(), coverMediaId: COVER,
    ...(holdTtlSeconds ? { holdTtlSeconds } : {}) });
  const show = await admin('POST', `/v1/admin/events/${ev.id}/shows`, { venueId, startsAt: new Date(now + 7 * DAY).toISOString(),
    endsAt: new Date(now + 7 * DAY + 3 * 3600_000).toISOString() });
  const tt = await admin('POST', `/v1/admin/shows/${show.id}/ticket-types`, { code: 'GA', name: 'Vé thường', price, capacity,
    saleStartsAt: new Date(now - 60_000).toISOString(), saleEndsAt: new Date(now + 6 * DAY).toISOString() });
  await admin('POST', `/v1/admin/events/${ev.id}/publish`, {});
  await admin('POST', `/v1/admin/events/${ev.id}/start-sale`, {});
  return { eventId: ev.id, showId: show.id, ticketTypeId: tt.id, venueId };
}

export async function buyer() {
  const tok = await call(FACADE, 'POST', '/dev/token', { body: { customerId: randomUUID() } });
  if (tok.status !== 200) throw new Error('/dev/token ' + tok.text);
  return { authorization: `Bearer ${tok.body.accessToken}`, 'x-device-hash': randomUUID().replace(/-/g, '') };
}

export async function createOrder(ev, auth, qty = 2) {
  const key = randomUUID(); let o;
  for (let i = 0; i < 120; i++) {
    o = await call(EDGE, 'POST', '/v1/me/orders', { body: { showId: ev.showId, items: [{ ticketTypeId: ev.ticketTypeId, qty }] },
      headers: { ...auth, 'idempotency-key': key } });
    if (o.status === 201) return o.body;
    await sleep(500);
  }
  throw new Error('order ' + o.status + ' ' + o.text);
}

export async function pay(orderId, auth, method = 'VNPAY') {
  return call(EDGE, 'POST', `/v1/me/orders/${orderId}/payments`, { body: { method, buyerEmail: 'test-pay@example.com' }, headers: { ...auth, 'idempotency-key': randomUUID() } });
}

export const txnRef = (payUrl) => new URL(payUrl).searchParams.get('vnp_TxnRef');

// snapshot: the DB state of an order (order, hold, attempts, refunds, incidents, tickets, e-mail, callbacks, jobs).
export async function snapshot(orderId) {
  const [o] = await q(`SELECT id, code, status, total_amount, paid_attempt_id, hold_id FROM orders WHERE id = $1`, [orderId]);
  if (!o) return null;
  const hold = o.hold_id ? (await q(`SELECT status, expires_at FROM hold WHERE id = $1`, [o.hold_id]))[0] : null;
  const attempts = await q(`SELECT id, seq, method, status, amount, provider_ref, provider_txn_id, result_code, result_message,
      result_source, pending_code, query_count, expires_at FROM payment_attempt WHERE order_id = $1 ORDER BY seq`, [orderId]);
  const refunds = await q(`SELECT id, kind, status, amount, attempt_count, provider_refund_ref, failure_reason, payment_attempt_id
      FROM refund WHERE order_id = $1 ORDER BY created_at`, [orderId]);
  const incidents = await q(`SELECT type, details FROM payment_incident WHERE order_id = $1 ORDER BY created_at`, [orderId]);
  const tickets = await q(`SELECT status, count(*)::int n FROM ticketing.ticket WHERE order_id = $1 GROUP BY 1`, [orderId], 'ticketing').catch((e) => [{ error: e.message }]);
  const email = await q(`SELECT status, to_addr, array_length(ticket_codes,1) codes FROM notification.email_message WHERE order_id = $1`, [orderId], 'notification');
  const refs = attempts.map((a) => a.provider_ref);
  const callbacks = await q(`SELECT channel, provider_ref, signature_valid, outcome, response_body, payload->>'vnp_ResponseCode' rc,
      payload->>'vnp_TransactionStatus' ts, received_at FROM payment_callback_log WHERE provider_ref = ANY($1) ORDER BY received_at`, [refs]);
  const jobs = await q(`SELECT queue, dedupe_key, attempts, max_attempts, run_at, done_at, left(last_error, 160) last_error FROM job
      WHERE dedupe_key LIKE ANY($1) ORDER BY id`, [[...attempts.map((a) => a.id + '%'), ...refunds.map((r) => 'refund:' + r.id), 'hold:' + o.hold_id]]);
  const history = await q(`SELECT from_status, to_status, reason, created_at FROM order_status_history WHERE order_id = $1 ORDER BY created_at`, [orderId]).catch(() => []);
  return { order: o, hold, attempts, refunds, incidents, tickets, email, callbacks, jobs, history };
}

// vnpay drives the sandbox pages with Playwright. action: 'pay' | 'cancel' | 'open-only' | 'wrong-otp'.
// opts.beforeConfirm: async () => {} awaited after the OTP is typed, before it is submitted (late payment).
// opts.holdOpenMs: for 'open-only', keep the page open this long. Screenshots: OUT/<tag>-<step>.png.
export async function vnpay(payUrl, action = 'pay', tag = 'run', opts = {}) {
  const { chromium } = await import('@playwright/test');
  mkdirSync(OUT, { recursive: true });
  const b = await chromium.launch(); const p = await b.newPage({ viewport: { width: 1280, height: 1000 } });
  const log = [];
  const shot = async (n) => { await p.screenshot({ path: `${OUT}/${tag}-${n}.png`, fullPage: true }).catch(() => {}); log.push(`[${n}] ${p.url().split('?')[0]}`); };
  const body = async (n = 600) => (await p.locator('body').innerText().catch(() => '')).replace(/\s+/g, ' ').slice(0, n);
  const returned = /dticket-dev\.dcompa\.online|localhost/;
  let returnUrl = null;
  let rawReturn = null;
  p.on('request', (r) => { if (/\/v1\/payments\/vnpay\/return/.test(r.url()) && !rawReturn) { rawReturn = r.url(); returnUrl = redact(rawReturn);
    // the full VNPay-signed return URL stays in a local file only (opts.rawReturnFile): it can be delivered later as a delayed IPN
    if (opts.rawReturnFile) writeFileSync(opts.rawReturnFile, rawReturn); } });
  try {
    await p.goto(payUrl, { waitUntil: 'domcontentloaded', timeout: 60000 }); await p.waitForTimeout(3000);
    if (action === 'open-only') { await shot('open'); if (opts.holdOpenMs) { await p.waitForTimeout(opts.holdOpenMs); await p.reload().catch(() => {}); await p.waitForTimeout(3000); await shot('after-wait'); } return { log, final: redact(p.url()), returnUrl, text: await body() }; }
    await p.getByText('Thẻ nội địa và tài khoản ngân hàng').first().click(); await p.waitForTimeout(2500);
    const search = p.locator('input[placeholder*="Tìm"], input[type="search"], #searchPayMethod2').first();
    if (await search.count()) { await search.fill('NCB'); await p.waitForTimeout(1000); }
    await p.locator('#NCB, [data-code="NCB"], [bankcode="NCB"], img[alt*="NCB"], :text-is("NCB")').first().click({ timeout: 15000 });
    await p.waitForTimeout(6000); await shot('card');
    if (action === 'cancel') {
      await p.getByText('Hủy thanh toán', { exact: true }).first().click(); await p.waitForTimeout(2000); await shot('cancel-confirm');
      const yes = p.locator('a:has-text("Xác nhận hủy"), button:has-text("Xác nhận hủy"), a:has-text("Đồng ý"), button:has-text("Đồng ý"), button:has-text("Hủy giao dịch"), a:has-text("Hủy giao dịch")').first();
      if (await yes.count() && await yes.isVisible().catch(() => false)) await yes.click();
      await p.waitForURL(returned, { timeout: 60000 }).catch(() => {}); await p.waitForTimeout(3000); await shot('after-cancel');
      return { log, final: redact(p.url()), returnUrl, text: await body() };
    }
    await p.fill('#card_number_mask', opts.card ?? '9704198526191432198'); await p.fill('#cardHolder', 'NGUYEN VAN A'); await p.fill('#cardDate', '07/15');
    await p.waitForTimeout(800); await shot('filled');
    await p.getByText('Tiếp tục', { exact: true }).first().click(); await p.waitForTimeout(4000); await shot('after-continue');
    const agree = p.locator('a:has-text("Đồng ý & Tiếp tục"), button:has-text("Đồng ý & Tiếp tục"), #btnAgree').first();
    if (await agree.count() && await agree.isVisible().catch(() => false)) { await agree.click(); await p.waitForTimeout(4000); await shot('after-agree'); }
    const otp = p.locator('#otpvalue, input[name="otpvalue"], input[placeholder*="OTP"]').first();
    await otp.waitFor({ timeout: 30000 });
    const tries = action === 'wrong-otp' ? (opts.wrongTries ?? 3) : 0;
    for (let i = 0; i < tries; i++) {
      await otp.fill('000000'); await shot(`wrong-otp-${i + 1}`);
      await p.locator('#btnConfirm, button:has-text("Thanh toán"), a:has-text("Thanh toán")').first().click();
      await p.waitForTimeout(4000); await shot(`after-wrong-${i + 1}`); log.push(`after wrong OTP ${i + 1}: ${await body(300)}`);
      if (returned.test(p.url())) return { log, final: redact(p.url()), returnUrl, text: await body() };
      if (!(await otp.isVisible().catch(() => false))) break;
    }
    if (action === 'wrong-otp') {
      if (opts.thenCancel) { await p.getByText('Hủy', { exact: true }).first().click().catch((e) => log.push('no Hủy: ' + e)); await p.waitForTimeout(2000); await shot('wrong-cancel');
        const yes = p.locator('button:has-text("Xác nhận"), a:has-text("Xác nhận"), button:has-text("Đồng ý"), a:has-text("Đồng ý")').first();
        if (await yes.count() && await yes.isVisible().catch(() => false)) await yes.click(); }
      await p.waitForURL(returned, { timeout: 30000 }).catch(() => {}); await shot('wrong-final');
      return { log, final: redact(p.url()), returnUrl, text: await body() };
    }
    await otp.fill(opts.otp ?? '123456'); await shot('otp');
    if (opts.beforeConfirm) { await opts.beforeConfirm(p); await shot('before-confirm'); }
    await p.locator('#btnConfirm, button:has-text("Thanh toán"), a:has-text("Thanh toán")').first().click();
    await p.waitForURL(returned, { timeout: opts.returnTimeoutMs ?? 90000 }).catch((e) => log.push('no return: ' + String(e).slice(0, 120)));
    await p.waitForTimeout(4000); await shot('returned');
    return { log, final: redact(p.url()), returnUrl, text: await body() };
  } catch (e) {
    await shot('error');
    return { log, error: String(e).slice(0, 400), final: redact(p.url()), returnUrl, text: await body() };
  } finally { await b.close(); }
}
