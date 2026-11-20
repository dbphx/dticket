// wr-brake (§12.2, §6.4): hold p95 rises to 600 ms. Pass: brakeFactor drops within ≤ 10 s and then
// recovers gradually (+0.1 per 30 s).
//
// Local deviation: the api's orders stand-in has no latency knob and there is no CloudWatch; the "hold p95" the brake reads
// comes from POST /internal/dev/health (the dev MetricsProvider, Redis-backed so the controller sees it).
// So this scenario injects the *measured* p95 = 600 ms through that route rather than real slowness on the
// hold path. It verifies the controller's reaction and the admission throttling, not the measurement.
//
// VU profile: VUS (default 2 000) customers flowing through join → wait → redeem at rate 70 (as in
// redeem-spike) so the effect on admissions is visible; `health` posts {holdP95Ms, pgCpu 20, api5xxPct 0}
// every 1 s: 120 ms normally, 600 ms from INJECT_AT_S (40) for INJECT_S (8) s; `monitor` samples /live
// every 1 s and records the reaction time and each recovery step.
import { sleep } from 'k6';
import exec from 'k6/execution';
import http from 'k6/http';
import { Counter, Trend } from 'k6/metrics';
import {
  COMMON_OPTIONS, customer, endSession, envNum, freshSession, monitorLoop, QUEUE, waitAndRedeem,
} from './common.js';

const VUS = envNum('VUS', 2000);
const DURATION = envNum('DURATION', 180);
const INJECT_AT = envNum('INJECT_AT_S', 40);
const INJECT_S = envNum('INJECT_S', 8);
const RATE = envNum('RATE', 70);

const reaction = new Trend('wr_brake_reaction_ms', true);
const recoverStep = new Trend('wr_brake_recover_step_s');
const recoverSteps = new Counter('wr_brake_recover_steps');
const minFactor = new Trend('wr_brake_min_factor');

export const options = {
  ...COMMON_OPTIONS,
  scenarios: {
    customers: { executor: 'constant-vus', exec: 'customers', vus: VUS, duration: `${DURATION}s`, gracefulStop: '5s' },
    health: { executor: 'per-vu-iterations', exec: 'health', vus: 1, iterations: 1, maxDuration: `${DURATION + 10}s` },
    monitor: { executor: 'per-vu-iterations', exec: 'monitor', vus: 1, iterations: 1, maxDuration: `${DURATION + 10}s` },
  },
  thresholds: {
    wr_brake_reaction_ms: ['max<=10000'],
    // at least one +0.1 recovery step observed, none faster than ~30 s (allowing the 5 s evaluation grid)
    wr_brake_recover_steps: ['count>=1'],
    wr_brake_recover_step_s: ['min>=25'],
    wr_5xx: ['rate<0.001'],
  },
};

export function setup() {
  // health first, so the controller never sees stale/missing health when the session starts
  postHealth(120);
  return freshSession('ACTIVE', { rate: RATE, maxActive: 100000, autoBrake: true });
}

function postHealth(p95) {
  const r = http.post(`${QUEUE}/internal/dev/health`, JSON.stringify({ holdP95Ms: p95, pgCpu: 20, api5xxPct: 0 }),
    { headers: { 'content-type': 'application/json' }, tags: { name: 'health' } });
  if (r.status !== 204) console.error(`health → ${r.status} ${r.body}`);
}

export function customers() {
  const c = customer(exec.scenario.iterationInTest);
  if (!c) { sleep(5); return; }
  waitAndRedeem(c, { pollS: 3, maxWaitS: DURATION });
}

export function health() {
  const t0 = Date.now();
  let logged = false;
  while (Date.now() - t0 < DURATION * 1000) {
    const el = (Date.now() - t0) / 1000;
    const inject = el >= INJECT_AT && el < INJECT_AT + INJECT_S;
    if (inject && !logged) { console.log(`WR_INJECT start=${Date.now()} for=${INJECT_S}s p95=600`); logged = true; }
    postHealth(inject ? 600 : 120);
    sleep(1 - ((Date.now() - t0) % 1000) / 1000);
  }
}

export function monitor(data) {
  const t0 = Date.now();
  let reacted = false;
  let last = null;
  let lastChange = null;
  let min = 1;
  monitorLoop(data.sid, t0 + DURATION * 1000, 1, (l) => {
    if (!l || !l.live) return;
    const el = Date.now() - t0;
    const f = l.brakeFactor;
    if (!reacted && el >= INJECT_AT * 1000 && f < 1) {
      reacted = true;
      reaction.add(el - INJECT_AT * 1000);
      console.log(`WR_BRAKE reacted after=${el - INJECT_AT * 1000}ms factor=${f} at=${Date.now()}`);
    }
    if (last !== null && f !== last) {
      if (f > last && lastChange !== null) { recoverStep.add((Date.now() - lastChange) / 1000); recoverSteps.add(1); }
      console.log(`WR_BRAKE factor ${last} -> ${f} at=${Date.now()} el=${el}`);
      lastChange = Date.now();
    }
    min = Math.min(min, f);
    last = f;
  });
  if (!reacted) reaction.add(DURATION * 1000);
  minFactor.add(min);
}

export function teardown(data) {
  endSession(data);
}
