// Streams a k6 --out json(.gz) file: answers per (route, status, code) from the wr_answers counter, latency
// percentiles of http_req_duration per request name, network errors, and the per-second request / 5xx series
// (worst seconds). Usage: node analyze.mjs results/<run>.json.gz
import { createReadStream } from 'node:fs';
import { createGunzip } from 'node:zlib';
import { createInterface } from 'node:readline';

const file = process.argv[2];
let input = createReadStream(file);
if (file.endsWith('.gz')) input = input.pipe(createGunzip());
const rl = createInterface({ input, crlfDelay: Infinity });

const answers = new Map();
const dur = new Map();
const perSec = new Map();
const custom = new Map();
for await (const line of rl) {
  if (!line.startsWith('{"metric"') || !line.includes('"type":"Point"')) continue;
  let p;
  try {
    p = JSON.parse(line);
  } catch {
    continue;
  }
  const t = p.data.tags || {};
  if (p.metric === 'wr_answers') {
    const k = `${t.route} ${t.st} ${t.code || ''}`.trim();
    answers.set(k, (answers.get(k) || 0) + p.data.value);
    const sec = p.data.time.slice(0, 19);
    const s = perSec.get(sec) || { n: 0, e5: 0, s0: 0 };
    s.n++;
    if (t.st === '0') s.s0++;
    else if (Number(t.st) >= 500) s.e5++;
    perSec.set(sec, s);
  } else if (p.metric === 'http_req_duration') {
    const k = t.name || t.url;
    if (!dur.has(k)) dur.set(k, []);
    dur.get(k).push(p.data.value);
  } else if (p.metric.startsWith('wrs_')) {
    const k = `${p.metric}${t.kind ? `{${t.kind}}` : ''}`;
    if (!custom.has(k)) custom.set(k, []);
    custom.get(k).push(p.data.value);
  }
}
const pct = (a, q) => a[Math.min(a.length - 1, Math.floor(q * a.length))];
console.log('== answers (route status code: count)');
for (const [k, v] of [...answers].sort()) console.log(`  ${k}: ${v}`);
console.log('== http_req_duration ms (name: n p50 p95 p99 max)');
for (const [k, a] of [...dur].sort()) {
  a.sort((x, y) => x - y);
  console.log(`  ${k}: n=${a.length} p50=${pct(a, 0.5).toFixed(0)} p95=${pct(a, 0.95).toFixed(0)} p99=${pct(a, 0.99).toFixed(0)} max=${a[a.length - 1].toFixed(0)}`);
}
if (custom.size) {
  console.log('== custom metrics (n sum p50 p95 max)');
  for (const [k, a] of [...custom].sort()) {
    a.sort((x, y) => x - y);
    console.log(`  ${k}: n=${a.length} sum=${a.reduce((s, x) => s + x, 0)} p50=${pct(a, 0.5)} p95=${pct(a, 0.95)} max=${a[a.length - 1]}`);
  }
}
const secs = [...perSec].sort();
const bad = secs.filter(([, s]) => s.e5 + s.s0 > 0);
console.log(`== seconds: ${secs.length}, with 5xx/net errors: ${bad.length}; peak req/s ${Math.max(0, ...secs.map(([, s]) => s.n))}`);
for (const [k, s] of bad.sort((a, b) => b[1].e5 + b[1].s0 - (a[1].e5 + a[1].s0)).slice(0, 10)) console.log(`  ${k} n=${s.n} 5xx=${s.e5} net=${s.s0}`);
