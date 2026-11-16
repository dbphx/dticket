// pnpm dev:order-paid <customerId>: what spec 02 writes when an order is paid. The controller's
// OrderConsumer (§7.6) picks it up within ~1 s and frees that customer's checkout slot.
import { randomUUID } from 'node:crypto';
import { insertOrderEvent } from '../../apps/queue/src/adapters/order-events.js';
import { createPool } from '../../apps/queue/src/pg/pool.js';

if (process.env.NODE_ENV === 'production') {
  console.error('dev:order-paid refuses to run with NODE_ENV=production');
  process.exit(1);
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const customerId = process.argv[2];
if (!customerId || !UUID.test(customerId)) {
  console.error('usage: pnpm dev:order-paid <customerId (uuid)>');
  process.exit(1);
}

const pool = createPool(process.env.DATABASE_URL ?? 'postgres://dticket:dticket@localhost:5432/dticket');
try {
  const orderId = randomUUID();
  const id = await insertOrderEvent(pool, 'order.paid', { orderId, customerId: customerId.toLowerCase() });
  console.log(JSON.stringify({ outboxId: id, type: 'order.paid', orderId, customerId }));
} finally {
  await pool.end();
}
