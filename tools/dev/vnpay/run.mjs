// VNPay sandbox scenarios against the compose stack (dev only). Usage, from the repo root:
//   VNPAY_ENV_FILE=.env node tools/dev/vnpay/run.mjs <scenario> [args]
// scenarios: success | cancel-retry | wrong-otp | timeout | late | lost-ipn | callbacks <orderId> | double | refund-show
//            snapshot <orderId> | invariants <showId...>
// Each run writes OUT/<scenario>-<time>.json (default .dev/vnpay/runs) and prints a short summary.
// The sandbox card is NCB 9704198526191432198 / NGUYEN VAN A / 07/15 / OTP 123456.
import { writeFileSync, readFileSync } from 'node:fs';
import { createEvent, buyer, createOrder, pay, vnpay, snapshot, q, closeDb, sleep, txnRef, call, admin, env, sign,
  signedQuery, PUBLIC, EDGE, OUT, redact } from './lib.mjs';

const [, , scenario, ...args] = process.argv;
const stamp = new Date().toISOString().replace(/[:.]/g, '-');
const out = { scenario, startedAt: new Date().toISOString(), steps: [] };
const step = (name, data) => { out.steps.push({ at: new Date().toISOString(), name, data }); console.log(`[${new Date().toISOString().slice(11, 19)}] ${name}`, typeof data === 'string' ? data : JSON.stringify(data, null, 0)?.slice(0, 700) ?? ''); };
const save = () => writeFileSync(`${OUT}/${scenario}-${stamp}.json`, redact(JSON.stringify(out, null, 1)));
const short = (s) => s && ({ order: s.order.status, hold: s.hold?.status, attempts: s.attempts.map((a) => `${a.seq}:${a.method}:${a.status}:${a.result_code ?? '-'}:${a.result_source ?? '-'}:q${a.query_count}`),
  refunds: s.refunds.map((r) => `${r.kind}:${r.status}:${r.amount}:calls${r.attempt_count}:${(r.failure_reason ?? '').slice(0, 80)}`),
  incidents: s.incidents.map((i) => i.type), tickets: s.tickets, email: s.email.map((e) => e.status),
  callbacks: s.callbacks.map((c) => `${c.channel}:${c.rc ?? '-'}/${c.ts ?? '-'}:${c.outcome}:${c.response_body ?? ''}`) });

async function waitFor(orderId, pred, ms, label) {
  const end = Date.now() + ms; let s;
  while (Date.now() < end) { s = await snapshot(orderId); if (pred(s)) return s; await sleep(2000); }
  step(`timeout waiting for ${label}`, short(s)); return s;
}
async function newOrder({ holdTtlSeconds, qty = 2, method = 'VNPAY' } = {}) {
  const ev = await createEvent({ holdTtlSeconds });
  const auth = await buyer();
  const order = await createOrder(ev, auth, qty);
  const p = await pay(order.orderId, auth, method);
  if (p.status !== 200) throw new Error(`pay ${p.status} ${p.text}`);
  const ctx = { ...ev, orderId: order.orderId, auth, payUrl: p.body.payUrl, attemptId: p.body.attemptId, expiresAt: p.body.expiresAt };
  out.eventIds = [...(out.eventIds ?? []), ev.eventId]; out.orderIds = [...(out.orderIds ?? []), order.orderId];
  step('order created', { eventId: ev.eventId, showId: ev.showId, orderId: order.orderId, attemptId: p.body.attemptId,
    amount: p.body.amount, expiresAt: p.body.expiresAt, txnRef: method === 'VNPAY' ? txnRef(p.body.payUrl) : null });
  return ctx;
}
const paid = (s) => s.order.status === 'PAID' || s.order.status === 'FULFILLED';

const scenarios = {
  async success() {
    const c = await newOrder(); step('before', short(await snapshot(c.orderId)));
    step('vnpay', await vnpay(c.payUrl, 'pay', 's1'));
    let s = await waitFor(c.orderId, (s) => paid(s) && s.tickets.length && s.email.length, 90_000, 'PAID + tickets + email');
    step('after', short(s)); out.snapshot = s;
  },
  async 'cancel-retry'() {
    const c = await newOrder(); step('before', short(await snapshot(c.orderId)));
    step('vnpay cancel', await vnpay(c.payUrl, 'cancel', 's2-cancel'));
    let s = await waitFor(c.orderId, (s) => s.attempts[0].status !== 'PENDING', 60_000, 'attempt 1 final');
    step('after cancel', short(s));
    const status = await call(EDGE, 'GET', `/v1/me/orders/${c.orderId}`, { headers: c.auth }); step('buyer order view', { status: status.status, orderStatus: status.body?.status });
    const p2 = await pay(c.orderId, c.auth); step('retry payment', { status: p2.status, attemptId: p2.body?.attemptId, txnRef: p2.body?.payUrl ? txnRef(p2.body.payUrl) : p2.text });
    if (p2.status === 200) {
      step('vnpay pay attempt 2', await vnpay(p2.body.payUrl, 'pay', 's2-retry'));
      s = await waitFor(c.orderId, (s) => paid(s) && s.tickets.length, 90_000, 'PAID after retry');
      step('after retry', short(s));
    }
    out.snapshot = s;
  },
  async 'wrong-otp'() {
    const c = await newOrder(); step('before', short(await snapshot(c.orderId)));
    step('vnpay wrong otp', await vnpay(c.payUrl, 'wrong-otp', 's3', { wrongTries: Number(args[0] ?? 3), thenCancel: args[1] === 'cancel' }));
    const s = await waitFor(c.orderId, (s) => s.attempts[0].status !== 'PENDING', 60_000, 'attempt final');
    step('after', short(s)); out.snapshot = s;
  },
  async card() { // VNPay's NCB test cards that fail: 9704195798459170488 (insufficient funds), 9704192181368742 (not activated),
    // 9704193370791314 (locked), 9704194841945513 (expired). args[0] = the card number
    const c = await newOrder(); step('before', short(await snapshot(c.orderId)));
    step('vnpay card ' + args[0], await vnpay(c.payUrl, 'pay', 's3-card-' + args[0].slice(-4), { card: args[0], returnTimeoutMs: 40_000 }));
    const s = await waitFor(c.orderId, (s) => s.attempts[0].status !== 'PENDING', 30_000, 'attempt final');
    step('after', short(s)); out.snapshot = s;
  },
  async timeout() { // open the VNPay page, never pay; wait past vnp_ExpireDate (= hold expiry) and our hold.expire
    const c = await newOrder({ holdTtlSeconds: Number(args[0] ?? 0) || undefined }); step('before', short(await snapshot(c.orderId)));
    const wait = new Date(c.expiresAt).getTime() - Date.now() + 60_000;
    step('vnpay open, waiting ms', String(wait));
    step('vnpay', await vnpay(c.payUrl, 'open-only', 's4', { holdOpenMs: wait }));
    let s = await waitFor(c.orderId, (s) => s.order.status === 'EXPIRED', 120_000, 'EXPIRED'); step('after expiry', short(s));
    const p2 = await pay(c.orderId, c.auth); step('pay again after expiry', { status: p2.status, body: p2.body });
    const ret = await call(EDGE, 'GET', `/v1/me/orders/${c.orderId}`, { headers: c.auth }); step('buyer order view', { status: ret.status, orderStatus: ret.body?.status });
    out.snapshot = s;
  },
  async late() { // 120 s hold; fill card + OTP, wait until our order EXPIRED, then submit at VNPay
    const c = await newOrder({ holdTtlSeconds: 120 }); step('before', short(await snapshot(c.orderId)));
    const r = await vnpay(c.payUrl, 'pay', 's5', { returnTimeoutMs: 120_000, beforeConfirm: async () => {
      const s = await waitFor(c.orderId, (s) => s.order.status === 'EXPIRED', 240_000, 'EXPIRED before confirm');
      step('order before submitting OTP', short(s));
      if (args[0]) await sleep(Number(args[0]));
    } });
    step('vnpay', r);
    let s = await waitFor(c.orderId, (s) => s.attempts[0].result_source || s.refunds.length || paid(s), 120_000, 'late result');
    step('after (t+0)', short(s));
    await sleep(60_000); s = await snapshot(c.orderId); step('after (t+60s)', short(s)); out.snapshot = s;
  },
  async 'lost-ipn'() { // run with the tunnel stopped; pays at VNPay, nothing reaches us. args: [holdTtlSeconds] [capacity]
    const ev = await createEvent({ holdTtlSeconds: Number(args[0] ?? 0) || undefined, capacity: Number(args[1] ?? 10) });
    const auth = await buyer(); const order = await createOrder(ev, auth, 2); const p = await pay(order.orderId, auth);
    out.eventIds = [ev.eventId]; out.orderIds = [order.orderId]; out.ctx = { ...ev, orderId: order.orderId };
    step('order created', { ...ev, orderId: order.orderId, expiresAt: p.body.expiresAt, txnRef: txnRef(p.body.payUrl) });
    const file = `${OUT}/raw-return-${order.orderId}.txt`; // local only, never committed or printed
    step('vnpay (tunnel down)', await vnpay(p.body.payUrl, 'pay', 's6-' + order.orderId.slice(0, 8), { returnTimeoutMs: 30_000, rawReturnFile: file }));
    const s = await snapshot(order.orderId); step('right after payment', short(s)); out.snapshot = s;
  },
  async deliver() { // deliver the saved VNPay-signed return parameters to our IPN, as VNPay's delayed IPN would (args[0] = orderId)
    const raw = readFileSync(`${OUT}/raw-return-${args[0]}.txt`, 'utf8').trim();
    const qs = raw.slice(raw.indexOf('?') + 1);
    step('before', short(await snapshot(args[0])));
    const r = await call(PUBLIC, 'GET', '/v1/payments/vnpay/ipn?' + qs); step('IPN answer', r.text);
    const s = await waitFor(args[0], (s) => s.refunds.every((r) => !['APPROVED', 'PROCESSING'].includes(r.status)), 120_000, 'refunds settled');
    step('after', short(s)); out.snapshot = s;
  },
  async block() { // another buyer holds args[2] tickets of show args[0] / ticket type args[1] (makes a late reacquire fail)
    const auth = await buyer(); const o = await createOrder({ showId: args[0], ticketTypeId: args[1] }, auth, Number(args[2] ?? 2));
    out.orderIds = [o.orderId]; step('blocker order', { orderId: o.orderId });
  },
  async callbacks() { // replay / forge IPNs for a PAID order paid by VNPay (args[0] = orderId)
    const orderId = args[0]; const s0 = await snapshot(orderId);
    const a = s0.attempts.find((a) => a.status === 'SUCCEEDED'); if (!a) throw new Error('no SUCCEEDED attempt');
    const [cb] = await q(`SELECT payload FROM payment_callback_log WHERE provider_ref = $1 AND channel = 'IPN' AND signature_valid ORDER BY received_at LIMIT 1`, [a.provider_ref]);
    const orig = cb.payload; const ipn = (qs) => call(PUBLIC, 'GET', '/v1/payments/vnpay/ipn?' + qs);
    const exact = Object.entries(orig).map(([k, v]) => encodeURIComponent(k) + '=' + encodeURIComponent(v)).join('&');
    step('before', short(s0));
    for (let i = 1; i <= 5; i++) step(`replay ${i}`, (await ipn(exact)).text);
    const tampered = { ...orig, vnp_Amount: String(Number(orig.vnp_Amount) / 2) };
    step('tampered amount, old hash', (await ipn(Object.entries(tampered).map(([k, v]) => encodeURIComponent(k) + '=' + encodeURIComponent(v)).join('&'))).text);
    const { vnp_SecureHash, ...base } = orig;
    step('valid signature, unknown TxnRef', (await ipn(signedQuery({ ...base, vnp_TxnRef: 'UNKNOWNREF' + Date.now() }))).text);
    // amount mismatch: a PENDING attempt of a fresh order, signed with the right key but the wrong amount
    const c = await newOrder();
    const ref = txnRef(c.payUrl);
    const forged = { ...base, vnp_TxnRef: ref, vnp_Amount: String(Number(new URL(c.payUrl).searchParams.get('vnp_Amount')) + 100000), vnp_TransactionNo: '99' + Date.now().toString().slice(-8) };
    step('valid signature, wrong amount', (await ipn(signedQuery(forged))).text);
    const s1 = await snapshot(orderId); step('replayed order after', short(s1));
    const s2 = await snapshot(c.orderId); step('mismatch order after', short(s2));
    const noHash = { ...base }; step('no hash at all', (await ipn(Object.entries(noHash).map(([k, v]) => encodeURIComponent(k) + '=' + encodeURIComponent(v)).join('&'))).text);
    out.snapshot = { replayed: s1, mismatch: s2 };
  },
  async double() { // order paid by MOCK first, then the VNPay attempt is paid too → DUPLICATE_PAYMENT + VNPay refund
    const c = await newOrder();
    const m = await pay(c.orderId, c.auth, 'MOCK'); step('second attempt (MOCK)', { status: m.status, attemptId: m.body?.attemptId, payUrl: m.body?.payUrl?.split('?')[0] });
    const v2 = await pay(c.orderId, c.auth, 'VNPAY'); step('third request VNPAY (same method again)', { status: v2.status, attemptId: v2.body?.attemptId, sameTxnRef: v2.body?.payUrl ? txnRef(v2.body.payUrl) === txnRef(c.payUrl) : null });
    // pay the mock attempt through its own page form (browser=1 posts to the IPN)
    const { chromium } = await import('@playwright/test'); const b = await chromium.launch(); const pg = await b.newPage();
    const mu = new URL(m.body.payUrl, EDGE); await pg.goto(EDGE + mu.pathname + mu.search); await pg.waitForTimeout(1500);
    await pg.screenshot({ path: `${OUT}/s8-mock.png`, fullPage: true });
    const btn = pg.locator('button:has-text("Thanh toán thành công"), button:has-text("Success"), button[value="SUCCESS"], button').first();
    step('mock page buttons', await pg.locator('button').allInnerTexts()); await btn.click(); await pg.waitForTimeout(3000); await b.close();
    let s = await waitFor(c.orderId, paid, 60_000, 'PAID by MOCK'); step('after mock pay', short(s));
    step('vnpay pay the other attempt', await vnpay(c.payUrl, 'pay', 's8'));
    s = await waitFor(c.orderId, (s) => s.refunds.length && !['APPROVED', 'PROCESSING'].includes(s.refunds[0].status), 120_000, 'refund settled');
    step('after vnpay pay', short(s)); out.snapshot = s;
  },
  async 'refund-show'() { // a VNPay-PAID order, then the show is cancelled from the backoffice
    const c = await newOrder();
    step('vnpay', await vnpay(c.payUrl, 'pay', 's9'));
    let s = await waitFor(c.orderId, (s) => paid(s) && s.tickets.length, 90_000, 'PAID'); step('paid', short(s));
    const r = await call((await import('./lib.mjs')).ADMIN, 'POST', `/v1/admin/shows/${c.showId}/cancel`, { body: { reason: '[TEST-PAY] VNPay refund test' }, headers: { 'x-dev-staff': process.env.DEV_STAFF ?? '00000000-0000-4000-8000-0000000000e2' } });
    step('cancel show', { status: r.status, body: r.body });
    s = await waitFor(c.orderId, (s) => s.refunds.length && !['APPROVED', 'PROCESSING'].includes(s.refunds[0].status), 180_000, 'refund settled');
    step('after cancel', short(s)); out.snapshot = s;
  },
  async snapshot() { const s = await snapshot(args[0]); step('snapshot', short(s)); out.snapshot = s; },
  async invariants() { // M1–M3 of e2e/scale/scale.spec.ts, scoped to the given shows
    const shows = args;
    const m = await q(`SELECT 'M1' inv, o.id::text ref FROM orders o WHERE o.show_id = ANY($1::uuid[]) AND o.status IN ('PAID','FULFILLED','PARTIALLY_REFUNDED','REFUNDED')
        AND NOT EXISTS (SELECT 1 FROM payment_attempt a WHERE a.id = o.paid_attempt_id AND a.status = 'SUCCEEDED')
      UNION ALL SELECT 'M2', a.id::text FROM payment_attempt a JOIN orders o ON o.id = a.order_id WHERE o.show_id = ANY($1::uuid[]) AND a.status = 'SUCCEEDED'
        AND a.id IS DISTINCT FROM o.paid_attempt_id AND NOT EXISTS (SELECT 1 FROM refund r WHERE r.payment_attempt_id = a.id)
      UNION ALL SELECT 'M3', a.id::text FROM payment_attempt a JOIN orders o ON o.id = a.order_id WHERE o.show_id = ANY($1::uuid[]) AND a.status = 'SUCCEEDED'
        AND o.status IN ('PENDING_PAYMENT','EXPIRED','CANCELLED') AND NOT EXISTS (SELECT 1 FROM refund r WHERE r.payment_attempt_id = a.id AND r.status <> 'REJECTED')`, [shows]);
    step('M1-M3 violations', m);
  },
};

try {
  if (!scenarios[scenario]) throw new Error('unknown scenario ' + scenario);
  if (!env().VNPAY_HASH_SECRET && ['callbacks'].includes(scenario)) throw new Error('VNPAY_HASH_SECRET not set (VNPAY_ENV_FILE=.env)');
  await scenarios[scenario]();
} catch (e) { step('ERROR', String(e.stack ?? e).slice(0, 800)); process.exitCode = 1; }
finally { out.endedAt = new Date().toISOString(); save(); await closeDb(); }
