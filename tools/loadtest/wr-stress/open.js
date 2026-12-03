// Opening of a big pre-queue under CCU load. Three scenarios on one [TEST-WR] queue already in PREQUEUE with the
// pre-queue joiners of storm.js (tokens refreshed with gen-tokens.mjs --refresh):
//   pollers  GET /wr/v1/status at STATUS_RPS for DUR s (the waiting pages of the CCU; nginx caches 1 s)
//   opener   at OPEN_AT_S calls the admin `open` action (queue-http :3000 direct) and records how long until /live
//            says ACTIVE and every pre-queue member got a number
//   herd     from the opening on, ME_RPS GET /wr/v1/me for ME_S s over distinct customers (every page re-reads its
//            entry within 0–20 s of the gen change, spec 06 §7.1)
// Env: Q, SID, STATUS_RPS (2000), DUR (120), OPEN_AT_S (20), ME_RPS (1500), ME_S (40)
import http from 'k6/http';
import { sleep } from 'k6';
import exec from 'k6/execution';
import { Trend } from 'k6/metrics';
import { customer, env, me, num, status, SUMMARY_STATS } from './lib.js';

const SID = env('SID', '');
const QUEUE_ADMIN = env('QUEUE_ADMIN', 'http://host.docker.internal:3000');
const STATUS_RPS = num('STATUS_RPS', 2000);
const DUR = num('DUR', 120);
const OPEN_AT_S = num('OPEN_AT_S', 20);
const ME_RPS = num('ME_RPS', 1500);
const ME_S = num('ME_S', 40);
const openMs = new Trend('wrs_open_to_active_ms', true);
const assignedMs = new Trend('wrs_open_to_all_numbered_ms', true);

export const options = {
  summaryTrendStats: SUMMARY_STATS,
  scenarios: {
    pollers: {
      executor: 'constant-arrival-rate', exec: 'poll', rate: STATUS_RPS, timeUnit: '1s', duration: `${DUR}s`,
      preAllocatedVUs: 500, maxVUs: 4000,
    },
    opener: { executor: 'shared-iterations', exec: 'opener', vus: 1, iterations: 1, startTime: `${OPEN_AT_S}s`, maxDuration: `${DUR}s` },
    herd: {
      executor: 'constant-arrival-rate', exec: 'herd', rate: ME_RPS, timeUnit: '1s', duration: `${ME_S}s`,
      startTime: `${OPEN_AT_S}s`, preAllocatedVUs: 500, maxVUs: 4000,
    },
  },
};

export function poll() {
  status();
}

function live() {
  const r = http.get(`${QUEUE_ADMIN}/admin/v1/waiting-room/sessions/${SID}/live`,
    { headers: { 'x-dev-staff': '00000000-0000-4000-8000-00000000b001' }, tags: { name: 'admin_live' }, timeout: '10s' });
  try {
    return JSON.parse(r.body);
  } catch (_) {
    return null;
  }
}

export function opener() {
  const before = live();
  console.log(`OPEN before: ${JSON.stringify(before && { state: before.state, preCount: before.preCount, issued: before.issued })}`);
  const t0 = Date.now();
  const r = http.post(`${QUEUE_ADMIN}/admin/v1/waiting-room/sessions/${SID}/actions/open`, '{}',
    { headers: { 'x-dev-staff': '00000000-0000-4000-8000-00000000b001', 'content-type': 'application/json' }, tags: { name: 'admin_open' }, timeout: '30s' });
  console.log(`OPEN action → ${r.status} in ${Date.now() - t0} ms`);
  let active = false;
  while (Date.now() - t0 < (DUR - OPEN_AT_S) * 1000) {
    const l = live();
    if (l && l.state === 'ACTIVE' && !active) {
      active = true;
      openMs.add(Date.now() - t0);
      console.log(`OPEN ACTIVE after ${Date.now() - t0} ms: ${JSON.stringify({ preCount: l.preCount, issued: l.issued, waiting: l.waiting })}`);
    }
    if (l && active && l.preCount === 0) {
      assignedMs.add(Date.now() - t0);
      console.log(`OPEN all numbered after ${Date.now() - t0} ms: issued=${l.issued}`);
      return;
    }
    sleep(0.25);
  }
  console.log(`OPEN not finished after ${Date.now() - t0} ms`);
}

export function herd() {
  const c = customer(exec.scenario.iterationInTest);
  if (c) me(c);
}
