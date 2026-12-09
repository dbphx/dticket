// dev:autoscale last step: data checks for the run's show (read-only SQL against the dev databases: commerce and
// ticketing, one query per database, joined here; tools/dev/servicedb.mjs).
//   I1-I6 + the rest of backend/internal/inventory/invariants.sql (whole database, as e2e does), M1-M3 of
//   backend/internal/payments/apply.go scoped to the show (same queries as e2e/scale/scale.spec.ts), no order with
//   two PAID transitions or two SUCCEEDED attempts, ticket_type sold_count = tickets in PAID orders = issued tickets,
//   held_count 0 once no PENDING_PAYMENT order is left. usage: node verify.mjs <run.json> [out.json]
import { readFileSync, writeFileSync } from 'node:fs';
import pg from 'pg';
import { invariantsUnionSql } from '../../invariants/invariants.mjs';
import { ownerClient } from '../servicedb.mjs';

const run = JSON.parse(readFileSync(process.argv[2], 'utf8'));
const s = `'${run.showId}'`;
const db = ownerClient(pg, 'commerce');
const tdb = ownerClient(pg, 'ticketing');
await Promise.all([db.connect(), tdb.connect()]);
const col = async (sql, c = db) => (await c.query(sql)).rows.map((r) => Object.values(r)[0]);
const one = async (sql, c = db) => String((await col(sql, c))[0]);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// let in-flight work settle: pending orders expire / finish, tickets get issued from order.paid
const deadline = Date.now() + Number(process.env.SETTLE_S ?? 240) * 1000;
let paidItems = 0, issued = 0, pending = 0;
for (;;) {
  pending = Number(await one(`SELECT count(*) FROM commerce.orders WHERE show_id = ${s} AND status = 'PENDING_PAYMENT'`));
  paidItems = Number(await one(`SELECT count(i.id) FROM commerce.order_item i JOIN commerce.orders o ON o.id = i.order_id WHERE o.show_id = ${s} AND o.status IN ('PAID','FULFILLED')`));
  issued = Number(await one(`SELECT count(*) FROM ticketing.ticket WHERE show_id = ${s}`, tdb));
  if ((pending === 0 && issued >= paidItems) || Date.now() > deadline) break;
  await sleep(5000);
}

const money = `
SELECT 'M1 paid order without its SUCCEEDED attempt: ' || o.id FROM commerce.orders o
  WHERE o.show_id = ${s} AND o.status IN ('PAID','FULFILLED','PARTIALLY_REFUNDED','REFUNDED')
    AND NOT EXISTS (SELECT 1 FROM commerce.payment_attempt a WHERE a.id = o.paid_attempt_id AND a.status = 'SUCCEEDED')
UNION ALL
SELECT 'M2 extra SUCCEEDED attempt without a refund: ' || a.id FROM commerce.payment_attempt a JOIN commerce.orders o ON o.id = a.order_id
  WHERE o.show_id = ${s} AND a.status = 'SUCCEEDED' AND a.id IS DISTINCT FROM o.paid_attempt_id
    AND NOT EXISTS (SELECT 1 FROM commerce.refund r WHERE r.payment_attempt_id = a.id)
UNION ALL
SELECT 'M3 money without ticket: ' || a.id FROM commerce.payment_attempt a JOIN commerce.orders o ON o.id = a.order_id
  WHERE o.show_id = ${s} AND a.status = 'SUCCEEDED' AND o.status IN ('PENDING_PAYMENT','EXPIRED','CANCELLED')
    AND NOT EXISTS (SELECT 1 FROM commerce.refund r WHERE r.payment_attempt_id = a.id AND r.status <> 'REJECTED')
UNION ALL
SELECT 'PAID twice (status history): ' || order_id || ' x' || n FROM (
  SELECT h.order_id, count(*) n FROM commerce.order_status_history h JOIN commerce.orders o ON o.id = h.order_id
  WHERE o.show_id = ${s} AND h.to_status = 'PAID' GROUP BY h.order_id HAVING count(*) > 1) t
UNION ALL
SELECT 'two SUCCEEDED attempts: ' || order_id FROM (
  SELECT a.order_id FROM commerce.payment_attempt a JOIN commerce.orders o ON o.id = a.order_id
  WHERE o.show_id = ${s} AND a.status = 'SUCCEEDED' GROUP BY a.order_id HAVING count(*) > 1) t`;

// ticket count = item count per paid order: items from commerce, tickets from ticketing
const items = (await db.query(`SELECT o.id::text AS id, (SELECT count(*) FROM commerce.order_item WHERE order_id = o.id)::int AS n
  FROM commerce.orders o WHERE o.show_id = ${s} AND o.status IN ('PAID','FULFILLED')`)).rows;
const ticketsOf = new Map((await tdb.query(`SELECT order_id::text AS id, count(*)::int AS n FROM ticketing.ticket WHERE show_id = ${s} GROUP BY 1`)).rows
  .map((r) => [r.id, r.n]));
const ticketMismatch = items.filter((o) => (ticketsOf.get(o.id) ?? 0) !== o.n).map((o) => `ticket count != item count: ${o.id}`);

const violations = [...(await col(invariantsUnionSql())), ...(await col(money)), ...ticketMismatch];
// the ticket type is bucketed (inventory_buckets): the live counters are the sum over its buckets (as analyze.mjs reads them)
const tt = (await db.query(`SELECT capacity,
  coalesce((SELECT sum(sold_count) FROM commerce.ticket_type_bucket WHERE ticket_type_id = t.id), sold_count) AS sold_count,
  coalesce((SELECT sum(held_count) FROM commerce.ticket_type_bucket WHERE ticket_type_id = t.id), held_count) AS held_count
  FROM commerce.ticket_type t WHERE id = '${run.ttId}'`)).rows[0];
const byStatus = Object.fromEntries((await db.query(`SELECT status, count(*)::int n FROM commerce.orders WHERE show_id = ${s} GROUP BY status`)).rows.map((r) => [r.status, r.n]));
const ordersTotal = Number(await one('SELECT count(*) FROM commerce.orders'));
await Promise.all([db.end(), tdb.end()]);

const checks = {
  ticketsSold: Number(tt.sold_count), capacity: Number(tt.capacity), held: Number(tt.held_count), paidItems, ticketsIssued: issued, pendingOrders: pending,
  soldEqualsCapacity: Number(tt.sold_count) === Number(tt.capacity),
  soldEqualsPaidItems: Number(tt.sold_count) === paidItems,
  issuedEqualsPaidItems: issued === paidItems,
  heldZero: Number(tt.held_count) === 0,
};
const out = { violations, violationCount: violations.length, ordersByStatus: byStatus, ordersTotalAfter: ordersTotal, ...checks };
if (process.argv[3]) writeFileSync(process.argv[3], JSON.stringify(out, null, 1));
console.log(JSON.stringify(out));
process.exitCode = violations.length || !checks.soldEqualsCapacity || !checks.soldEqualsPaidItems || !checks.issuedEqualsPaidItems || !checks.heldZero ? 1 : 0;
