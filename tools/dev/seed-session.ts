// pnpm dev:seed-session [--replace]: a SCHEDULED session opening in 2 min with the pre-queue open since
// 1 min ago, created through AdminService (same validation + audit as POST /admin/v1/waiting-room/sessions).
// Writes PG only; the controller seeds Redis on its next tick.
import { randomUUID } from 'node:crypto';
import { AdminService } from '../../apps/queue/src/admin/admin.service.js';
import { createPool } from '../../apps/queue/src/pg/pool.js';
import { WrRepo } from '../../apps/queue/src/pg/repo.js';
import { createRedis } from '../../apps/queue/src/redis/client.js';
import { WrStore } from '../../apps/queue/src/redis/store.js';

if (process.env.NODE_ENV === 'production') {
  console.error('dev:seed-session refuses to run with NODE_ENV=production');
  process.exit(1);
}

const staffId = process.env.DEV_STAFF_ID ?? randomUUID();
const pool = createPool(process.env.DATABASE_URL ?? 'postgres://dticket:dticket@localhost:5432/dticket');
const redis = createRedis(process.env.REDIS_URL ?? 'redis://localhost:6379');
const repo = new WrRepo(pool);
const admin = new AdminService({ repo, store: new WrStore(redis) });
try {
  const live = await repo.liveSession();
  if (live) {
    if (!process.argv.includes('--replace')) {
      console.error(`a live session exists (${live.id}, ${live.state}); pass --replace to end it first`);
      process.exitCode = 1;
    } else {
      await admin.action(live.id, 'end', staffId, { force: true, reason: 'dev:seed-session --replace' });
      console.log(`ended session ${live.id}`);
    }
  }
  if (!process.exitCode) {
    const now = Date.now();
    const s = await admin.createSession({
      prequeueAt: now - 60_000, opensAt: now + 120_000, rate: Number(process.env.SEED_RATE ?? 70),
    }, staffId);
    console.log(JSON.stringify(s, null, 2));
  }
} finally {
  redis.disconnect();
  await pool.end();
}
