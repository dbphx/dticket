// wr-redis-failover (§12.2, §9.1): Redis loses everything mid-run. run-scenario.sh runs
// `pnpm dev:failover --flush` (FLUSHALL + the SNS-like FAILOVER event) FAILOVER_AT_S (90) seconds in.
// Pass: nobody loses their place, ACTIVE again within ≤ 60 s, no duplicate admission.
//   - each customer remembers the seq join gave it; on every `gen` change (recovery bumps gen twice) it
//     calls GET /me after a random 0–20 s, as the waiting page does, and the seq must be the same
//     (wr_seq_lost counts the ones that are not, or whose entry is gone);
//   - `checker`, after the recovery, joins again as the first CHECK_N customers (admitted before the
//     failover) and expects ADMITTED with the admission they had (wr_admitted_lost otherwise);
//   - `monitor` measures the outage: first /live sample that is not live/ACTIVE → ACTIVE again;
//   - analyze.mjs: PG duplicates (waiting_room_admission per customer and per seq, ticket seqs), queue
//     logs for unique violations, every k6 join seq against waiting_room_ticket.
//
// VU profile: VUS (default 2 000) customers flowing through join → wait → redeem at rate 70.
import { sleep } from 'k6';
import exec from 'k6/execution';
import { Counter, Trend } from 'k6/metrics';
import {
  COMMON_OPTIONS, customer, endSession, envNum, freshSession, join, monitorLoop, waitAndRedeem,
} from './common.js';

const VUS = envNum('VUS', 2000);
const DURATION = envNum('DURATION', 240);
const RATE = envNum('RATE', 70);
const CHECK_N = envNum('CHECK_N', 300);
const FAILOVER_AT = envNum('FAILOVER_AT_S', 90);

const seqJoin = new Trend('wr_seq_join');
const seqLost = new Counter('wr_seq_lost');
const seqKept = new Counter('wr_seq_kept');
const recovery = new Trend('wr_recovery_ms', true);
const admittedLost = new Counter('wr_admitted_lost');
const admittedKept = new Counter('wr_admitted_kept');

export const options = {
  ...COMMON_OPTIONS,
  scenarios: {
    customers: { executor: 'constant-vus', exec: 'customers', vus: VUS, duration: `${DURATION}s`, gracefulStop: '30s' },
    monitor: { executor: 'per-vu-iterations', exec: 'monitor', vus: 1, iterations: 1, maxDuration: `${DURATION + 10}s` },
    checker: { executor: 'per-vu-iterations', exec: 'checker', vus: 1, iterations: 1, startTime: `${FAILOVER_AT + 75}s`, maxDuration: '120s' },
  },
  thresholds: {
    wr_seq_lost: ['count<1'],
    wr_admitted_lost: ['count<1'],
    wr_recovery_ms: ['max<=60000'],
  },
};

export function setup() {
  return freshSession('ACTIVE', { rate: RATE, maxActive: 100000 });
}

export function customers() {
  const i = exec.scenario.iterationInTest;
  const c = customer(i);
  if (!c) { sleep(5); return; }
  waitAndRedeem(c, {
    pollS: 3, maxWaitS: DURATION,
    onJoin: (b) => { if (typeof b.seq === 'number') seqJoin.add(b.seq, { cid: c.c }); },
    onGenChange: (before, m, st) => {
      if (before === null) return;
      if (m && m.seq === before) seqKept.add(1);
      else {
        seqLost.add(1, { cid: c.c, before: String(before), after: String(m ? m.seq : `HTTP ${st}`) });
        console.error(`WR_SEQ_LOST cid=${c.c} before=${before} after=${m ? m.seq : `HTTP ${st}`}`);
      }
    },
  });
}

export function monitor(data) {
  const t0 = Date.now();
  let downSince = null;
  let recovered = false;
  monitorLoop(data.sid, t0 + DURATION * 1000, 0.5, (l) => {
    const ok = l && l.live && l.state === 'ACTIVE';
    if (!ok && downSince === null && !recovered) {
      downSince = Date.now();
      console.log(`WR_DOWN at=${downSince} state=${l ? (l.live ? l.state : 'not live') : 'error'}`);
    }
    if (ok && downSince !== null && !recovered) {
      recovered = true;
      recovery.add(Date.now() - downSince);
      console.log(`WR_RECOVERED at=${Date.now()} outageMs=${Date.now() - downSince} gen=${l.gen}`);
    }
  });
  if (downSince !== null && !recovered) recovery.add(Date.now() - downSince);
  if (downSince === null) console.error('WR_DOWN never observed (failover did not happen?)');
}

/** After the recovery: the first CHECK_N customers (admitted long before the failover) join again. */
export function checker() {
  for (let i = 0; i < CHECK_N; i++) {
    const c = customer(i);
    const j = join(c);
    if (j.body && j.body.status === 'ADMITTED' && j.body.admission) admittedKept.add(1);
    else if (j.body && j.body.status === 'WAITING' && typeof j.body.seq === 'number' && j.body.seq > 0) {
      // not admitted before the failover (still waiting): fine as long as the seq is the PG one (analyzer)
      seqJoin.add(j.body.seq, { cid: c.c, check: 'rejoin' });
    } else {
      admittedLost.add(1, { cid: c.c });
      console.error(`WR_ADMITTED_LOST cid=${c.c} status=${j.res.status} body=${j.res.body && j.res.body.slice(0, 200)}`);
    }
  }
}

export function teardown(data) {
  endSession(data);
}
