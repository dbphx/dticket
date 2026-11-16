// pnpm dev:failover [--flush]: simulate an ElastiCache failover (§9.1). --flush first wipes Redis (data
// loss), then the FAILOVER event goes to queue-http's POST /internal/redis-events like the SNS hook would.
// The controller recovers from PG on its next tick.
import { createRedis } from '../../apps/queue/src/redis/client.js';

if (process.env.NODE_ENV === 'production') {
  console.error('dev:failover refuses to run with NODE_ENV=production');
  process.exit(1);
}

const base = process.env.QUEUE_HTTP_URL ?? `http://localhost:${process.env.QUEUE_HTTP_PORT ?? 3000}`;
const token = process.env.INTERNAL_TOKEN;
if (!token) {
  console.error('INTERNAL_TOKEN is not set (see .env.example)');
  process.exit(1);
}

if (process.argv.includes('--flush')) {
  const redis = createRedis(process.env.REDIS_URL ?? 'redis://localhost:6379');
  try {
    await redis.flushall();
    console.log('redis: FLUSHALL');
  } finally {
    redis.disconnect();
  }
}
const res = await fetch(`${base}/internal/redis-events`, {
  method: 'POST',
  headers: { 'content-type': 'application/json', 'x-internal-token': token },
  body: JSON.stringify({ type: 'FAILOVER' }),
});
console.log(`POST /internal/redis-events → ${res.status} ${await res.text()}`);
if (!res.ok) process.exitCode = 1;
