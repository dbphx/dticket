// pnpm dev:seed-session [--replace]: a SCHEDULED session opening in 2 min with the pre-queue open since
// 1 min ago, created through the queue's admin API (POST /admin/v1/waiting-room/sessions on queue-http,
// mock staff auth `X-Dev-Staff`), so it gets the same validation + audit as any staff write.
// Needs queue-http running (`pnpm dev`); writes PG only, the controller seeds Redis on its next tick.
import { randomUUID } from 'node:crypto';

if (process.env.NODE_ENV === 'production' || process.env.APP_ENV === 'production') {
  console.error('dev:seed-session refuses to run with NODE_ENV=production or APP_ENV=production');
  process.exit(1);
}

const base = process.env.QUEUE_HTTP_URL ?? `http://localhost:${process.env.QUEUE_HTTP_PORT ?? 3000}`;
const path = '/admin/v1/waiting-room/sessions';
const staffId = process.env.DEV_STAFF_ID ?? randomUUID();

interface Session { id: string; state: string }

async function call<T>(method: string, url: string, body?: unknown): Promise<T> {
  const res = await fetch(`${base}${url}`, {
    method,
    headers: { 'content-type': 'application/json', 'x-dev-staff': staffId },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const text = await res.text();
  if (!res.ok) throw new Error(`${method} ${url} → ${res.status} ${text}`);
  return (text ? JSON.parse(text) : undefined) as T;
}

try {
  const { sessions } = await call<{ sessions: Session[] }>('GET', path);
  const live = sessions.find((s) => s.state !== 'ENDED');
  if (live) {
    if (!process.argv.includes('--replace')) {
      console.error(`a live session exists (${live.id}, ${live.state}); pass --replace to end it first`);
      process.exit(1);
    }
    await call('POST', `${path}/${live.id}/actions/end`, { force: true, reason: 'dev:seed-session --replace' });
    console.log(`ended session ${live.id}`);
  }
  const now = Date.now();
  const s = await call<Session>('POST', path, {
    prequeueAt: now - 60_000, opensAt: now + 120_000, rate: Number(process.env.SEED_RATE ?? 70),
  });
  console.log(JSON.stringify(s, null, 2));
} catch (e) {
  console.error(e instanceof Error ? e.message : e);
  process.exitCode = 1;
}
