// Pre-queue join storm on one [TEST-WR] queue: N distinct customers each POST /wr/v1/join once, at RATE joins/s
// (constant arrival rate, so a slow server builds up in-flight requests the way real browsers do).
// Env: Q, N (customers, default tokens.length), RATE (joins/s, default 300), MAXVU (default 3000)
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';
import { customer, join, num, parse, tokens, SUMMARY_STATS } from './lib.js';

const N = Math.min(num('N', tokens.length), tokens.length - num('TOKEN_OFFSET', 0));
const RATE = num('RATE', 300);
const joinedPre = new Counter('wrs_joined_pre');

export const options = {
  summaryTrendStats: SUMMARY_STATS,
  scenarios: {
    joiners: {
      executor: 'constant-arrival-rate', exec: 'joiner', rate: RATE, timeUnit: '1s',
      duration: `${Math.ceil(N / RATE)}s`, preAllocatedVUs: Math.min(RATE * 2, 2000), maxVUs: num('MAXVU', 3000), gracefulStop: '60s',
    },
  },
};

export function joiner() {
  const i = exec.scenario.iterationInTest;
  if (i >= N) return;
  const c = customer(i);
  if (!c) return;
  const r = join(c);
  const b = r.status === 200 ? parse(r) : null;
  if (b && b.status === 'PRE') joinedPre.add(1);
}
