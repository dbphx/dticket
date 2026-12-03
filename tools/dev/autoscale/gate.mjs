// dev:autoscale pass gate: every criterion of the run, read from one results directory; exit 1 when any is missed.
//   usage: node gate.mjs <resultsDir> [scaledownLimitS=600]
//   pods.json (summarize.mjs)  commerce AND queue-http reached more than 1 pod; every HPA ended at 1 pod, within the limit
//   verify.json (verify.mjs)   0 violations; sold = capacity = paid = issued; held 0
//   k6                         k6.rc (the exit code of k6, written by run.sh) is 0, and the thresholds are re-read from k6-brief.json:
//                              journey_5xx < 1 %, unexpected journeys < 0.1 % (k6.rc absent: only the brief is checked)
import { existsSync, readFileSync } from 'node:fs';
import { join } from 'node:path';

const dir = process.argv[2];
const limit = Number(process.argv[3] ?? 600);
const read = (f) => JSON.parse(readFileSync(join(dir, f), 'utf8'));
const pods = read('pods.json');
const v = read('verify.json');
const brief = read('k6-brief.json');
const fails = [];
const check = (ok, what) => { console.log(`${ok ? 'ok  ' : 'FAIL'} ${what}`); if (!ok) fails.push(what); };

for (const svc of ['commerce', 'queue-http']) {
  check(pods[svc] !== undefined && pods[svc].maxPods > 1, `${svc} scaled above 1 pod (max ${pods[svc]?.maxPods ?? 'missing'})`);
}
for (const [svc, p] of Object.entries(pods)) {
  check(p.endPods === 1 && p.backToOneSecAfterK6End !== null && p.backToOneSecAfterK6End <= limit, `${svc} back at 1 pod within ${limit}s of k6 end (end ${p.endPods}, after ${p.backToOneSecAfterK6End}s)`);
}
check(v.violationCount === 0, `0 invariant violations (${v.violationCount})`);
check(v.soldEqualsCapacity, `tickets sold = capacity (${v.ticketsSold}/${v.capacity})`);
check(v.soldEqualsPaidItems && v.issuedEqualsPaidItems, `sold ${v.ticketsSold} = paid ${v.paidItems} = issued ${v.ticketsIssued}`);
check(v.heldZero && v.pendingOrders === 0, `nothing held (held ${v.held}, pending orders ${v.pendingOrders})`);
if (existsSync(join(dir, 'k6.rc'))) {
  const rc = Number(readFileSync(join(dir, 'k6.rc'), 'utf8').trim());
  check(rc === 0, `k6 exit code 0 (${rc})`);
}
check(brief.fiveXxRate < 0.01, `journey 5xx rate < 1 % (${(brief.fiveXxRate * 100).toFixed(2)} %)`);
const failedShare = brief.journeys ? brief.unexpected / brief.journeys : 0;
check(failedShare < 0.001, `unexpected journeys < 0.1 % (${brief.unexpected} of ${brief.journeys})`);
console.log(fails.length ? `GATE FAILED: ${fails.length} criteria missed` : 'GATE PASSED');
process.exit(fails.length ? 1 : 0);
