// wr-ccu (demo): N concurrent buyers against the dev stack (`pnpm dev`). Each VU is one buyer: joins
// during RAMP_S, waits in line polling /status, redeems when called, then creates a demo order.
// The session is left running at the end so the waiting page can be watched (KEEP=0 ends it).
import { sleep } from 'k6';
import exec from 'k6/execution';
import { Counter, Trend } from 'k6/metrics';
import { COMMON_OPTIONS, createOrder, customer, endSession, env, envNum, freshSession, waitAndRedeem } from './common.js';

const VUS = envNum('VUS', 1000);
const RAMP_S = envNum('RAMP_S', 30);
const outcomes = new Counter('ccu_outcome');
const waitS = new Trend('ccu_wait_s');

export const options = {
  ...COMMON_OPTIONS,
  scenarios: {
    buyers: { executor: 'per-vu-iterations', vus: VUS, iterations: 1, maxDuration: env('MAX_DURATION', '15m'), gracefulStop: '10s' },
  },
};

export function setup() {
  return freshSession('ACTIVE', { rate: envNum('RATE', 10) });
}

export function buyer() {}

export default function () {
  sleep(Math.random() * RAMP_S);
  const c = customer(exec.vu.idInTest - 1);
  if (!c) return;
  const t0 = Date.now();
  const r = waitAndRedeem(c, { maxWaitS: 900 });
  if (r.admission) {
    waitS.add((Date.now() - t0) / 1000);
    const o = createOrder(c, r.admission, 'real');
    outcomes.add(1, { outcome: o.status === 201 || o.status === 200 ? 'order_ok' : `order_${o.status}` });
  } else {
    outcomes.add(1, { outcome: r.outcome });
  }
  sleep(5);
}

export function teardown(data) {
  if (env('KEEP', '1') === '0') endSession(data);
}
