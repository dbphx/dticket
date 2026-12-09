// pnpm dev:order-paid <customerId> [admissionJti]: what commerce writes when an order is paid (an `order.paid` row,
// with its key, in `commerce.outbox` on commerce's own database, GO-API-147). commerce's relay publishes it to
// dticket.commerce.order.v1 and the queue controller's consumer group waitingroom.orders (plan services-split
// Task 13) frees the checkout slot within ~1 s: the admission admissionJti names, in its own queue, or without one
// the customer's admission in `main`.
import { randomUUID } from 'node:crypto';
import pg from 'pg';

if (process.env.NODE_ENV === 'production' || process.env.APP_ENV === 'production') {
  console.error('dev:order-paid refuses to run with NODE_ENV=production or APP_ENV=production');
  process.exit(1);
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const [customerId, admissionJti] = process.argv.slice(2);
if (!customerId || !UUID.test(customerId) || (admissionJti !== undefined && !UUID.test(admissionJti))) {
  console.error('usage: pnpm dev:order-paid <customerId (uuid)> [admissionJti (uuid)]');
  process.exit(1);
}

// commerce's own database (GO-API-147): the owner DSN of .env.example (pg-commerce on :5441) unless set
const client = new pg.Client({ connectionString: process.env.COMMERCE_OWNER_DATABASE_URL ?? 'postgres://dticket:dticket@localhost:5441/commerce' });
await client.connect();
try {
  const id = randomUUID();
  const orderId = randomUUID();
  const payload: Record<string, string> = { orderId, customerId: customerId.toLowerCase() };
  if (admissionJti) payload.admissionJti = admissionJti.toLowerCase();
  await client.query(`INSERT INTO commerce.outbox (id, aggregate, key, type, payload) VALUES ($1, 'order', $3, 'order.paid', $2)`,
    [id, JSON.stringify(payload), orderId]);
  console.log(JSON.stringify({ outboxId: id, type: 'order.paid', orderId, customerId, admissionJti: admissionJti ?? null }));
} finally {
  await client.end();
}
