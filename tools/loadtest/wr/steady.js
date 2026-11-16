// wr-steady (§12.2): N waiters poll GET /wr/v1/status every 3 s through the CDN (here: nginx cache).
// Pass: origin < 50 req/s (live().statusOriginRps, sampled every 1 s); oldest data ≤ 3 s.
// Staging: 200 000 VU. Local default: 10 000 VU (1/20).
//
// VU profile: each VU is one customer. It joins once while VUs ramp up (RAMP, default 60 s), then polls
// /status every 3 s ± 20 % for DURATION. The session is ACTIVE (rate 70) the whole time.
import { sleep } from 'k6';
import exec from 'k6/execution';
import {
  COMMON_OPTIONS, customer, endSession, envNum, env, freshSession, jitter, join, monitorLoop, status, unexpected,
} from './common.js';

const VUS = envNum('VUS', 10000);
const RAMP_S = envNum('RAMP_S', 60);
const DURATION_S = envNum('DURATION_S', envNum('DURATION', 180));
const POLL_S = 3;
const TOTAL_S = RAMP_S + DURATION_S;

export const options = {
  ...COMMON_OPTIONS,
  scenarios: {
    waiters: {
      executor: 'ramping-vus', exec: 'waiter', startVUs: 0,
      stages: [{ duration: `${RAMP_S}s`, target: VUS }, { duration: `${DURATION_S}s`, target: VUS }],
      gracefulRampDown: '5s', gracefulStop: '10s',
    },
    monitor: { executor: 'constant-vus', exec: 'monitor', vus: 1, duration: `${TOTAL_S}s`, gracefulStop: '5s' },
  },
  thresholds: {
    // §12.2: origin < 50 req/s (10 s averages from /live)
    wr_live_status_origin_rps: ['max<50'],
    // §12.2: oldest data ≤ 3 s
    wr_status_age_ms: ['max<=3000'],
    'http_req_failed{name:status}': ['rate<0.001'],
    wr_5xx: ['rate<0.001'],
  },
};

export function setup() {
  return freshSession('ACTIVE', { rate: envNum('RATE', 70) });
}

export function waiter() {
  const c = customer(exec.vu.idInTest - 1);
  if (!c) { sleep(POLL_S); return; }
  // first iteration of this VU: join, spread over a poll interval
  if (exec.vu.iterationInScenario === 0) {
    sleep(Math.random() * POLL_S);
    const j = join(c);
    if (!j.body && j.res.status !== 429) unexpected.add(1, { where: 'join', status: String(j.res.status) });
  }
  status();
  sleep(jitter(POLL_S, 0.2));
}

export function monitor(data) {
  monitorLoop(data.sid, Date.now() + TOTAL_S * 1000);
}

export function teardown(data) {
  endSession(data);
}
