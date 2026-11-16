// pnpm dev:seed-session [--replace]: a SCHEDULED session opening in 2 min with the pre-queue open since
// 1 min ago. Writes PG only; the controller seeds Redis on its next tick. Admin routes come in Task 10.
import { randomUUID } from 'node:crypto';
import { createPool } from '../../apps/queue/src/pg/pool.js';
import { WrRepo } from '../../apps/queue/src/pg/repo.js';

if (process.env.NODE_ENV === 'production') {
  console.error('dev:seed-session refuses to run with NODE_ENV=production');
  process.exit(1);
}

const pool = createPool(process.env.DATABASE_URL ?? 'postgres://dticket:dticket@localhost:5432/dticket');
const repo = new WrRepo(pool);
try {
  const live = await repo.liveSession();
  if (live) {
    if (!process.argv.includes('--replace')) {
      console.error(`a live session exists (${live.id}, ${live.state}); pass --replace to end it first`);
      process.exitCode = 1;
    } else {
      await repo.updateSessionState(live.id, 'ENDED');
      console.log(`ended session ${live.id}`);
    }
  }
  if (!process.exitCode) {
    const now = Date.now();
    const s = await repo.createSession({
      prequeueAt: new Date(now - 60_000), opensAt: new Date(now + 120_000),
      rate: Number(process.env.SEED_RATE ?? 70), createdBy: randomUUID(),
    });
    console.log(JSON.stringify(s, null, 2));
  }
} finally {
  await pool.end();
}
