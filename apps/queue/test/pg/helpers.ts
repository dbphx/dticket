import { randomUUID } from 'node:crypto';
import { Pool } from 'pg';
import { startPg, type TestService } from '@dticket/testkit';
import { migrate } from '@dticket/db';
import type { TicketRow } from '../../src/pg/types.js';

export interface PgCtx {
  svc: TestService;
  pool: Pool;
}

export async function startPgCtx(): Promise<PgCtx> {
  const svc = await startPg();
  await migrate(svc.url);
  return { svc, pool: new Pool({ connectionString: svc.url }) };
}

export async function stopPgCtx(c: PgCtx): Promise<void> {
  await c.pool.end();
  await c.svc.stop();
}

export async function truncateAll(pool: Pool): Promise<void> {
  await pool.query(
    `TRUNCATE waiting_room_ticket, waiting_room_admission, waiting_room_revocation,
      waiting_room_serving_log, waiting_room_open_batch, waiting_room_flag, audit_log,
      outbox, waiting_room_outbox_cursor, waiting_room_session CASCADE`,
  );
}

export async function seedSession(pool: Pool, over: { state?: string; queueId?: string } = {}): Promise<string> {
  const id = randomUUID();
  await pool.query(
    `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate, created_by)
     VALUES ($1, $2, $3, $4, now(), now(), 70, $5)`,
    [id, over.queueId ?? 'main', Math.floor(Math.random() * 1e9), over.state ?? 'ACTIVE', randomUUID()],
  );
  return id;
}

export function ticket(over: Partial<TicketRow> = {}): TicketRow {
  const t = new Date();
  return {
    customerId: randomUUID(), seq: 1, status: 'WAITING', firstTryAtClock: null,
    joinedAt: t, updatedAt: t, clientIp: null, deviceHash: null, ...over,
  };
}
