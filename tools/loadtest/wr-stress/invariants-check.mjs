// Invariants after a wr-stress run, read from the compose instances (docker exec, owner role; one database per query,
// GO-API-147: catalog, commerce and waitingroom are separate databases, so the cross-service checks read each side
// on its own database and join here; tools/dev/servicedb.mjs, COMPOSE_PROJECT default dticket-full):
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
import { invariantsUnionSql } from '../../invariants/invariants.mjs';
import { dockerPsql, sqlList } from '../../dev/servicedb.mjs';

const all = process.argv.includes('--all');
const psql = (db, sql) => dockerPsql(db, sql, { separator: '\t' });
/** Timestamps as epoch microseconds (exact, comparable in JS); NULL as ''. */
const us = (col) => `coalesce((extract(epoch FROM ${col}) * 1000000)::bigint::text, '')`;

// the events in scope, from catalog; the other databases get them as a literal list
const evIds = psql('catalog', `SELECT e.id FROM catalog.event e WHERE ${all ? 'true' : `e.title LIKE '[TEST-WR]%'`}`);
const evList = `(${sqlList(evIds)})`;

const checks = {
  'I1–I6 inventory': () => psql('commerce', invariantsUnionSql()),
  'W1 overlapping admissions of one customer': () => psql('waitingroom', `
    SELECT a1.session_id || ' ' || a1.customer_id || ' ' || a1.jti || ' overlaps ' || a2.jti
    FROM waitingroom.waiting_room_admission a1 JOIN waitingroom.waiting_room_admission a2
      ON a2.session_id = a1.session_id AND a2.customer_id = a1.customer_id AND a2.jti <> a1.jti
     AND a2.redeemed_at > a1.redeemed_at
     AND a2.redeemed_at < LEAST(COALESCE(a1.released_at, 'infinity'), COALESCE(a1.revoked_at, 'infinity'), a1.expires_at)
    JOIN waitingroom.waiting_room_session s ON s.id = a1.session_id WHERE s.event_id IN ${evList}`),
  'W2 concurrent admissions above max_active': () => psql('waitingroom', `
    WITH ev AS (
      SELECT a.session_id, a.redeemed_at AS t, 1 AS d FROM waitingroom.waiting_room_admission a
      UNION ALL
      SELECT a.session_id, LEAST(COALESCE(a.released_at, 'infinity'), COALESCE(a.revoked_at, 'infinity'), a.expires_at), -1
      FROM waitingroom.waiting_room_admission a),
    run AS (SELECT session_id, t, sum(d) OVER (PARTITION BY session_id ORDER BY t, d ROWS UNBOUNDED PRECEDING) AS n FROM ev),
    peak AS (SELECT session_id, max(n) AS peak FROM run GROUP BY 1)
    SELECT s.id || ' peak ' || p.peak || ' > max_active ' || s.max_active FROM peak p JOIN waitingroom.waiting_room_session s ON s.id = p.session_id
    WHERE s.event_id IN ${evList} AND s.max_active IS NOT NULL AND p.peak > s.max_active`),
  'W3 orders of a gated event without admission': () => {
    // a session of the order's event, created before the order, live then (not ENDED, or ended after the order)
    const sessions = psql('waitingroom', `SELECT s.event_id, ${us('s.created_at')}, s.state, ${us('s.updated_at')}
      FROM waitingroom.waiting_room_session s WHERE s.event_id IN ${evList}`).map((l) => l.split('\t'));
    const orders = psql('commerce', `SELECT o.id, o.status, o.created_at::text, o.event_id, ${us('o.created_at')}
      FROM commerce.orders o WHERE o.event_id IN ${evList} AND o.admission_jti IS NULL`).map((l) => l.split('\t'));
    return orders.filter(([, , , ev, at]) => sessions.some(([sev, created, state, updated]) => sev === ev && BigInt(created) < BigInt(at)
      && (state !== 'ENDED' || BigInt(updated) > BigInt(at)))).map(([id, status, created]) => `${id} ${status} ${created}`);
  },
  'W4 order admission of another customer / queue / expired': () => {
    const orders = psql('commerce', `SELECT o.id, o.admission_jti, o.customer_id, o.event_id, ${us('o.created_at')}
      FROM commerce.orders o WHERE o.event_id IN ${evList} AND o.admission_jti IS NOT NULL`).map((l) => l.split('\t'));
    const jtis = [...new Set(orders.map(([, jti]) => jti))];
    const adm = new Map();
    for (let i = 0; i < jtis.length; i += 5000) { // the admissions by jti (any session: a wrong queue is a finding)
      for (const l of psql('waitingroom', `SELECT a.jti::text, a.customer_id, coalesce(s.event_id::text, ''), ${us('a.expires_at')}
        FROM waitingroom.waiting_room_admission a LEFT JOIN waitingroom.waiting_room_session s ON s.id = a.session_id
        WHERE a.jti::text IN (${sqlList(jtis.slice(i, i + 5000))})`)) {
        const [jti, customer, event, expires] = l.split('\t');
        adm.set(jti, { customer, event, expires });
      }
    }
    const out = [];
    for (const [id, jti, customer, event, at] of orders) {
      const a = adm.get(jti);
      const why = !a ? 'unknown jti' : a.customer !== customer ? 'other customer' : a.event !== event ? 'other queue'
        : BigInt(at) > BigInt(a.expires) ? 'created after admission expiry' : null;
      if (why) out.push(`${id} jti ${jti} ${why}`);
    }
    return out;
  },
  'W5 more than one purchase per admission': () => psql('commerce', `
    SELECT o.admission_jti || ' ' || count(*) || ' paid orders: ' || string_agg(o.id::text, ',') FROM commerce.orders o
    WHERE o.event_id IN ${evList} AND o.admission_jti IS NOT NULL AND o.status IN ('PAID', 'REFUNDED') AND NOT o.admission_dup
    GROUP BY o.admission_jti HAVING count(*) > 1`),
};
// informational: the duplicates the GO-API-124 migration kept (never a failure)
const kept = psql('commerce', `SELECT o.admission_jti || ' ' || o.id FROM commerce.orders o WHERE o.event_id IN ${evList} AND o.admission_dup`);
console.log(`info W5 duplicates kept from before the unique index (admission_dup): ${kept.length}${kept.length ? ' — ' + kept.join('; ') : ''}`);
let bad = 0;
for (const [name, run] of Object.entries(checks)) {
  let rows;
  try {
    rows = run();
  } catch (e) {
    console.log(`ERROR ${name}: ${String(e.stderr || e).slice(0, 300)}`);
    bad++;
    continue;
  }
  console.log(`${rows.length ? 'FAIL' : 'ok  '} ${name}: ${rows.length} row(s)`);
  for (const r of rows.slice(0, 10)) console.log(`       ${r}`);
  if (rows.length) bad++;
}
const n = psql('commerce', 'SELECT count(*) FROM commerce.orders')[0];
console.log(`commerce.orders count now: ${n}`);
process.exitCode = bad ? 1 : 0;
