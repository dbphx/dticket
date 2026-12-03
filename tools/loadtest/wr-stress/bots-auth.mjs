// Bot attacks on the admission path, one by one, against a [TEST-WR] event whose queue is ACTIVE (prep.mjs create
// --state=ACTIVE). Prints one line per attack: what was sent → HTTP status + error code, and PASS when the system
// refused it the way it should (FAIL = the attack got through). Node 20+, no dependencies.
//   node bots-auth.mjs <prep.json line>     (env BASE=http://127.0.0.1:8080, FACADE=http://127.0.0.1:4020)
// Attacks: redeem before being called; order without / with forged / alg:none / other-queue / another user's /
// released / expired admission; one admission shared by two accounts; admission reused after the purchase (inside
// the order.paid → rv:{jti} window and after it); hold abuse (create/cancel past the hold budget).
import { generateKeyPairSync, randomBytes, randomUUID, sign } from 'node:crypto';

const ev = JSON.parse(process.argv[2]);
const BASE = process.env.BASE ?? 'http://127.0.0.1:8080';
const FACADE = process.env.FACADE ?? 'http://127.0.0.1:4020';
const OTHER = process.env.OTHER_ADMISSION ?? ''; // an admission of ANOTHER queue (other event), optional
const EXPIRED = process.env.EXPIRED_ADMISSION ?? ''; // an admission past its exp (from a session with admissionTtlS=60)
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const results = [];

async function http(method, path, { token, body, headers = {}, base = BASE } = {}) {
  const h = { ...headers };
  if (token) h.authorization = `Bearer ${token}`;
  if (body !== undefined) h['content-type'] = 'application/json';
  const r = await fetch(`${base}${path}`, { method, headers: h, body: body === undefined ? undefined : JSON.stringify(body), redirect: 'manual' });
  const text = await r.text();
  let j = null;
  try {
    j = JSON.parse(text);
  } catch {}
  return { status: r.status, j, text };
}
const codeOf = (r) => r.j?.error?.code ?? '';

async function mint() {
  for (;;) {
    const c = randomUUID();
    const r = await http('POST', '/dev/token', { base: FACADE, body: { customerId: c, phoneVerified: true } });
    if (r.status === 200) return { c, t: r.j.accessToken };
  }
}
const q = `?q=${ev.qid}`;
const join = (u) => http('POST', `/wr/v1/join${q}`, { token: u.t, body: { turnstileToken: 'pass' } });
const redeem = (u, ticket) => http('POST', `/wr/v1/redeem${q}`, { token: u.t, body: { ticket } });
const status = () => http('GET', `/wr/v1/status${q}`);
const order = (u, adm, extra = {}) => http('POST', '/v1/me/orders', {
  token: u.t, body: { showId: ev.showId, items: [{ ticketTypeId: ev.ttId, qty: 1 }] },
  headers: { 'idempotency-key': `bot-${randomUUID()}`, ...(adm ? { 'x-admission-token': adm } : {}), ...extra },
});
const cancel = (u, id) => http('POST', `/v1/me/orders/${id}/cancel`, { token: u.t, headers: { 'idempotency-key': `bot-${randomUUID()}` } });

/** MOCK payment (as tools/loadtest/journey pay()): attempt → mock page form → IPN. */
async function pay(u, orderId) {
  const a = await http('POST', `/v1/me/orders/${orderId}/payments`, { token: u.t, body: { method: 'MOCK' }, headers: { 'idempotency-key': `bot-${randomUUID()}` } });
  if (a.status !== 200) return `attempt ${a.status} ${codeOf(a)}`;
  const page = await fetch(`${BASE}${a.j.payUrl.replace(/^https?:\/\/[^/]+/, '')}`).then((r) => r.text());
  const forms = [...page.matchAll(/<form[^>]*>([\s\S]*?)<\/form>/g)].map((m) => m[1]).filter((f) => /class="pay"/.test(f));
  if (!forms.length) return 'no pay form';
  const fields = new URLSearchParams();
  for (const m of forms[0].matchAll(/<input type="hidden" name="([^"]+)" value="([^"]*)">/g)) {
    if (m[1] === 'browser') continue;
    fields.set(m[1], m[2].replace(/&amp;/g, '&').replace(/&#34;/g, '"').replace(/&#39;/g, "'").replace(/&lt;/g, '<').replace(/&gt;/g, '>'));
  }
  const r = await fetch(`${BASE}/v1/payments/mock/ipn`, { method: 'POST', body: fields });
  return r.status === 200 ? 'PAID' : `ipn ${r.status}`;
}

/** join, wait until called, redeem → { ticket, seq, admission } */
async function admit(u) {
  const j = await join(u);
  if (j.status !== 200) throw new Error(`join ${j.status} ${j.text}`);
  let { ticket, seq } = j.j;
  for (let i = 0; i < 600; i++) {
    const s = await status();
    if (s.j && s.j.serving >= seq) {
      const r = await redeem(u, ticket);
      if (r.status === 200) return { ticket, seq, admission: r.j.admission };
      if (codeOf(r) === 'WR_TICKET_STALE') ticket = r.j.error.details.ticket;
      await sleep(r.j?.error?.details?.retryAfterMs ?? 500);
      continue;
    }
    await sleep(500);
  }
  throw new Error('never called');
}

function record(attack, r, expectRefused, layer, extra = '') {
  const refused = r.status >= 400;
  const ok = expectRefused ? refused : !refused;
  results.push({ attack, status: r.status, code: codeOf(r), verdict: ok ? 'PASS' : 'FAIL', layer, extra });
  console.log(`${ok ? 'PASS' : 'FAIL'} | ${attack} → ${r.status} ${codeOf(r)} ${extra}`);
}

function b64u(x) {
  return Buffer.from(typeof x === 'string' ? x : JSON.stringify(x)).toString('base64url');
}

// ---------------------------------------------------------------------------------------------------------------
const [victim, bot, bot2, late, holder] = [await mint(), await mint(), await mint(), await mint(), await mint()];

// 1. order without any admission while the gate is on
record('order, no admission', await order(bot, null), true, 'guard');

// 2. forged admissions
const forgedClaims = { aud: 'dticket-api', ep: ev.epoch, exp: Math.floor(Date.now() / 1000) + 600, iat: Math.floor(Date.now() / 1000), iss: 'dticket-wr', jti: randomUUID(), qid: ev.qid, seq: 1, sub: bot.c };
const { privateKey } = generateKeyPairSync('ed25519');
const hdr = b64u({ alg: 'EdDSA', kid: 'wra-dev-1', typ: 'JWT' });
const body = b64u(forgedClaims);
const forged = `${hdr}.${body}.${sign(null, Buffer.from(`${hdr}.${body}`), privateKey).toString('base64url')}`;
record('order, admission signed by attacker key (real kid)', await order(bot, forged), true, 'guard verify');
record('order, alg:none admission', await order(bot, `${b64u({ alg: 'none', typ: 'JWT' })}.${body}.`), true, 'guard verify');
record('order, random garbage admission', await order(bot, randomBytes(64).toString('base64url')), true, 'guard verify');

// 3. redeem before being called: a fresh joiner far behind serving (fill the line first)
// LATE_Q: a long queue (e.g. the 1e5 storm queue) so the fresh joiner is far behind serving
const lq = `?q=${process.env.LATE_Q || ev.qid}`;
const lj = await http('POST', `/wr/v1/join${lq}`, { token: late.t, body: { turnstileToken: 'pass' } });
const st = await http('GET', `/wr/v1/status${lq}`);
const forgedTicket = lj.j.ticket.replace(/.$/, (ch) => (ch === 'A' ? 'B' : 'A'));
const lredeem = (u, ticket) => http('POST', `/wr/v1/redeem${lq}`, { token: u.t, body: { ticket } });
record('redeem with a tampered ticket', await lredeem(late, forgedTicket), true, 'queue-http ticket HMAC');
if (lj.j.seq > st.j.serving) {
  const spam = [];
  for (let i = 0; i < 50; i++) spam.push((await lredeem(late, lj.j.ticket)).status);
  const r = await lredeem(late, lj.j.ticket);
  record(`redeem before called (seq ${lj.j.seq} > serving ${st.j.serving}), after 50 back-to-back redeems [${[...new Set(spam)]}]`, r, true, 'redeem.lua');
} else console.log(`(skip) redeem-before-called: line too short (seq ${lj.j.seq} <= serving ${st.j.serving})`);
record("redeem with ANOTHER account's ticket", await lredeem(bot2, lj.j.ticket), true, 'queue-http ticket cid');

// 4. legit admission of the victim, then abuse it
const va = await admit(victim);
console.log(`victim admitted seq=${va.seq}`);
record("order with another user's admission (bot uses victim's)", await order(bot, va.admission), true, 'guard sub');
if (OTHER) record('order with an admission of another queue (other event)', await order(victim, OTHER), true, 'guard qid');
if (EXPIRED) record('order with an expired admission', await order(victim, EXPIRED), true, 'guard exp');

// 5. one admission, two accounts at once (shared token): only the owner may use it
const [o1, o2] = await Promise.all([order(victim, va.admission), order(bot2, va.admission)]);
record('shared admission: owner order', o1, false, 'guard');
record('shared admission: second account, same token', o2, true, 'guard sub');

// 6. reuse after purchase: pay the owner's order, then at once a second order with the same admission
const paid = o1.status === 201 ? await pay(victim, o1.j.orderId) : 'no order';
const t0 = Date.now();
const again = await order(victim, va.admission);
record(`reuse admission right after PAID (${Date.now() - t0} ms after IPN; pay=${paid})`, again, true, 'guard rv:{jti} (order.paid consumer)');
let again2Paid = '';
if (again.status === 201) {
  again2Paid = await pay(victim, again.j.orderId);
  console.log(`   second order with the same admission: ${again.j.orderId} → ${again2Paid}`);
}
await sleep(3000);
record('reuse admission 3 s after PAID', await order(victim, va.admission), true, 'guard rv:{jti}');

// 6b. the same, but the bot waits out the 3 s hold spacing before paying (a human pays slower anyway), then
// fires orders with the paid admission every 100 ms during the order.paid → rv:{jti} window
const ra = await admit(bot2);
const r1 = await order(bot2, ra.admission);
let raceWins = [];
if (r1.status === 201) {
  await sleep(3200);
  const p1 = await pay(bot2, r1.j.orderId);
  const tp = Date.now();
  const tries = [];
  for (let i = 0; i < 25; i++) {
    const o = await order(bot2, ra.admission);
    tries.push(`${Date.now() - tp}ms:${o.status}${codeOf(o) ? `:${codeOf(o)}` : ''}`);
    if (o.status === 201) {
      raceWins.push({ orderId: o.j.orderId, pay: await pay(bot2, o.j.orderId), afterMs: Date.now() - tp });
      break;
    }
    if (codeOf(o) === 'ADMISSION_INVALID') break;
    await sleep(100);
  }
  console.log(`   reuse race after PAID (pay=${p1}): ${tries.join(' ')}`);
  results.push({ attack: 'reuse paid admission inside the order.paid→rv window (after 3 s spacing)', status: tries.at(-1), verdict: raceWins.length ? 'FAIL' : 'PASS', layer: 'guard rv:{jti} (Kafka order.paid consumer, async)', extra: JSON.stringify(raceWins) });
  console.log(`${raceWins.length ? 'FAIL' : 'PASS'} | reuse paid admission inside the order.paid→rv window → ${JSON.stringify(raceWins)}`);
}

// 7. release then reuse
const ha = await admit(holder);
await http('POST', `/wr/v1/release${q}`, { token: holder.t });
record('order with a released admission', await order(holder, ha.admission), true, 'guard rv:{jti}');

// 8. hold abuse: create + cancel with one admission past the hold budget
const hb = await admit(bot);
const codes = [];
for (let i = 0; i < 10; i++) {
  const o = await order(bot, hb.admission);
  codes.push(`${o.status}${codeOf(o) ? `:${codeOf(o)}` : ''}`);
  if (o.status === 201) await cancel(bot, o.j.orderId);
}
console.log(`hold abuse (10 create+cancel with one admission): ${codes.join(' ')}`);
const firstRefusal = codes.findIndex((c) => !c.startsWith('201'));
results.push({ attack: 'hold abuse 10× create/cancel', status: codes.join(' '), verdict: firstRefusal >= 0 && firstRefusal <= 6 ? 'PASS' : 'FAIL', layer: 'guard valve 2 (hold budget / holdRate)' });

console.log(JSON.stringify({ results, accounts: { victim: victim.c, bot: bot.c, bot2: bot2.c, late: late.c, holder: holder.c }, secondOrder: again.j?.orderId ?? null, secondOrderPay: again2Paid }));
