// The calling phase of an open queue: BUYERS VUs walk the customers in call order (ordered.mjs output, ORDERED file)
// and each one does what the waiting page + checkout do: GET /me (ticket + seq), poll /status every POLL_S until
// called, redeem (honouring retryAfterMs / WR_NOT_YET / 503 backoff), POST /v1/me/orders with the admission, hold
// HOLD s, cancel, release the admission (the next buyer is called on the next tick). Faults (controller kill, Redis
// failover, queue-http restart) are injected from outside while it runs; the runner samples ZCARD active.
// Env: Q, SID, SHOW_ID, TT_ID, ORDERED (default ./ordered.json), BUYERS (400), DUR (180), POLL_S (3), HOLD (2),
//      MAX_WAIT_S (240), STATUS_RPS (0: extra CCU pollers on /status)
import { sleep } from 'k6';
import exec from 'k6/execution';
import { SharedArray } from 'k6/data';
import { Counter, Trend } from 'k6/metrics';
import { cancel, code, env, jitter, me, num, order, parse, redeem, release, status, SUMMARY_STATS } from './lib.js';

const list = new SharedArray('ordered', () => JSON.parse(open(env('ORDERED', './ordered.json'))));
const BUYERS = num('BUYERS', 400);
const DUR = num('DUR', 180);
const POLL_S = num('POLL_S', 3);
const HOLD = num('HOLD', 2);
const MAX_WAIT_S = num('MAX_WAIT_S', 240);
const STATUS_RPS = num('STATUS_RPS', 0);
const START = num('START', 0); // first index into ORDERED (skip the numbers already called)
const calledToAdm = new Trend('wrs_called_to_admission_ms', true);
const outcome = new Counter('wrs_outcome');

export const options = {
  summaryTrendStats: SUMMARY_STATS,
  scenarios: {
    buyers: { executor: 'constant-vus', exec: 'buyer', vus: BUYERS, duration: `${DUR}s`, gracefulStop: '30s' },
    ...(STATUS_RPS > 0 ? {
      pollers: { executor: 'constant-arrival-rate', exec: 'poll', rate: STATUS_RPS, timeUnit: '1s', duration: `${DUR}s`, preAllocatedVUs: 300, maxVUs: 2000 },
    } : {}),
  },
};

export function poll() {
  status();
}

function done(kind) {
  outcome.add(1, { kind });
}

export function buyer() {
  const k = START + exec.scenario.iterationInTest;
  if (k >= list.length) {
    sleep(5);
    return;
  }
  const c = list[k];
  const deadline = Date.now() + MAX_WAIT_S * 1000;
  let m = me(c);
  for (let i = 0; i < 10 && m.status >= 500 && Date.now() < deadline; i++) {
    sleep(jitter(2));
    m = me(c);
  }
  const mb = m.status === 200 ? parse(m) : null;
  if (!mb) return done(`me_${m.status}_${code(m)}`);
  let ticket = mb.ticket;
  const seq = mb.seq;
  if (mb.admission) return done('already_admitted');
  let calledAt = 0;
  while (Date.now() < deadline) {
    const s = status();
    if (s && s.state === 'OFF') return done('queue_off');
    if (s && seq !== null && s.serving >= seq) {
      if (!calledAt) calledAt = Date.now();
      const r = redeem(c, ticket);
      if (r.status === 200) {
        calledToAdm.add(Date.now() - calledAt);
        const adm = parse(r).admission;
        const o = order(c, adm);
        if (o.status === 201) {
          done('order_201');
          sleep(HOLD);
          cancel(c, parse(o).orderId);
        } else done(`order_${o.status}_${code(o)}`);
        release(c);
        return;
      }
      const b = parse(r);
      const cd = code(r);
      if (r.status === 429) {
        sleep(((b && b.error && b.error.details && b.error.details.retryAfterMs) || 1000) / 1000);
        continue;
      }
      if (cd === 'WR_TICKET_STALE' && b.error.details && b.error.details.ticket) {
        ticket = b.error.details.ticket;
        continue;
      }
      if (cd === 'WR_NOT_YET') {
        sleep(jitter(1));
        continue;
      }
      if (r.status >= 500 || r.status === 0) {
        sleep(jitter(2));
        continue;
      }
      return done(`redeem_${r.status}_${cd}`);
    }
    sleep(jitter(POLL_S, 0.2));
  }
  done(calledAt ? 'timeout_after_called' : 'timeout_waiting');
}
