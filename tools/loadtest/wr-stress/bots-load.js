// Bots and real buyers on one ACTIVE [TEST-WR] queue at the same time (B2 + B6).
//   real      REAL VUs, one fresh customer per iteration: join → poll /status every 3 s → redeem when called
//             (honouring retryAfterMs) → order → cancel → release. Measures what real buyers get.
//   spammers  SPAM VUs, each one bot account (tokens after the real ones): joins once, then loops without any
//             pause (SPAM_SLEEP_MS, default 0) over POST /join, GET /me, POST /redeem (its own ticket, before being
//             called), GET /status?q=<random uuid> (edge-cache bust) and POST /v1/me/orders without admission.
// Run once with SPAM=0 (baseline) and once with SPAM>0; compare real buyers' latency / outcomes and server cost.
// Env: Q, SHOW_ID, TT_ID, REAL (200), SPAM (0), DUR (120), SPAM_SLEEP_MS (0)
import http from 'k6/http';
import { sleep } from 'k6';
import exec from 'k6/execution';
import { Counter, Trend } from 'k6/metrics';
import { BASE, cancel, code, customer, jitter, join, me, num, order, parse, redeem, release, status, tokens, SUMMARY_STATS } from './lib.js';

const REAL = num('REAL', 200);
const SPAM = num('SPAM', 0);
const DUR = num('DUR', 120);
const SPAM_SLEEP = num('SPAM_SLEEP_MS', 0) / 1000;
const outcome = new Counter('wrs_outcome');
const realWait = new Trend('wrs_real_join_to_admission_ms', true);
const BOT_BASE = tokens.length - num("TOKEN_OFFSET", 0) - SPAM; // bots use the last SPAM tokens (customer() adds TOKEN_OFFSET)

export const options = {
  summaryTrendStats: SUMMARY_STATS,
  scenarios: {
    real: { executor: 'constant-vus', exec: 'real', vus: REAL, duration: `${DUR}s`, gracefulStop: '30s' },
    ...(SPAM > 0 ? { spammers: { executor: 'constant-vus', exec: 'spammer', vus: SPAM, duration: `${DUR}s`, gracefulStop: '10s' } } : {}),
  },
};

export function real() {
  const i = exec.scenario.iterationInTest;
  if (i >= BOT_BASE) {
    sleep(5);
    return;
  }
  const c = customer(i);
  const t0 = Date.now();
  const j = join(c);
  if (j.status !== 200) return outcome.add(1, { kind: `real_join_${j.status}_${code(j)}` });
  let { ticket, seq } = parse(j);
  const deadline = Date.now() + 300_000;
  while (Date.now() < deadline) {
    const s = status();
    if (s && s.serving >= seq) {
      const r = redeem(c, ticket);
      if (r.status === 200) {
        realWait.add(Date.now() - t0);
        const o = order(c, parse(r).admission);
        if (o.status === 201) {
          outcome.add(1, { kind: 'real_order_201' });
          sleep(1);
          cancel(c, parse(o).orderId);
        } else outcome.add(1, { kind: `real_order_${o.status}_${code(o)}` });
        release(c);
        return;
      }
      const b = parse(r);
      if (r.status === 429) {
        sleep(((b && b.error && b.error.details && b.error.details.retryAfterMs) || 1000) / 1000);
        continue;
      }
      if (code(r) === 'WR_TICKET_STALE') {
        ticket = b.error.details.ticket;
        continue;
      }
      if (r.status >= 500) {
        sleep(jitter(2));
        continue;
      }
      if (code(r) !== 'WR_NOT_YET') return outcome.add(1, { kind: `real_redeem_${r.status}_${code(r)}` });
    }
    sleep(jitter(3, 0.2));
  }
  outcome.add(1, { kind: 'real_timeout' });
}

const uuid4 = () => 'xxxxxxxx-xxxx-4xxx-8xxx-xxxxxxxxxxxx'.replace(/x/g, () => ((Math.random() * 16) | 0).toString(16));
let botTicket = null;
export function spammer() {
  const c = customer(BOT_BASE + ((exec.vu.idInTest - 1) % SPAM));
  if (!botTicket) {
    const j = join(c, {}, { 'x-device-hash': 'bot-device-1' });
    if (j.status === 200) botTicket = parse(j).ticket;
  }
  join(c, {}, { 'x-device-hash': 'bot-device-1' }); // ignores 429 + Retry-After
  me(c, botTicket);
  // a bot cannot solve the Turnstile challenge (GO-API-124 F7): dev's failing token
  if (botTicket) {
    const r = redeem(c, botTicket, { turnstileToken: 'fail' }); // before being called, then when called
    outcome.add(1, { kind: `bot_redeem_${r.status}_${code(r)}` });
  }
  const r = http.get(`${BASE}/wr/v1/status?q=${uuid4()}`, { tags: { name: 'status_bust' }, timeout: '30s' });
  outcome.add(1, { kind: `bust_${r.status}_${r.headers['X-Cache-Status'] || ''}` });
  order(c, null, { route: 'order_noadm' });
  if (SPAM_SLEEP > 0) sleep(SPAM_SLEEP);
}
