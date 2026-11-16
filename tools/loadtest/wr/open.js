// wr-open (§12.2): open the doors with N customers in the pre-queue.
// Pass: ACTIVE within ≤ 5 s of `open`; the /me calls that follow the gen change are spread (staging: peak
// ≤ 10 000 req/s for 100 000 → scaled here to peak ≤ N/10 req/s); every pre-queue customer's seq is below
// every seq handed out to someone who joined after the open (checked by analyze.mjs against the
// waiting_room_open_batch range).
// Staging: 100 000 pre-queue customers. Local default: N = 5 000 (1/20).
//
// What the /me-peak check does NOT prove: the spread comes from this script's copy of the waiting-page
// rule (below), driven by k6's Math.random(). Uniform 0–20 s gives ~N/20 req/s on average, so the N/10
// bound holds by construction, and each VU sends its customers' /me calls one at a time, which caps the
// peak further. The check measures server latency/throughput under that simulated spread, not that the
// product spreads the calls (the page's GenWatcher is covered by its unit tests and e2e).
//
// VU profile: a VU stands for PER_VU (default 10) pre-queue customers (N/PER_VU VUs). Each VU joins its
// customers at random moments in [0, OPEN_AT_S − 5 s], then polls /status like the waiting page (3 s
// ± 10 %); when `gen` changes and the state is ACTIVE, each of its customers calls GET /me after its own
// delay drawn with the waiting page's GenWatcher rule (0–20 s uniform, §7.1).
// At OPEN_AT_S the `opener` calls the admin `open` action and polls /live every 100 ms until ACTIVE;
// from the same moment `late` joins LATE (default N/10) new customers over 10 s.
import { sleep } from 'k6';
import exec from 'k6/execution';
import { Counter, Trend } from 'k6/metrics';
import {
  action, COMMON_OPTIONS, customer, endSession, envNum, freshSession, join, live, me, monitorLoop, status, unexpected,
} from './common.js';

const N = envNum('VUS', 5000);
const PER_VU = envNum('PER_VU', 10);
const OPEN_AT = envNum('OPEN_AT_S', 60);
const LATE = envNum('LATE', Math.round(N / 10));
const LATE_S = 10;
// Mirrors of the waiting-page client rules (k6 cannot import the page's TypeScript modules):
//   apps/waiting-page/src/queue-client.ts  POLL_MS = 3_000, JITTER = 0.1 (status poll loop:
//     base * (1 - JITTER + 2 * JITTER * random())), GenWatcher.observe: delay = floor(random() * maxDelayMs)
//   apps/waiting-page/src/main.ts          GEN_DELAY_MS = 20_000 (GenWatcher maxDelayMs)
const POLL_MS = 3_000;
const POLL_JITTER = 0.1;
const GEN_DELAY_MS = 20_000;
const GEN_DELAY_S = GEN_DELAY_MS / 1000;
/** queue-client.ts status poll interval (no failures, so no backoff). */
const pollDelayMs = () => POLL_MS * (1 - POLL_JITTER + 2 * POLL_JITTER * Math.random());
/** queue-client.ts GenWatcher.observe. */
const genDelayMs = () => Math.floor(Math.random() * GEN_DELAY_MS);
const TOTAL = OPEN_AT + GEN_DELAY_S + 30;

const seqPre = new Trend('wr_seq_pre');        // seq a pre-queue customer got (via /me after the gen change)
const seqPost = new Trend('wr_seq_post');      // seq a customer got straight from join after the open
const latePre = new Counter('wr_late_joined_as_pre');
const openToActive = new Trend('wr_open_to_active_ms', true);
const openToOpening = new Trend('wr_open_to_opening_ms', true);
const preJoined = new Counter('wr_pre_joined');
const preNoSeq = new Counter('wr_pre_no_seq');

export const options = {
  ...COMMON_OPTIONS,
  scenarios: {
    pre: {
      executor: 'per-vu-iterations', exec: 'pre', vus: Math.ceil(N / PER_VU), iterations: 1,
      maxDuration: `${TOTAL + 30}s`, gracefulStop: '10s',
    },
    opener: {
      executor: 'per-vu-iterations', exec: 'opener', vus: 1, iterations: 1, startTime: `${OPEN_AT}s`,
      maxDuration: '60s',
    },
    late: {
      executor: 'constant-arrival-rate', exec: 'late', rate: Math.max(1, Math.round(LATE / LATE_S)), timeUnit: '1s',
      duration: `${LATE_S}s`, preAllocatedVUs: 50, maxVUs: 500, startTime: `${OPEN_AT}s`,
    },
    monitor: { executor: 'constant-vus', exec: 'monitor', vus: 1, duration: `${TOTAL}s`, gracefulStop: '5s' },
  },
  thresholds: {
    wr_open_to_active_ms: ['max<=5000'],
    wr_5xx: ['rate<0.001'],
    wr_pre_no_seq: ['count<1'],
  },
};

export function setup() {
  const s = freshSession('PREQUEUE', { rate: 70 });
  return { ...s, gen0: live(s.sid).gen };
}

export function pre(data) {
  // per-vu-iterations with 1 iteration: iterationInTest is 0..VUs−1 (vu.idInTest is global across scenarios)
  const base = exec.scenario.iterationInTest * PER_VU;
  const mine = [];
  // join at random moments in [0, OPEN_AT − 5]
  const at = [];
  for (let i = 0; i < PER_VU && base + i < N; i++) at.push(Math.random() * (OPEN_AT - 5));
  at.sort((a, b) => a - b);
  const t0 = Date.now();
  for (let i = 0; i < at.length; i++) {
    const c = customer(base + i);
    if (!c) break;
    const wait = at[i] - (Date.now() - t0) / 1000;
    if (wait > 0) sleep(wait);
    const j = join(c);
    if (j.body && j.body.status === 'PRE') {
      preJoined.add(1);
      mine.push({ c, ticket: j.body.ticket });
    } else {
      unexpected.add(1, { where: 'pre_join', status: j.body ? `200_${j.body.status}` : String(j.res.status) });
    }
  }
  if (!mine.length) return;
  // poll /status until the opening is done (gen changed, ACTIVE)
  const until = Date.now() + TOTAL * 1000;
  for (;;) {
    if (Date.now() > until) { preNoSeq.add(mine.length); return; }
    const s = status();
    if (s && s.state === 'ACTIVE' && s.gen !== data.gen0) break;
    sleep(pollDelayMs() / 1000);
  }
  // each customer: GET /me after its own GenWatcher delay (sent one at a time per VU, see header)
  const delays = mine.map(() => genDelayMs() / 1000).sort((a, b) => a - b);
  const t1 = Date.now();
  for (let i = 0; i < mine.length; i++) {
    const wait = delays[i] - (Date.now() - t1) / 1000;
    if (wait > 0) sleep(wait);
    const m = me(mine[i].c, mine[i].ticket);
    if (m.body && typeof m.body.seq === 'number') seqPre.add(m.body.seq, { cid: mine[i].c.c });
    else preNoSeq.add(1, { status: String(m.res.status) });
  }
}

export function opener(data) {
  const t0 = Date.now();
  action(data.sid, 'open');
  let opening = null;
  for (;;) {
    const l = live(data.sid);
    if (opening === null && l.live && l.state !== 'PREQUEUE') { opening = Date.now(); openToOpening.add(opening - t0); }
    if (l.live && l.state === 'ACTIVE') {
      openToActive.add(Date.now() - t0);
      console.log(`WR_OPEN at=${t0} opening=${opening} active=${Date.now()} ms=${Date.now() - t0}`);
      return;
    }
    if (Date.now() - t0 > 55_000) { openToActive.add(Date.now() - t0); console.log('WR_OPEN timeout'); return; }
    sleep(0.1);
  }
}

export function late() {
  const c = customer(N + exec.scenario.iterationInTest);
  if (!c) return;
  const j = join(c);
  if (!j.body) { unexpected.add(1, { where: 'late_join', status: String(j.res.status) }); return; }
  if (j.body.status === 'PRE') latePre.add(1, { cid: c.c });
  else if (typeof j.body.seq === 'number') seqPost.add(j.body.seq, { cid: c.c });
}

export function monitor(data) {
  monitorLoop(data.sid, Date.now() + TOTAL * 1000);
}

export function teardown(data) {
  console.log(`WR_OPENRUN n=${N} perVu=${PER_VU} late=${LATE} openAt=${OPEN_AT}`);
  endSession(data);
}
