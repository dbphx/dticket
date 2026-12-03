// Invariants after a wr-stress run, read from the compose postgres (docker exec, owner role):
//   I1–I6  inventory (backend/internal/inventory/invariants.sql via tools/invariants, search_path commerce)
//   W1     one live admission per (session, customer): no two admissions of one customer overlap in time
//   W2     concurrent admissions of a session never above its max_active (sweep over redeemed_at / end)
//   W3     no order of a gated event without an admission (created while the event had a live session)
//   W4     an order's admission belongs to the order's customer and to a session of the order's event queue,
//          and the order was created before the admission expired
//   W5     one purchase per admission (GO-API-106: PAID ends the turn): at most one PAID/REFUNDED order per jti.
//          Orders marked admission_dup (duplicates from before GO-API-124's unique index, kept by its migration) are
//          left out and listed on their own line.
// W2–W5 are limited to the [TEST-WR] events unless --all.
//   node invariants-check.mjs [--all]
import { execFileSync } from 'node:child_process';
import { invariantsUnionSql } from '../../invariants/invariants.mjs';

const all = process.argv.includes('--all');
const psql = (sql, searchPath = 'commerce') => execFileSync('docker', ['exec', '-i', 'dticket-full-postgres-1', 'psql', '-U', 'dticket', '-d', 'dticket',
  '-X', '-A', '-t', '-v', 'ON_ERROR_STOP=1', '-c', `SET search_path=${searchPath}; ${sql}`], { maxBuffer: 64 << 20 }).toString().split('\n').filter((l) => l && l !== 'SET');

const testEvents = all ? 'true' : `e.title LIKE '[TEST-WR]%'`;
const evIds = `(SELECT e.id FROM catalog.event e WHERE ${testEvents})`;
const checks = {
  'I1–I6 inventory': invariantsUnionSql(),
  'W1 overlapping admissions of one customer': `
    SELECT a1.session_id || ' ' || a1.customer_id || ' ' || a1.jti || ' overlaps ' || a2.jti
    FROM waitingroom.waiting_room_admission a1 JOIN waitingroom.waiting_room_admission a2
      ON a2.session_id = a1.session_id AND a2.customer_id = a1.customer_id AND a2.jti <> a1.jti
     AND a2.redeemed_at > a1.redeemed_at
     AND a2.redeemed_at < LEAST(COALESCE(a1.released_at, 'infinity'), COALESCE(a1.revoked_at, 'infinity'), a1.expires_at)
    JOIN waitingroom.waiting_room_session s ON s.id = a1.session_id WHERE s.event_id IN ${evIds}`,
  'W2 concurrent admissions above max_active': `
    WITH ev AS (
      SELECT a.session_id, a.redeemed_at AS t, 1 AS d FROM waitingroom.waiting_room_admission a
      UNION ALL
      SELECT a.session_id, LEAST(COALESCE(a.released_at, 'infinity'), COALESCE(a.revoked_at, 'infinity'), a.expires_at), -1
      FROM waitingroom.waiting_room_admission a),
    run AS (SELECT session_id, t, sum(d) OVER (PARTITION BY session_id ORDER BY t, d ROWS UNBOUNDED PRECEDING) AS n FROM ev),
    peak AS (SELECT session_id, max(n) AS peak FROM run GROUP BY 1)
    SELECT s.id || ' peak ' || p.peak || ' > max_active ' || s.max_active FROM peak p JOIN waitingroom.waiting_room_session s ON s.id = p.session_id
    WHERE s.event_id IN ${evIds} AND s.max_active IS NOT NULL AND p.peak > s.max_active`,
  'W3 orders of a gated event without admission': `
    SELECT o.id || ' ' || o.status || ' ' || o.created_at FROM commerce.orders o
    WHERE o.event_id IN ${evIds} AND o.admission_jti IS NULL AND EXISTS (
      SELECT 1 FROM waitingroom.waiting_room_session s WHERE s.event_id = o.event_id AND s.created_at < o.created_at
        AND (s.state <> 'ENDED' OR s.updated_at > o.created_at))`,
  'W4 order admission of another customer / queue / expired': `
    SELECT o.id || ' jti ' || o.admission_jti || ' ' || CASE WHEN a.jti IS NULL THEN 'unknown jti' WHEN a.customer_id <> o.customer_id THEN 'other customer'
      WHEN s.event_id IS DISTINCT FROM o.event_id THEN 'other queue' ELSE 'created after admission expiry' END
    FROM commerce.orders o LEFT JOIN waitingroom.waiting_room_admission a ON a.jti::text = o.admission_jti
    LEFT JOIN waitingroom.waiting_room_session s ON s.id = a.session_id
    WHERE o.event_id IN ${evIds} AND o.admission_jti IS NOT NULL
      AND (a.jti IS NULL OR a.customer_id <> o.customer_id OR s.event_id IS DISTINCT FROM o.event_id OR o.created_at > a.expires_at)`,
  'W5 more than one purchase per admission': `
    SELECT o.admission_jti || ' ' || count(*) || ' paid orders: ' || string_agg(o.id::text, ',') FROM commerce.orders o
    WHERE o.event_id IN ${evIds} AND o.admission_jti IS NOT NULL AND o.status IN ('PAID', 'REFUNDED') AND NOT o.admission_dup
    GROUP BY o.admission_jti HAVING count(*) > 1`,
};
// informational: the duplicates the GO-API-124 migration kept (never a failure)
const kept = psql(`SELECT o.admission_jti || ' ' || o.id FROM commerce.orders o WHERE o.event_id IN ${evIds} AND o.admission_dup`);
console.log(`info W5 duplicates kept from before the unique index (admission_dup): ${kept.length}${kept.length ? ' — ' + kept.join('; ') : ''}`);
let bad = 0;
for (const [name, sql] of Object.entries(checks)) {
  let rows;
  try {
    rows = psql(sql);
  } catch (e) {
    console.log(`ERROR ${name}: ${String(e.stderr || e).slice(0, 300)}`);
    bad++;
    continue;
  }
  console.log(`${rows.length ? 'FAIL' : 'ok  '} ${name}: ${rows.length} row(s)`);
  for (const r of rows.slice(0, 10)) console.log(`       ${r}`);
  if (rows.length) bad++;
}
const n = psql('SELECT count(*) FROM commerce.orders')[0];
console.log(`commerce.orders count now: ${n}`);
process.exitCode = bad ? 1 : 0;
