import { randomUUID } from 'node:crypto';
import pg from 'pg';
import { afterAll, beforeAll, beforeEach, describe, expect, it } from 'vitest';
import { startPg, type TestService } from '@dticket/testkit';
import { migrate } from '../src/index.js';

let svc: TestService;
let db: pg.Client;

async function insertSession(
  c: pg.Client,
  o: { state?: string; epoch: number; rate?: number; queueId?: string; id?: string },
) {
  return c.query(
    `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate, created_by)
     VALUES ($1, $2, $3, $4, now(), now() + interval '1 hour', $5, $6) RETURNING id`,
    [o.id ?? randomUUID(), o.queueId ?? 'main', o.epoch, o.state ?? 'SCHEDULED', o.rate ?? 70, randomUUID()],
  );
}

beforeAll(async () => {
  svc = await startPg();
  await migrate(svc.url);
  db = new pg.Client({ connectionString: svc.url });
  await db.connect();
}, 180_000);

afterAll(async () => {
  await db?.end();
  await svc?.stop();
});

beforeEach(async () => {
  await db.query('TRUNCATE waiting_room_session CASCADE');
});

describe('waiting room schema', () => {
  it('enforces one live session per queue', async () => {
    await insertSession(db, { state: 'PREQUEUE', epoch: 1 });
    await expect(insertSession(db, { state: 'SCHEDULED', epoch: 2 })).rejects.toThrow(/wrs_one_live/);
    await db.query(`UPDATE waiting_room_session SET state='ENDED' WHERE epoch=1`);
    await expect(insertSession(db, { state: 'SCHEDULED', epoch: 2 })).resolves.toBeDefined();
  });

  it('rejects rate outside 1..2000', async () => {
    await expect(insertSession(db, { epoch: 1, rate: 0 })).rejects.toThrow(/check/i);
    await expect(insertSession(db, { epoch: 1, rate: 2001 })).rejects.toThrow(/check/i);
    await expect(insertSession(db, { epoch: 1, rate: 2000 })).resolves.toBeDefined();
  });

  it('allows NULL burst and max_active', async () => {
    const r = await insertSession(db, { epoch: 1 });
    const { rows } = await db.query('SELECT burst, max_active FROM waiting_room_session WHERE id=$1', [r.rows[0].id]);
    expect(rows[0]).toEqual({ burst: null, max_active: null });
  });

  it('admission unique per (session, customer, seq)', async () => {
    const s = (await insertSession(db, { epoch: 1 })).rows[0].id;
    const cid = randomUUID();
    const ins = () =>
      db.query(
        `INSERT INTO waiting_room_admission (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at)
         VALUES ($1,$2,$3,5,'k1','jwt', now(), now() + interval '15 minutes')`,
        [randomUUID(), s, cid],
      );
    await ins();
    await expect(ins()).rejects.toThrow(/duplicate key/);
  });

  it('creates outbox, cursor and audit_log tables', async () => {
    await db.query(`INSERT INTO outbox (id, aggregate, type, payload) VALUES ($1,'a','t','{}')`, [randomUUID()]);
    await db.query(`INSERT INTO waiting_room_outbox_cursor (consumer) VALUES ('c')`);
    await db.query(`INSERT INTO audit_log (id, actor, action, target, details) VALUES ($1,$2,'x','y','{}')`, [
      randomUUID(),
      randomUUID(),
    ]);
  });
});
