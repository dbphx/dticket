// Shared k6 helpers for the waiting-room scenarios (spec 06 §12.2). Plain k6 JavaScript (no Node APIs).
//
// Env (k6 -e, set by run-scenario.sh):
//   BASE    edge = nginx "CDN" (default http://host.docker.internal:8080): /wr/v1/*, /v1/*
//   QUEUE   queue-http direct (default http://host.docker.internal:3000): /admin/v1/*, /internal/*
//   VUS, DURATION   per-scenario overrides (run-scenario.sh maps K6_VUS / K6_DURATION onto them)
//   TOKEN_OFFSET    first index into tokens.json (default 0)
//   INTERNAL_TOKEN  for /internal/redis-events (failover scenario only)
import http from 'k6/http';
import { sleep } from 'k6';
import { SharedArray } from 'k6/data';
import exec from 'k6/execution';
import { Counter, Rate, Trend } from 'k6/metrics';

export const BASE = __ENV.BASE || 'http://host.docker.internal:8080';
export const QUEUE = __ENV.QUEUE || 'http://host.docker.internal:3000';
export const STAFF_ID = '00000000-0000-4000-8000-00000000b001';
export const TOKEN_OFFSET = Number(__ENV.TOKEN_OFFSET || 0);

export const env = (name, def) => (__ENV[name] !== undefined && __ENV[name] !== '' ? __ENV[name] : def);
export const envNum = (name, def) => Number(env(name, def));

/** [{ c: customerId, t: accessToken }] from gen-tokens.ts, shared read-only across VUs. */
export const tokens = new SharedArray('tokens', () => JSON.parse(open('./tokens.json')));

export function customer(i) {
  const k = TOKEN_OFFSET + i;
  if (k >= tokens.length) return null;
  return tokens[k];
}

// ---------- metrics ----------

/** 5xx share across every request to the edge (§12.2 "5xx < 0.1 %"). */
export const err5xx = new Rate('wr_5xx');
/** Unexpected outcomes (network errors, 4xx that the flow does not expect). */
export const unexpected = new Counter('wr_unexpected');
/** Valve 2 global rejections seen by clients (503 INVENTORY_BUSY). */
export const inventoryBusy = new Counter('wr_inventory_busy');
/** Seconds between a /status body's updatedAt and its arrival (staleness, §12.2 steady). */
export const statusAge = new Trend('wr_status_age_ms', true);

// sampled from GET /admin/.../live by monitor()
export const mOriginRps = new Trend('wr_live_status_origin_rps');
export const mWriterLag = new Trend('wr_live_writer_lag_ms', true);
export const mRedeemsPerSec = new Trend('wr_live_redeems_per_sec');
export const mEffRate = new Trend('wr_live_effective_rate');
export const mBrake = new Trend('wr_live_brake_factor');
export const mHoldsPerSec = new Trend('wr_live_holds_per_sec');
export const mHold503 = new Trend('wr_live_hold_global_503_per_sec');
export const mBacklog = new Trend('wr_live_backlog');
export const mActive = new Trend('wr_live_active');
export const mWaiting = new Trend('wr_live_waiting');
export const mLiveOk = new Rate('wr_live_ok');
export const mPre = new Trend('wr_live_pre_count');
export const mIssued = new Trend('wr_live_issued');

const JSON_HEADERS = { 'content-type': 'application/json' };

function note(res) {
  err5xx.add(res.status >= 500 || res.status === 0);
}

export function parse(res) {
  try {
    return res.body ? JSON.parse(res.body) : null;
  } catch (_) {
    return null;
  }
}

export function errCode(res) {
  const b = parse(res);
  return b && b.error ? b.error.code : null;
}

// ---------- admin API (queue-http direct, X-Dev-Staff) ----------

export function admin(method, path, body) {
  const res = http.request(method, `${QUEUE}/admin/v1/waiting-room/sessions${path}`,
    body === undefined ? null : JSON.stringify(body),
    { headers: { 'x-dev-staff': STAFF_ID, ...(body === undefined ? {} : JSON_HEADERS) }, tags: { name: 'admin' }, timeout: '30s' });
  if (res.status >= 300) throw new Error(`admin ${method} ${path} → ${res.status} ${res.body}`);
  return parse(res);
}

export const live = (sid) => admin('GET', `/${sid}/live`);
export const action = (sid, name, body = {}) => admin('POST', `/${sid}/actions/${name}`, body);
export const patch = (sid, body) => admin('PATCH', `/${sid}`, body);

/** Ends every live session (force) so the scenario starts from OFF. */
export function endLiveSessions() {
  const { sessions } = admin('GET', '');
  for (const s of sessions) {
    if (s.state !== 'ENDED') action(s.id, 'end', { force: true, reason: 'loadtest setup' });
  }
}

/** Polls live() until Redis runs `state` (the controller applies PG changes on its 1 s tick). */
export function waitState(sid, state, timeoutS = 60) {
  const until = Date.now() + timeoutS * 1000;
  let last = null;
  while (Date.now() < until) {
    last = live(sid);
    if (last.live && last.state === state) return last;
    sleep(0.1);
  }
  throw new Error(`session ${sid} not ${state} after ${timeoutS}s (last ${JSON.stringify(last && { live: last.live, state: last.state })})`);
}

/**
 * Fresh session, driven to `target` (PREQUEUE or ACTIVE) through admin actions. `params` are the create
 * fields (rate, holdRate, maxActive, ...). Returns { sid, epoch, startedAt, params }.
 */
export function freshSession(target, params = {}) {
  endLiveSessions();
  const now = Date.now();
  const s = admin('POST', '', {
    prequeueAt: new Date(now + 30 * 60_000).toISOString(),
    opensAt: new Date(now + 60 * 60_000).toISOString(),
    ...params,
  });
  action(s.id, 'open-prequeue');
  waitState(s.id, 'PREQUEUE');
  if (target === 'ACTIVE') {
    action(s.id, 'open');
    waitState(s.id, 'ACTIVE');
  }
  console.log(`WR_SESSION ${s.id} epoch=${s.epoch} target=${target} params=${JSON.stringify(params)}`);
  return { sid: s.id, epoch: s.epoch, startedAt: now, params };
}

export function endSession(data) {
  if (!data || !data.sid) return;
  try {
    action(data.sid, 'end', { force: true, reason: 'loadtest teardown' });
    console.log(`WR_SESSION_ENDED ${data.sid}`);
  } catch (e) {
    console.error(`teardown: end failed: ${e}`);
  }
}

// ---------- customer API (through the edge) ----------

const auth = (c, extra = {}) => ({ authorization: `Bearer ${c.t}`, ...extra });

export function join(c, extraBody = {}) {
  const res = http.post(`${BASE}/wr/v1/join`, JSON.stringify({ turnstileToken: 'pass', ...extraBody }),
    { headers: auth(c, JSON_HEADERS), tags: { name: 'join' }, timeout: '30s' });
  note(res);
  return { res, body: res.status === 200 ? parse(res) : null };
}

export function status() {
  const res = http.get(`${BASE}/wr/v1/status`, { tags: { name: 'status' }, timeout: '30s' });
  note(res);
  const b = res.status === 200 ? parse(res) : null;
  if (b && b.updatedAt) statusAge.add(Math.max(0, Date.now() - Date.parse(b.updatedAt)));
  return b;
}

export function me(c, ticket) {
  const res = http.get(`${BASE}/wr/v1/me`, { headers: auth(c, ticket ? { 'x-queue-ticket': ticket } : {}), tags: { name: 'me' }, timeout: '30s' });
  note(res);
  return { res, body: res.status === 200 ? parse(res) : null };
}

export function redeem(c, ticket) {
  const res = http.post(`${BASE}/wr/v1/redeem`, JSON.stringify({ ticket }),
    { headers: auth(c, JSON_HEADERS), tags: { name: 'redeem' }, timeout: '30s' });
  note(res);
  return res;
}

// What the scenarios buy: one ticket of SHOW_ID / TICKET_TYPE_ID, by default the dev seed's
// "Đêm nhạc Mùa Hạ" show and its GA type "Vé thường" (backend/migrations/seed/dev.sql, `pnpm db:seed`).
export const SHOW_ID = env('SHOW_ID', '01900000-0000-7000-8000-000000000021');
export const TICKET_TYPE_ID = env('TICKET_TYPE_ID', '01900000-0000-7000-8000-000000000111');

/** A fresh Idempotency-Key (one per intended order; ≤ 64 chars). */
export const idemKey = () => `lt-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`;

/**
 * POST /v1/me/orders (one ticket, fresh Idempotency-Key). A 201 is cancelled at once unless opts.keep:
 * a customer holds at most one order per show (a second one is 409 ACTIVE_ORDER_EXISTS) and the seeded
 * capacity is small; these scenarios measure the guard, which counted the hold already.
 */
export function createOrder(c, admission, kind, opts = {}) {
  const res = http.post(`${BASE}/v1/me/orders`, JSON.stringify({ showId: SHOW_ID, items: [{ ticketTypeId: TICKET_TYPE_ID, qty: 1 }] }),
    { headers: auth(c, { ...JSON_HEADERS, 'x-admission-token': admission, 'idempotency-key': idemKey() }), tags: { name: 'order', kind }, timeout: '30s' });
  // 503 INVENTORY_BUSY is valve 2 working as designed (§7.9 step 6), not a server error
  if (res.status === 503 && errCode(res) === 'INVENTORY_BUSY') inventoryBusy.add(1, { kind });
  else note(res);
  if (res.status === 201 && !opts.keep) {
    const id = parse(res)?.orderId;
    const cr = http.post(`${BASE}/v1/me/orders/${id}/cancel`, null,
      { headers: auth(c, { 'idempotency-key': idemKey() }), tags: { name: 'cancel', kind }, timeout: '30s' });
    note(cr);
    if (cr.status !== 200) unexpected.add(1, { where: 'order_cancel', status: String(cr.status) });
  }
  return res;
}

// ---------- flows ----------

export const jitter = (s, frac = 0.3) => s * (1 - frac + Math.random() * 2 * frac);

/**
 * One customer: join, poll /status every `pollS` until called (seq ≤ serving), then redeem with the
 * server's retryAfterMs on 429. On a `gen` change the client re-reads its entry with GET /me after a
 * random 0–`genDelayS` s (§7.1) and reports whether the seq survived (onGenChange(seqBefore, meBody)).
 * Returns { admission, seq, outcome }.
 */
export function waitAndRedeem(c, opts = {}) {
  const pollS = opts.pollS ?? 3;
  const deadline = Date.now() + (opts.maxWaitS ?? 600) * 1000;
  let j = join(c);
  // 503 WR_RECOVERING: the waiting page retries with backoff (§7 preamble)
  while (!j.body && j.res.status >= 500 && Date.now() < deadline) {
    sleep(jitter(5));
    j = join(c);
  }
  if (!j.body) {
    if (j.res.status !== 429) unexpected.add(1, { where: 'join', status: String(j.res.status) });
    return { admission: null, seq: null, outcome: `join_${j.res.status}` };
  }
  if (opts.onJoin) opts.onJoin(j.body);
  let ticket = j.body.ticket;
  let seq = j.body.seq;
  if (j.body.status === 'ADMITTED' && j.body.admission) return { admission: j.body.admission, seq, outcome: 'admitted_on_join' };
  let gen = null;
  let s = null;
  while (Date.now() < deadline) {
    if (opts.stop && opts.stop()) return { admission: null, seq, outcome: 'stopped' };
    s = status();
    if (s && s.gen !== null && s.gen !== undefined) {
      if (gen !== null && s.gen !== gen && s.state !== 'RECOVERING') {
        sleep(Math.random() * (opts.genDelayS ?? 20));
        let m = me(c, ticket);
        for (let k = 0; k < 20 && !m.body && m.res.status >= 500 && Date.now() < deadline; k++) {
          sleep(jitter(4));
          m = me(c, ticket);
        }
        if (m.body) {
          if (opts.onGenChange) opts.onGenChange(seq, m.body);
          if (m.body.ticket) ticket = m.body.ticket;
          if (m.body.seq !== null && m.body.seq !== undefined) seq = m.body.seq;
          if (m.body.admission) return { admission: m.body.admission, seq, outcome: 'admitted_via_me' };
        } else if (opts.onGenChange) {
          opts.onGenChange(seq, null, m.res.status);
        }
        s = status();
      }
      if (s) gen = s.gen;
    }
    if (s && seq !== null && s.serving >= seq && (s.state === 'ACTIVE' || s.state === 'PAUSED' || s.state === 'DRAINING')) {
      // called: redeem until admitted, expired, or not-yet (then back to polling)
      while (Date.now() < deadline) {
        const r = redeem(c, ticket);
        if (r.status === 200) return { admission: parse(r).admission, seq, outcome: 'admitted' };
        const code = errCode(r);
        const body = parse(r);
        if (r.status === 429) {
          const ms = body && body.error && body.error.details && body.error.details.retryAfterMs;
          sleep((ms || 1000) / 1000);
          continue;
        }
        if (code === 'WR_TICKET_STALE') {
          const t = body.error.details && body.error.details.ticket;
          if (t) ticket = t;
          continue;
        }
        if (code === 'WR_NOT_YET') break;
        if (r.status === 503) { sleep(jitter(2)); continue; }
        unexpected.add(1, { where: 'redeem', status: String(r.status), code: String(code) });
        return { admission: null, seq, outcome: `redeem_${code || r.status}` };
      }
    }
    sleep(jitter(pollS, 0.2));
  }
  return { admission: null, seq, outcome: 'timeout' };
}

/**
 * monitor(): one VU samples GET /live every `everyS` and records the §10.1 gauges as k6 Trends (their
 * time series lands in the --out json file for the analyzer). Runs until the scenario's duration ends.
 */
export function sampleLive(sid) {
  let l;
  try {
    l = live(sid);
  } catch (e) {
    mLiveOk.add(false);
    return null;
  }
  mLiveOk.add(!!l.live);
  if (!l.live) return l;
  mOriginRps.add(l.statusOriginRps);
  if (l.writerLagMs !== null && l.writerLagMs !== undefined) mWriterLag.add(l.writerLagMs);
  mRedeemsPerSec.add(l.redeemsPerSec);
  mEffRate.add(l.effectiveRate);
  mBrake.add(l.brakeFactor);
  mHoldsPerSec.add(l.holdsPerSec);
  mHold503.add(l.holdGlobal503PerSec);
  mBacklog.add(l.backlog);
  mActive.add(l.activeAdmissions);
  mWaiting.add(l.waiting);
  mPre.add(l.preCount);
  mIssued.add(l.issued);
  return l;
}

export function monitorLoop(sid, untilMs, everyS = 1, each) {
  while (Date.now() < untilMs) {
    const t0 = Date.now();
    const l = sampleLive(sid);
    if (each) each(l);
    const rest = everyS * 1000 - (Date.now() - t0);
    if (rest > 0) sleep(rest / 1000);
  }
}

/** ms since the test started (all scenarios share this clock). */
export const elapsedMs = () => exec.instance.currentTestRunDuration;

export const COMMON_OPTIONS = {
  setupTimeout: '180s',
  teardownTimeout: '120s',
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max', 'count'],
  // the customer flows parse JSON bodies; nothing large is returned
  discardResponseBodies: false,
  noConnectionReuse: false,
};
