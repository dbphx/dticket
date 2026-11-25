// wr-hold-abuse (§12.2): 5 % of the admitted customers are bots that call POST /v1/me/orders nonstop.
// Pass: successful order creations (201) per second ≤ holdRate; p95 order latency of real customers
// ≤ 300 ms.
//   - k6: monitor samples /live every 1 s (holdsPerSec, holdGlobal503PerSec: 10 s averages). Valve 2's
//     bucket holds up to holdRate tokens, so a 10 s window can legitimately carry holdRate × 11 holds:
//     threshold wr_live_holds_per_sec max ≤ holdRate × 1.1.
//   - analyze.mjs: 201s per wall-clock second from the k6 points and from Redis-independent counts.
//
// VU profile: VUS (default 3 000) constant VUs; one iteration = one customer: join, wait, redeem, then
//   - real (19 of 20): one order; 50 % of them a second one 3–6 s later (≈ 1.5 holds per admission,
//     05 §5.1). INVENTORY_BUSY (503) → retry after Retry-After (1 s), at most 5 times.
//   - bot (every 20th customer): POST /v1/me/orders every BOT_INTERVAL_MS (100) for BOT_S (30) seconds.
//     Since 07 §8.1 a bot also meets the per-customer limit (10 orders/min, then 429 RATE_LIMITED before the
//     guard): its burst is spent in about a second, then one try per 6 s; with the 3 s hold spacing it still
//     reaches about holdBudget (6) holds within BOT_S, so valve 2 sees a similar hold demand, from fewer requests.
// Session: rate RATE (100), holdRate HOLD_RATE (150), holdBudget 6. Real demand ≈ 1.5 × 95 + 6 × 5
// ≈ 172 holds/s > holdRate, so valve 2 has to clamp.
import { sleep } from 'k6';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';
import {
  COMMON_OPTIONS, createOrder, customer, endSession, envNum, errCode, freshSession, monitorLoop, unexpected, waitAndRedeem,
} from './common.js';

const VUS = envNum('VUS', 3000);
const DURATION = envNum('DURATION', 150);
const RATE = envNum('RATE', 100);
const HOLD_RATE = envNum('HOLD_RATE', 150);
const BOT_EVERY = envNum('BOT_EVERY', 20);
const BOT_S = envNum('BOT_S', 30);
const BOT_INTERVAL_MS = envNum('BOT_INTERVAL_MS', 100);

const orders = new Counter('wr_orders_created');
const realBusyGaveUp = new Counter('wr_real_order_gave_up');

export const options = {
  ...COMMON_OPTIONS,
  scenarios: {
    customers: { executor: 'constant-vus', exec: 'customers', vus: VUS, duration: `${DURATION}s`, gracefulStop: '35s' },
    monitor: { executor: 'constant-vus', exec: 'monitor', vus: 1, duration: `${DURATION + 30}s`, gracefulStop: '5s' },
  },
  thresholds: {
    wr_live_holds_per_sec: [`max<=${HOLD_RATE * 1.1}`],
    'http_req_duration{name:order,kind:real}': ['p(95)<=300'],
    wr_5xx: ['rate<0.001'],
  },
};

export function setup() {
  const s = freshSession('ACTIVE', { rate: RATE, holdRate: HOLD_RATE, holdBudget: 6, maxActive: 100000 });
  console.log(`WR_HOLD holdRate=${HOLD_RATE} rate=${RATE} botEvery=${BOT_EVERY}`);
  return s;
}

function realOrder(c, admission) {
  for (let i = 0; i < 6; i++) {
    const r = createOrder(c, admission, 'real');
    if (r.status === 201) { orders.add(1, { kind: 'real' }); return true; }
    if (r.status === 503 && errCode(r) === 'INVENTORY_BUSY') { sleep(1); continue; }
    unexpected.add(1, { where: 'real_order', status: String(r.status), code: String(errCode(r)) });
    return false;
  }
  realBusyGaveUp.add(1);
  return false;
}

export function customers() {
  const i = exec.scenario.iterationInTest;
  const c = customer(i);
  if (!c) { sleep(5); return; }
  const r = waitAndRedeem(c, { pollS: 3, maxWaitS: DURATION });
  if (!r.admission) return;
  if (i % BOT_EVERY === 0) {
    const until = Date.now() + BOT_S * 1000;
    while (Date.now() < until) {
      const o = createOrder(c, r.admission, 'bot');
      if (o.status === 201) orders.add(1, { kind: 'bot' });
      sleep(BOT_INTERVAL_MS / 1000);
    }
    return;
  }
  realOrder(c, r.admission);
  if (Math.random() < 0.5) {
    sleep(3 + Math.random() * 3);
    realOrder(c, r.admission);
  }
}

export function monitor(data) {
  monitorLoop(data.sid, Date.now() + (DURATION + 30) * 1000);
}

export function teardown(data) {
  endSession(data);
}
