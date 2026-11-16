// wr-redeem-spike (§12.2): admin changes `rate` 70 → 300 → 70 while the room is ACTIVE.
// Pass: admissions per second track rate × brakeFactor within ±5 %.
//   - k6: the `monitor` VU samples /live once per second (at x.95 s, so the 10 s window is almost whole)
//     and records |redeemsPerSec − effectiveRate| / effectiveRate for samples ≥ SETTLE_S after a rate
//     change (wr_admission_rate_err_pct).
//   - analyze.mjs: the same from PostgreSQL (waiting_room_admission.redeemed_at per second, 10 s windows).
// Staging and local use the same rates (the criterion is about valve 1, not N).
//
// VU profile: VUS (default 5 000) constant VUs; one iteration = one customer: join, poll /status every
// 3 s, redeem once called (honouring retryAfterMs on 429), done. Little's law: ~VUS/rate s in the queue.
// Phases: WARM_S (30) + PHASE_S (45) at 70, PHASE_S at 300, PHASE_S at 70. maxActive is set to 100 000
// so the active cap (rate × 300) never stops the stepper in the last phase.
import { sleep } from 'k6';
import exec from 'k6/execution';
import { Trend } from 'k6/metrics';
import {
  COMMON_OPTIONS, customer, endSession, envNum, freshSession, monitorLoop, patch, waitAndRedeem,
} from './common.js';

const VUS = envNum('VUS', 5000);
const WARM = envNum('WARM_S', 30);
const PHASE = envNum('PHASE_S', 45);
const LOW = envNum('RATE', 70);
const HIGH = envNum('RATE_HIGH', 300);
const SETTLE = envNum('SETTLE_S', 15);
const TOTAL = WARM + 3 * PHASE;
const T_HIGH = WARM + PHASE;
const T_LOW = WARM + 2 * PHASE;

const rateErr = new Trend('wr_admission_rate_err_pct');
const redeemOutcome = new Trend('wr_customer_wait_s');

export const options = {
  ...COMMON_OPTIONS,
  scenarios: {
    customers: {
      executor: 'constant-vus', exec: 'customers', vus: VUS, duration: `${TOTAL}s`, gracefulStop: '5s',
    },
    driver: { executor: 'per-vu-iterations', exec: 'driver', vus: 1, iterations: 1, maxDuration: `${TOTAL + 10}s` },
    monitor: { executor: 'constant-vus', exec: 'monitor', vus: 1, duration: `${TOTAL}s`, gracefulStop: '5s' },
  },
  thresholds: {
    wr_admission_rate_err_pct: ['max<=5'],
    wr_5xx: ['rate<0.001'],
  },
};

export function setup() {
  return freshSession('ACTIVE', { rate: LOW, maxActive: 100000 });
}

export function customers() {
  const c = customer(exec.scenario.iterationInTest);
  if (!c) { sleep(5); return; }
  const t0 = Date.now();
  const r = waitAndRedeem(c, { pollS: 3, maxWaitS: TOTAL });
  if (r.admission) redeemOutcome.add((Date.now() - t0) / 1000);
}

export function driver(data) {
  const t0 = Date.now();
  console.log(`WR_PHASE rate=${LOW} at=${t0}`);
  sleep(T_HIGH);
  patch(data.sid, { rate: HIGH, confirm: true });
  console.log(`WR_PHASE rate=${HIGH} at=${Date.now()}`);
  sleep(Math.max(0, T_LOW - (Date.now() - t0) / 1000));
  patch(data.sid, { rate: LOW, confirm: true });
  console.log(`WR_PHASE rate=${LOW} at=${Date.now()}`);
  console.log(`WR_PHASE end at=${t0 + TOTAL * 1000}`);
}

export function monitor(data) {
  const t0 = Date.now();
  // sample at x.95 s of each wall-clock second
  sleep((1950 - (Date.now() % 1000)) / 1000);
  monitorLoop(data.sid, t0 + TOTAL * 1000, 1, (l) => {
    if (!l || !l.live) return;
    const el = (Date.now() - t0) / 1000;
    const settled = (el > WARM + SETTLE && el < T_HIGH) || (el > T_HIGH + SETTLE && el < T_LOW) || (el > T_LOW + SETTLE && el < TOTAL);
    if (settled && l.effectiveRate > 0) rateErr.add((100 * Math.abs(l.redeemsPerSec - l.effectiveRate)) / l.effectiveRate);
  });
}

export function teardown(data) {
  endSession(data);
}
