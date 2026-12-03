// dev:autoscale: from hpa.csv (ts_epoch,service,current,desired,cpu%) print max pods per service and the time back to 1.
//   usage: node summarize.mjs <hpa.csv> <k6EndEpoch> [out.json]
import { readFileSync, writeFileSync } from 'node:fs';
const [csv, endArg, outFile] = process.argv.slice(2);
const k6End = Number(endArg);
const rows = readFileSync(csv, 'utf8').trim().split('\n').slice(1).map((l) => { const [t, svc, cur, des, cpu] = l.split(','); return { t: Number(t), svc, cur: Number(cur), des: Number(des), cpu }; });
const t0 = Math.min(...rows.map((r) => r.t));
const res = {};
for (const svc of [...new Set(rows.map((r) => r.svc))].sort()) {
  const r = rows.filter((x) => x.svc === svc);
  const max = Math.max(...r.map((x) => x.cur));
  const peak = r.find((x) => x.cur === max);
  const after = r.filter((x) => x.t >= k6End);
  // first sample after k6 ended from which the service stays at its minimum (1) to the end of the log
  let back = null;
  for (let i = after.length - 1; i >= 0 && after[i].cur === 1; i--) back = after[i].t;
  const peakAfterEnd = after.length ? Math.max(...after.map((x) => x.cur)) : 0;
  res[svc] = { maxPods: max, firstAtMaxSec: peak.t - t0, backToOneSecAfterK6End: max === 1 ? 0 : back === null ? null : back - k6End, endPods: r[r.length - 1].cur, peakAfterK6End: peakAfterEnd };
}
const lines = Object.entries(res).map(([s, v]) => `${s.padEnd(13)} max ${v.maxPods}  at +${v.firstAtMaxSec}s  back to 1: ${v.backToOneSecAfterK6End === null ? 'NOT YET' : `${v.backToOneSecAfterK6End}s after k6 end`}  (end ${v.endPods})`);
console.log(lines.join('\n'));
if (outFile) writeFileSync(outFile, JSON.stringify(res, null, 1));
