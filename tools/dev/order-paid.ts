// pnpm dev:order-paid <customerId>: what commerce writes when an order is paid (an `order.paid` row, with its
// key, in `commerce.outbox` since plan services-split Task 12; qualified, since every service schema has an
// outbox of its own and the dticket role's search_path keeps public first). The controller's OrderConsumer (§7.6) picks it up within ~1 s and frees that customer's checkout slot.
import { randomUUID } from 'node:crypto';
import pg from 'pg';

if (process.env.NODE_ENV === 'production' || process.env.APP_ENV === 'production') {
  console.error('dev:order-paid refuses to run with NODE_ENV=production or APP_ENV=production');
  process.exit(1);
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const customerId = process.argv[2];
if (!customerId || !UUID.test(customerId)) {
  console.error('usage: pnpm dev:order-paid <customerId (uuid)>');
  process.exit(1);
}

const client = new pg.Client({ connectionString: process.env.DATABASE_URL ?? 'postgres://dticket:dticket@localhost:5432/dticket' });
await client.connect();
try {
  const id = randomUUID();
  const orderId = randomUUID();
  await client.query(`INSERT INTO commerce.outbox (id, aggregate, key, type, payload) VALUES ($1, 'order', $3, 'order.paid', $2)`,
    [id, JSON.stringify({ orderId, customerId: customerId.toLowerCase() }), orderId]);
  console.log(JSON.stringify({ outboxId: id, type: 'order.paid', orderId, customerId }));
} finally {
  await client.end();
}
