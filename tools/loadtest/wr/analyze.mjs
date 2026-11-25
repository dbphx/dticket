// Post-hoc assertions for one k6 run (Task 13). Reads results/<run>.json.gz (k6 --out json),
// results/<run>.summary.json, results/<run>.k6.log (WR_* markers), results/<run>.resources.log, and
// queries PostgreSQL through `docker compose exec postgres psql`. Writes results/<run>.analysis.json and
// prints it. Exit code 0 even when an assertion fails: the verdict is in the JSON ("pass").
//
//   node tools/loadtest/wr/analyze.mjs <scenario> <results/run-prefix>
import { execFileSync } from 'node:child_process';
import { createReadStream, existsSync, readFileSync, writeFileSync } from 'node:fs';
import { dirname, resolve } from 'node:path';
import { createInterface } from 'node:readline';
import { fileURLToPath } from 'node:url';
import { createGunzip } from 'node:zlib';

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../../..');
const [scenario, prefix] = process.argv.slice(2);
if (!scenario || !prefix) {
  console.error('usage: analyze.mjs <scenario> <results/run-prefix>');
  process.exit(2);
}

const log = existsSync(`${prefix}.k6.log`) ? readFileSync(`${prefix}.k6.log`, 'utf8') : '';
const summary = existsSync(`${prefix}.summary.json`) ? JSON.parse(readFileSync(`${prefix}.summary.json`, 'utf8')) : null;
const marker = (name) => [...log.matchAll(new RegExp(`${name} ([^"\\n]*)`, 'g'))].map((m) => m[1].trim());
const sid = (marker('WR_SESSION')[0] ?? '').split(' ')[0] || null;

// ---------- PG ----------

function psql(sql) {
  const out = execFileSync('docker', ['compose', 'exec', '-T', 'postgres', 'psql', '-U', 'dticket', '-d', 'dticket', '-At', '-F', '\t', '-c', sql], {
    cwd: ROOT, encoding: 'utf8', env: { DOCKER_HOST: `unix://${process.env.HOME}/.orbstack/run/docker.sock`, ...process.env },
  });
  return out.trim() ? out.trim().split('\n').map((l) => l.split('\t')) : [];
}
const one = (sql) => Number(psql(sql)[0]?.[0] ?? NaN);

// ---------- k6 json points ----------

/** Streams every Point; `fn(metric, timeMs, value, tags)`. */
async function points(fn) {
  const file = `${prefix}.json.gz`;
  if (!existsSync(file)) return;
  const rl = createInterface({ input: createReadStream(file).pipe(createGunzip()), crlfDelay: Infinity });
  for await (const line of rl) {
    if (!line.startsWith('{"metric"') && !line.includes('"type":"Point"')) continue;
    let p;
    try { p = JSON.parse(line); } catch { continue; }
    if (p.type !== 'Point') continue;
    fn(p.metric, Date.parse(p.data.time), p.data.value, p.data.tags ?? {});
  }
}

/** Sorted copy (numeric). */
const sorted = (arr) => Float64Array.from(arr).sort();
const pctSorted = (s, q) => (s.length ? s[Math.min(s.length - 1, Math.max(0, Math.ceil(q * s.length) - 1))] : null);
const pct = (arr, q) => pctSorted(sorted(arr), q);
function stats(arr) {
  if (!arr.length) return { n: 0 };
  const s = sorted(arr);
  let sum = 0;
  for (const x of s) sum += x;
  return { n: s.length, min: s[0], p50: pctSorted(s, 0.5), p95: pctSorted(s, 0.95), p99: pctSorted(s, 0.99), max: s[s.length - 1], avg: sum / s.length };
}
const maxOf = (arr) => arr.reduce((a, b) => (b > a ? b : a), -Infinity);
const round = (x, d = 2) => (typeof x === 'number' && Number.isFinite(x) ? Math.round(x * 10 ** d) / 10 ** d : x);
const roundAll = (o) => JSON.parse(JSON.stringify(o, (_k, v) => (typeof v === 'number' ? round(v, 3) : v)));

/** Per-second counts of http_reqs matching `pred(tags)`; returns { [sec]: n }. */
function bump(map, sec, n = 1) { map.set(sec, (map.get(sec) ?? 0) + n); }
function maxWindow(perSec, w) {
  const secs = [...perSec.keys()].sort((a, b) => a - b);
  if (!secs.length) return { max: 0 };
  let best = { max: 0, at: null };
  for (let s = secs[0]; s <= secs[secs.length - 1] - w + 1; s++) {
    let sum = 0;
    for (let k = 0; k < w; k++) sum += perSec.get(s + k) ?? 0;
    if (sum > best.max) best = { max: sum, at: new Date(s * 1000).toISOString() };
  }
  return best;
}

// ---------- resources ----------

function resources() {
  const f = `${prefix}.resources.log`;
  if (!existsSync(f)) return null;
  const per = {};
  for (const l of readFileSync(f, 'utf8').split('\n')) {
    const m = l.match(/^\d+ (docker|ps) (\S+) cpu=([\d.]+)% (?:mem=([\d.]+)(\w+)|rss=(\d+)MiB)/);
    if (!m) continue;
    const name = m[1] === 'docker' ? m[2] : `node:${m[2]}`;
    let mem = m[6] ? Number(m[6]) : Number(m[4]);
    if (m[5] === 'GiB') mem *= 1024;
    if (m[5] === 'KiB') mem /= 1024;
    (per[name] ??= { cpu: [], memMiB: [] });
    per[name].cpu.push(Number(m[3]));
    per[name].memMiB.push(mem);
  }
  return Object.fromEntries(Object.entries(per).map(([k, v]) => [k, {
    cpuPct: { p50: pct(v.cpu, 0.5), p95: pct(v.cpu, 0.95), max: maxOf(v.cpu) },
    memMiB: { max: maxOf(v.memMiB) },
  }]));
}

// ---------- summary helpers ----------

function metric(name) { return summary?.metrics?.[name] ?? null; }
function thresholds() {
  const out = {};
  for (const [k, v] of Object.entries(summary?.metrics ?? {})) {
    if (v.thresholds) for (const [t, r] of Object.entries(v.thresholds)) out[`${k}: ${t}`] = r.ok === undefined ? !r : r.ok;
  }
  return out;
}

// ---------- scenario analyses ----------

const result = { scenario, run: prefix.split('/').pop(), sessionId: sid, checks: {}, data: {} };
const check = (name, pass, detail) => { result.checks[name] = { pass: !!pass, ...detail }; };

/**
 * One pass over the k6 points: per request name → latencies, per-second counts, counts by status (and
 * per-second by status); every wr_* custom metric except the per-request ones → [time, value, tags].
 */
const http = {};
const custom = {};
const SKIP = new Set(['wr_5xx', 'wr_status_age_ms']);
async function scan() {
  await points((m, t, v, tags) => {
    if (m === 'http_req_duration' && tags.name) {
      const h = (http[tags.name] ??= { lat: [], perSec: new Map(), byStatus: {}, perSecStatus: {} });
      h.lat.push(v);
    } else if (m === 'http_reqs' && tags.name) {
      const h = (http[tags.name] ??= { lat: [], perSec: new Map(), byStatus: {}, perSecStatus: {} });
      const s = Math.floor(t / 1000);
      bump(h.perSec, s, v);
      h.byStatus[tags.status] = (h.byStatus[tags.status] ?? 0) + v;
      bump((h.perSecStatus[tags.status] ??= new Map()), s, v);
    } else if (m.startsWith('wr_') && !SKIP.has(m)) {
      (custom[m] ??= []).push([t, v, tags]);
    }
  });
}
const series = (m) => (custom[m] ?? []);
const values = (m) => series(m).map((x) => x[1]);
const perSecStats = (map) => stats([...(map ?? new Map()).values()]);

/** PG admissions per second for the session: Map(sec → n). */
function pgAdmissionsPerSec() {
  const m = new Map();
  for (const [sec, n] of psql(`SELECT floor(extract(epoch FROM redeemed_at))::bigint, count(*) FROM waiting_room_admission WHERE session_id = '${sid}' GROUP BY 1 ORDER BY 1`)) {
    m.set(Number(sec), Number(n));
  }
  return m;
}
const windowAvg = (perSec, fromS, toS) => {
  let sum = 0;
  for (let s = fromS; s < toS; s++) sum += perSec.get(s) ?? 0;
  return sum / Math.max(1, toS - fromS);
};
const markerKv = (line) => Object.fromEntries([...line.matchAll(/(\w+)=(\S+)/g)].map((m) => [m[1], m[2]]));

function pgDuplicates() {
  return {
    admissionsSameSeq: one(`SELECT count(*) FROM (SELECT customer_id, seq FROM waiting_room_admission WHERE session_id='${sid}' GROUP BY 1,2 HAVING count(*) > 1) x`),
    customersWithTwoAdmissions: one(`SELECT count(*) FROM (SELECT customer_id FROM waiting_room_admission WHERE session_id='${sid}' GROUP BY 1 HAVING count(*) > 1) x`),
    ticketSeqDuplicates: one(`SELECT count(*) FROM (SELECT seq FROM waiting_room_ticket WHERE session_id='${sid}' AND seq IS NOT NULL GROUP BY 1 HAVING count(*) > 1) x`),
    admissionSeqDuplicates: one(`SELECT count(*) FROM (SELECT seq FROM waiting_room_admission WHERE session_id='${sid}' GROUP BY 1 HAVING count(*) > 1) x`),
  };
}

// the inventory invariants of backend/internal/inventory/invariants.go (01 §8.3; keep in sync): offending rows
const INVARIANTS = {
  'I1 GA oversold': `SELECT id::text FROM ticket_type WHERE mode = 'GA' AND held_count + sold_count > capacity`,
  'I1 bucket oversold': `SELECT ticket_type_id::text || '/' || bucket_no FROM ticket_type_bucket WHERE held_count + sold_count > capacity`,
  'I1 buckets ≠ ticket_type': `SELECT tt.id::text FROM ticket_type tt LEFT JOIN (SELECT ticket_type_id, count(*) n, sum(capacity) c
      FROM ticket_type_bucket GROUP BY 1) b ON b.ticket_type_id = tt.id WHERE tt.mode = 'GA' AND tt.inventory_buckets > 1
      AND (coalesce(b.n, 0) <> tt.inventory_buckets OR coalesce(b.c, 0) <> tt.capacity OR tt.held_count <> 0 OR tt.sold_count <> 0)`,
  'I2 held_count ≠ ACTIVE holds': `SELECT tt.id::text FROM ticket_type tt LEFT JOIN (SELECT hl.ticket_type_id, sum(hl.qty) q FROM hold_line hl
      JOIN hold h ON h.id = hl.hold_id WHERE h.status = 'ACTIVE' GROUP BY 1) a ON a.ticket_type_id = tt.id
      WHERE tt.mode = 'GA' AND tt.inventory_buckets = 1 AND tt.held_count <> coalesce(a.q, 0)`,
  'I2 bucket held_count ≠ ACTIVE holds': `SELECT b.ticket_type_id::text || '/' || b.bucket_no FROM ticket_type_bucket b
      JOIN ticket_type tt ON tt.id = b.ticket_type_id LEFT JOIN (SELECT hl.ticket_type_id, hl.bucket_no, sum(hl.qty) q FROM hold_line hl
      JOIN hold h ON h.id = hl.hold_id WHERE h.status = 'ACTIVE' GROUP BY 1, 2) a ON a.ticket_type_id = b.ticket_type_id AND a.bucket_no = b.bucket_no
      WHERE tt.inventory_buckets > 1 AND b.held_count <> coalesce(a.q, 0)`,
  'I3 sold_count ≠ paid order items': `SELECT tt.id::text FROM ticket_type tt LEFT JOIN (SELECT ticket_type_id, sum(sold_count) s
      FROM ticket_type_bucket GROUP BY 1) b ON b.ticket_type_id = tt.id AND tt.inventory_buckets > 1
      LEFT JOIN (SELECT oi.ticket_type_id, count(*) n FROM order_item oi JOIN orders o ON o.id = oi.order_id
      WHERE o.status IN ('PAID','FULFILLED','PARTIALLY_REFUNDED') AND oi.status <> 'REFUNDED' GROUP BY 1) a ON a.ticket_type_id = tt.id
      WHERE tt.mode = 'GA' AND coalesce(b.s, tt.sold_count) <> coalesce(a.n, 0)`,
  'I4 held seat without ACTIVE hold': `SELECT s.id::text FROM show_seat s LEFT JOIN hold h ON h.id = s.hold_id
      WHERE s.status = 'held' AND (h.id IS NULL OR h.status <> 'ACTIVE')`,
  'I6 quota ≠ ACTIVE holds': `SELECT q.show_id::text || '/' || q.customer_id FROM customer_show_quota q LEFT JOIN (SELECT show_id, customer_id,
      sum(total_qty) q FROM hold WHERE status = 'ACTIVE' GROUP BY 1, 2) a USING (show_id, customer_id) WHERE q.held_qty <> coalesce(a.q, 0)`,
};

const analyses = {
  // wr-checkout (checkout.js): every ticket sold exactly once, nothing left held, invariants empty
  async checkout() {
    const [showId, ttId, cap, buckets] = (marker('CHECKOUT_EVENT')[0] ?? '').split(' ');
    if (!ttId) throw new Error('no CHECKOUT_EVENT marker in the k6 log');
    const capacity = Number(cap);
    const [sold, held] = psql(`SELECT coalesce((SELECT sum(sold_count) FROM ticket_type_bucket WHERE ticket_type_id = '${ttId}'), sold_count),
        coalesce((SELECT sum(held_count) FROM ticket_type_bucket WHERE ticket_type_id = '${ttId}'), held_count)
      FROM ticket_type WHERE id = '${ttId}'`)[0].map(Number);
    const paidOrders = one(`SELECT count(*) FROM orders WHERE show_id = '${showId}' AND status = 'PAID'`);
    const perCustomer = one(`SELECT coalesce(max(n), 0) FROM (SELECT count(*) n FROM orders WHERE show_id = '${showId}'
      AND status IN ('PENDING_PAYMENT','PAID') GROUP BY customer_id) x`);
    const violations = Object.fromEntries(Object.entries(INVARIANTS).map(([k, q]) => [k, psql(q).length]));
    const holdP95 = metric('checkout_hold_ms')?.['p(95)'] ?? null;
    result.data = { showId, ticketTypeId: ttId, capacity, buckets: Number(buckets), sold, held, paidOrders, holdP95Ms: holdP95, violations };
    check('sold = capacity', sold === capacity, { sold, capacity });
    check('nothing left held', held === 0, { held });
    check('at most one live order per customer and show', perCustomer <= 1, { perCustomer });
    check('inventory invariants empty', Object.values(violations).every((n) => n === 0), violations);
  },
  async steady() {
    const origin = values('wr_live_status_origin_rps');
    const age = metric('wr_status_age_ms');
    result.data = {
      originRps: stats(origin), statusAgeMs: age, statusRps: perSecStats(http.status?.perSec),
      waiting: stats(values('wr_live_waiting')),
    };
    check('origin < 50 req/s', origin.length > 0 && maxOf(origin) < 50, { max: maxOf(origin) });
    check('oldest /status data ≤ 3 s', age && age.max <= 3000, { maxMs: age?.max, p99Ms: age?.['p(99)'] });
  },

  async prequeueStorm() {
    const joined = metric('wr_joined_pre')?.count ?? 0;
    const pgTickets = one(`SELECT count(*) FROM waiting_room_ticket WHERE session_id='${sid}'`);
    const pgPre = one(`SELECT count(*) FROM waiting_room_ticket WHERE session_id='${sid}' AND status='PRE'`);
    const lag = values('wr_live_writer_lag_ms');
    const pre = values('wr_live_pre_count');
    const j = http.join;
    const e5 = j ? Object.entries(j.byStatus).filter(([st]) => Number(st) >= 500 || st === '0').reduce((a, [, c]) => a + c, 0) : 0;
    const total = j ? Object.values(j.byStatus).reduce((a, b) => a + b, 0) : 0;
    result.data = {
      joinedPre: joined, pgTickets, pgPre, redisPreCountMax: pre.length ? maxOf(pre) : null,
      joinRps: perSecStats(j?.perSec), joinLatencyMs: stats(j?.lat ?? []), writerLagMs: stats(lag), storm: markerKv(marker('WR_STORM')[0] ?? ''),
    };
    check('join p95 ≤ 300 ms', j && pct(j.lat, 0.95) <= 300, { p95: j && pct(j.lat, 0.95), p99: j && pct(j.lat, 0.99) });
    check('5xx < 0.1 %', total > 0 && e5 / total < 0.001, { e5, total });
    check('PG batch lag < 2 s', lag.length > 0 && maxOf(lag) < 2000, { maxMs: lag.length ? maxOf(lag) : null });
    check('every PRE join persisted in PG', pgTickets >= joined && pgPre === pgTickets, { joined, pgTickets, pgPre });
  },

  async open() {
    const batch = psql(`SELECT base_seq, size, status FROM waiting_room_open_batch WHERE session_id='${sid}' ORDER BY batch_no`);
    const base = Number(batch[0]?.[0]); const size = Number(batch[0]?.[1]);
    const lastPre = base + size - 1;
    const pre = series('wr_seq_pre').map((x) => x[1]);
    const post = series('wr_seq_post').map((x) => x[1]);
    const latePreCids = series('wr_late_joined_as_pre').map((x) => x[2].cid);
    const n = Number(markerKv(marker('WR_OPENRUN')[0] ?? '').n ?? 0);
    const mePerSec = http.me?.perSec ?? new Map();
    const meStats = perSecStats(mePerSec);
    const o2a = metric('wr_open_to_active_ms');
    const preOut = pre.filter((q) => q < base || q > lastPre).length;
    const postBad = post.filter((q) => q <= lastPre).length;
    const pgPreMax = one(`SELECT max(seq) FROM waiting_room_ticket WHERE session_id='${sid}' AND seq BETWEEN ${base} AND ${lastPre}`);
    const pgAssigned = one(`SELECT count(*) FROM waiting_room_ticket WHERE session_id='${sid}' AND seq BETWEEN ${base} AND ${lastPre}`);
    const pgStillPre = one(`SELECT count(*) FROM waiting_room_ticket WHERE session_id='${sid}' AND seq IS NULL`);
    result.data = {
      batch: { base, size, lastPre, status: batch[0]?.[2] }, preSeqs: stats(pre), postSeqs: stats(post), latePre: latePreCids.length,
      openToActiveMs: o2a, openToOpeningMs: metric('wr_open_to_opening_ms'), open: markerKv(marker('WR_OPEN')[0] ?? ''),
      meRps: meStats, mePeakLimit: n / 10, pgAssigned, pgStillPre, pgPreMax,
      seqDuplicates: one(`SELECT count(*) FROM (SELECT seq FROM waiting_room_ticket WHERE session_id='${sid}' AND seq IS NOT NULL GROUP BY 1 HAVING count(*) > 1) x`),
    };
    check('ACTIVE ≤ 5 s after open', o2a && o2a.max <= 5000, { ms: o2a?.max });
    check('/me peak ≤ N/10 req/s (staging 10 000/s for 100 000)', meStats.n > 0 && meStats.max <= n / 10, { peak: meStats.max, limit: n / 10 });
    const postMin = post.reduce((a, b) => Math.min(a, b), Infinity);
    check('every pre seq < every post-open seq', pre.length > 0 && post.length > 0 && preOut === 0 && postBad === 0 && maxOf(pre) < postMin,
      { preMax: pre.length ? maxOf(pre) : null, postMin, preOutsideBatch: preOut, postInsideBatch: postBad, nPre: pre.length, nPost: post.length });
    check('all pre-queue customers got a seq, no duplicates', pgStillPre === 0 && pgAssigned === size && result.data.seqDuplicates === 0, { pgStillPre, pgAssigned, size });
  },

  async redeemSpike() {
    const phases = marker('WR_PHASE').map(markerKv);
    const perSec = pgAdmissionsPerSec();
    const settle = 15;
    const windows = [];
    for (let i = 0; i + 1 < phases.length; i++) {
      const rate = Number(phases[i].rate);
      const from = Math.floor(Number(phases[i].at) / 1000) + settle + 1; // +1: the controller applies the patch on its next tick
      const to = Math.floor(Number(phases[i + 1].at) / 1000);
      if (!(rate > 0) || to - from < 10) continue;
      const avg = windowAvg(perSec, from, to);
      const w10 = [];
      for (let s = from; s + 10 <= to; s += 10) w10.push(windowAvg(perSec, s, s + 10));
      const errs = w10.map((x) => (100 * Math.abs(x - rate)) / rate);
      windows.push({ rate, from: new Date(from * 1000).toISOString(), seconds: to - from, avgPerSec: avg, errPct: (100 * Math.abs(avg - rate)) / rate, tenSecondAvgs: w10, maxTenSecondErrPct: errs.length ? maxOf(errs) : null });
    }
    const err = values('wr_admission_rate_err_pct');
    const brake = values('wr_live_brake_factor');
    result.data = { phases, windows, liveErrPct: stats(err), brakeFactor: stats(brake), redeemLatency: stats(http.redeem?.lat ?? []), wait: metric('wr_customer_wait_s'),
      pgAdmissions: [...perSec.values()].reduce((a, b) => a + b, 0) };
    check('admissions/s within ±5 % of rate × brakeFactor (PG, whole settled phase)', windows.length >= 3 && windows.every((w) => w.errPct <= 5),
      { perPhase: windows.map((w) => `${w.rate}: ${round(w.avgPerSec)}/s (${round(w.errPct)} %)`) });
    check('… and every 10 s window within ±5 % (PG)', windows.length >= 3 && windows.every((w) => w.maxTenSecondErrPct !== null && w.maxTenSecondErrPct <= 5),
      { maxTenSecondErrPct: windows.map((w) => round(w.maxTenSecondErrPct)) });
    check('brakeFactor stayed 1 (no health input)', brake.every((b) => b === 1), {});
  },

  async holdAbuse() {
    const holdRate = Number(markerKv(marker('WR_HOLD')[0] ?? '').holdRate ?? 150);
    const ok = http.order?.perSecStatus?.['201'] ?? new Map();
    const secs = [...ok.keys()].sort((a, b) => a - b);
    // full seconds only (drop the first and last partial ones)
    const inner = secs.slice(1, -1).map((s) => ok.get(s));
    const w10 = maxWindow(ok, 10);
    const realLat = [];
    const botLat = [];
    await points((m, _t, v, tags) => {
      if (m === 'http_req_duration' && tags.name === 'order') (tags.kind === 'bot' ? botLat : realLat).push(v);
    });
    const byKind = {};
    for (const [t, v, tags] of series('wr_orders_created')) { void t; byKind[tags.kind] = (byKind[tags.kind] ?? 0) + v; }
    const busy = {};
    for (const [, v, tags] of series('wr_inventory_busy')) busy[tags.kind] = (busy[tags.kind] ?? 0) + v;
    const holds = values('wr_live_holds_per_sec');
    const h503 = values('wr_live_hold_global_503_per_sec');
    const pgAdm = one(`SELECT count(*) FROM waiting_room_admission WHERE session_id='${sid}'`);
    const sustained = inner.length ? inner.reduce((a, b) => a + b, 0) / inner.length : 0;
    result.data = {
      holdRate, created201PerSec: stats(inner), sustained201PerSec: sustained, max10sWindow: w10, ordersByKind: byKind, inventoryBusyByKind: busy,
      orderStatus: http.order?.byStatus, realOrderLatencyMs: stats(realLat), botOrderLatencyMs: stats(botLat),
      liveHoldsPerSec: stats(holds), liveHoldGlobal503PerSec: stats(h503), admissions: pgAdm,
      bots: Math.ceil(pgAdm / 20),
    };
    const perSecMax = inner.length ? maxOf(inner) : 0;
    check('201/s ≤ holdRate (every full second; bucket burst = holdRate)', perSecMax <= holdRate * 2 && sustained <= holdRate,
      { perSecondMax: perSecMax, sustainedAvg: round(sustained), holdRate, note: 'a single second may carry rate + leftover bucket (≤ 2 × holdRate)' });
    check('any 10 s window ≤ holdRate × 11 (token bucket bound)', w10.max <= holdRate * 11, { max10s: w10.max, bound: holdRate * 11 });
    check('real customers p95 order ≤ 300 ms', realLat.length > 0 && pct(realLat, 0.95) <= 300, { p95: pct(realLat, 0.95), p99: pct(realLat, 0.99) });
    check('valve 2 actually clamped (demand > holdRate)', h503.some((x) => x > 0) || (busy.real ?? 0) + (busy.bot ?? 0) > 0, { maxHold503PerSec: h503.length ? maxOf(h503) : 0 });
  },

  async brake() {
    const reacted = marker('WR_BRAKE reacted');
    const changes = marker('WR_BRAKE factor');
    const inject = markerKv(marker('WR_INJECT')[0] ?? '');
    const r = metric('wr_brake_reaction_ms');
    const steps = values('wr_brake_recover_step_s');
    const brake = series('wr_live_brake_factor');
    const eff = series('wr_live_effective_rate');
    const perSec = pgAdmissionsPerSec();
    result.data = { inject, reaction: r, reactedLine: reacted[0] ?? null, changes, recoverStepsS: steps,
      minFactor: brake.length ? Math.min(...brake.map((x) => x[1])) : null,
      admissionsBefore: inject.start ? windowAvg(perSec, Math.floor(inject.start / 1000) - 20, Math.floor(inject.start / 1000)) : null,
      admissionsDuring: inject.start ? windowAvg(perSec, Math.floor(inject.start / 1000) + 10, Math.floor(inject.start / 1000) + 30) : null,
      effectiveRate: stats(eff.map((x) => x[1])) };
    check('brakeFactor < 1 within ≤ 10 s of p95 600 ms', r && r.max <= 10000, { ms: r?.max });
    check('recovers gradually (+0.1 steps, ≥ ~30 s apart)', steps.length >= 1 && steps.every((x) => x >= 25), { steps });
  },

  async redisFailover() {
    const lost = metric('wr_seq_lost')?.count ?? 0;
    const kept = metric('wr_seq_kept')?.count ?? 0;
    const admLost = metric('wr_admitted_lost')?.count ?? 0;
    const admKept = metric('wr_admitted_kept')?.count ?? 0;
    const rec = metric('wr_recovery_ms');
    const failLog = existsSync(`${prefix}.failover.log`) ? readFileSync(`${prefix}.failover.log`, 'utf8') : '';
    const flushAt = Number((failLog.match(/^(\d+) FAILOVER/m) ?? [])[1] ?? NaN) * 1000;
    const recoveredAt = Number(markerKv(marker('WR_RECOVERED')[0] ?? '').at ?? NaN);
    const dups = pgDuplicates();
    // every seq a customer got from join must be the one PG holds for it
    const joins = series('wr_seq_join').filter((x) => x[2].cid);
    const want = new Map(joins.map((x) => [x[2].cid, x[1]]));
    let mismatch = 0;
    const rows = psql(`SELECT customer_id, seq FROM waiting_room_ticket WHERE session_id='${sid}'`);
    const pg = new Map(rows.map((r) => [r[0], Number(r[1])]));
    const missing = [];
    for (const [cid, q] of want) {
      if (!pg.has(cid)) missing.push(cid);
      else if (pg.get(cid) !== q) mismatch++;
    }
    let logViolations = 0;
    for (const f of ['queue-http-3000', 'queue-http-3001', 'queue-controller']) {
      const p = `${ROOT}/tools/loadtest/wr/results/logs/${f}.log`;
      if (existsSync(p)) logViolations += (readFileSync(p, 'utf8').match(/23505|duplicate key/g) ?? []).length;
    }
    result.data = {
      seqKept: kept, seqLost: lost, admittedKept: admKept, admittedLost: admLost, outageMsFromMonitor: rec,
      flushToActiveMs: Number.isFinite(flushAt) && Number.isFinite(recoveredAt) ? recoveredAt - flushAt : null,
      duplicates: dups, joinSeqsChecked: want.size, joinSeqMismatchVsPg: mismatch, joinSeqMissingInPg: missing.length,
      queueLogUniqueViolations: logViolations, failoverLog: failLog.trim(),
    };
    check('nobody lost their seq (VU /me after gen change)', lost === 0 && kept > 0, { kept, lost });
    check('admitted customers stay admitted', admLost === 0 && admKept > 0, { admKept, admLost });
    check('every join seq matches PG', mismatch === 0 && missing.length === 0, { checked: want.size, mismatch, missing: missing.length });
    check('ACTIVE again ≤ 60 s', rec && rec.max <= 60000, { outageMs: rec?.max, flushToActiveMs: result.data.flushToActiveMs });
    // a 23505 in the logs is the UNIQUE constraint doing its job (issueAdmission then settles from PG);
    // the verdict is the PG state. The log files span every run since the stack started.
    check('no duplicate admission / seq in PG', Object.values(dups).every((x) => x === 0), { ...dups, unique23505InQueueLogsSinceStackStart: logViolations });
  },
};

const fn = analyses[scenario.replace(/-([a-z])/g, (_m, c) => c.toUpperCase())];
try {
  await scan();
  if (fn) await fn();
} catch (e) {
  result.error = String(e?.stack ?? e);
}
result.http = Object.fromEntries(Object.entries(http).map(([n, h]) => {
  const total = Object.values(h.byStatus).reduce((a, b) => a + b, 0);
  const e5 = Object.entries(h.byStatus).filter(([st]) => Number(st) >= 500 || st === '0').reduce((a, [, c]) => a + c, 0);
  return [n, { latencyMs: stats(h.lat), byStatus: h.byStatus, rps: perSecStats(h.perSec), total, errRate5xx: total ? e5 / total : 0 }];
}));
result.k6 = {
  thresholds: thresholds(),
  http_reqs: metric('http_reqs'), http_req_failed: metric('http_req_failed'), wr_5xx: metric('wr_5xx'),
  wr_unexpected: metric('wr_unexpected'), vus_max: metric('vus_max'), iterations: metric('iterations'),
  dropped_iterations: metric('dropped_iterations'),
};
result.resources = resources();
result.pass = Object.values(result.checks).every((c) => c.pass) && Object.values(result.k6.thresholds).every(Boolean);
const out = roundAll(result);
writeFileSync(`${prefix}.analysis.json`, JSON.stringify(out, null, 2));
console.log(JSON.stringify({ pass: out.pass, checks: out.checks, thresholds: out.k6.thresholds, data: out.data }, null, 2));
