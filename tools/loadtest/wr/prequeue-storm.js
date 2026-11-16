// wr-prequeue-storm (§12.2): N customers join during PREQUEUE; 70 % spread evenly over the first
// DURATION−30 s, 30 % in the last 30 s. Pass: join p95 ≤ 300 ms, 5xx < 0.1 %, PG batch lag < 2 s.
// Staging: 100 000 VU over 5 min. Local default: N = 5 000 (1/20) over DURATION = 120 s (compressed in
// time, so the arrival rate is 2.5× the 1/20-scaled staging rate).
//
// VU profile: ramping-arrival-rate, one iteration = one customer = one POST /wr/v1/join (Turnstile mock
// 'pass'). k6 allocates VUs as needed (preAllocated 200, max 2 000).
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';
import {
  COMMON_OPTIONS, customer, endSession, envNum, freshSession, join, monitorLoop, unexpected,
} from './common.js';

const N = envNum('VUS', 5000);
const D = envNum('DURATION', 120);
const LAST = 30;
const rateA = Math.max(1, Math.round((0.7 * N) / (D - LAST)));
const rateB = Math.max(1, Math.round((0.3 * N) / LAST));
const joinedPre = new Counter('wr_joined_pre');

export const options = {
  ...COMMON_OPTIONS,
  scenarios: {
    joiners: {
      executor: 'ramping-arrival-rate', exec: 'joiner', startRate: rateA, timeUnit: '1s',
      preAllocatedVUs: 200, maxVUs: 2000,
      stages: [
        { duration: `${D - LAST}s`, target: rateA },
        { duration: '1s', target: rateB },
        { duration: `${LAST - 1}s`, target: rateB },
      ],
      gracefulStop: '30s',
    },
    // PG batch lag (writerLagMs) and the counters, every 1 s; runs 15 s past the joins to see the tail flushed
    monitor: { executor: 'constant-vus', exec: 'monitor', vus: 1, duration: `${D + 15}s`, gracefulStop: '5s' },
  },
  thresholds: {
    'http_req_duration{name:join}': ['p(95)<=300'],
    wr_5xx: ['rate<0.001'],
    wr_live_writer_lag_ms: ['max<2000'],
  },
};

export function setup() {
  // opens in an hour: the whole run is PREQUEUE
  return freshSession('PREQUEUE', { rate: 70 });
}

export function joiner() {
  const c = customer(exec.scenario.iterationInTest);
  if (!c) return;
  const j = join(c);
  if (j.body && j.body.status === 'PRE') joinedPre.add(1);
  else if (!j.body) unexpected.add(1, { where: 'join', status: String(j.res.status) });
  else unexpected.add(1, { where: 'join', status: `200_${j.body.status}` });
}

export function monitor(data) {
  monitorLoop(data.sid, Date.now() + (D + 15) * 1000);
}

export function teardown(data) {
  console.log(`WR_STORM n=${N} d=${D} rateA=${rateA} rateB=${rateB}`);
  endSession(data);
}
