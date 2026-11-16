import { randomUUID } from 'node:crypto';
import type { Pool, PoolClient } from 'pg';
import type { SessionState } from '@dticket/wr-core';
import type { AdmissionRow, OpenBatchRow, SessionRow, TicketRow } from './types.js';

const num = (v: unknown): number => Number(v);
const numOrNull = (v: unknown): number | null => (v === null || v === undefined ? null : Number(v));

export function toSession(r: any): SessionRow {
  return {
    id: r.id, queueId: r.queue_id, epoch: r.epoch, state: r.state,
    prequeueAt: r.prequeue_at, opensAt: r.opens_at, closesAt: r.closes_at,
    rate: r.rate, burst: r.burst, maxActive: r.max_active,
    holdRate: r.hold_rate, holdBudget: r.hold_budget,
    admissionTtlS: r.admission_ttl_s, redeemWindowS: r.redeem_window_s,
    autoBrake: r.auto_brake, hardPause: r.hard_pause, hardPauseClearedAt: r.hard_pause_cleared_at ?? null,
    requirePhoneVerified: r.require_phone_verified, turnstileMode: r.turnstile_mode,
    messageVi: r.message_vi, messageEn: r.message_en,
    issuedCeiling: num(r.issued_ceiling), createdBy: r.created_by,
    createdAt: r.created_at, updatedAt: r.updated_at,
  };
}

function toTicket(r: any): TicketRow {
  return {
    customerId: r.customer_id, seq: numOrNull(r.seq), status: r.status,
    firstTryAtClock: numOrNull(r.first_try_at_clock),
    joinedAt: r.joined_at, updatedAt: r.updated_at,
    clientIp: r.client_ip, deviceHash: r.device_hash,
  };
}

function toAdmission(r: any): AdmissionRow {
  return {
    jti: r.jti, sessionId: r.session_id, customerId: r.customer_id, seq: num(r.seq),
    kid: r.kid, token: r.token, redeemedAt: r.redeemed_at, expiresAt: r.expires_at,
    holdsUsed: r.holds_used, releasedAt: r.released_at, revokedAt: r.revoked_at,
  };
}

function toBatch(r: any): OpenBatchRow {
  return {
    sessionId: r.session_id, batchNo: r.batch_no, baseSeq: num(r.base_seq),
    size: r.size, seed: r.seed, status: r.status,
  };
}

const RESTORE_BATCH = 5000;

/** Optional fields of a new session; omitted ones take the column default (NULL burst/maxActive = derived). */
export interface NewSession {
  prequeueAt: Date; opensAt: Date; closesAt?: Date | null; rate: number; createdBy: string; queueId?: string;
  burst?: number | null; maxActive?: number | null; holdRate?: number; holdBudget?: number;
  admissionTtlS?: number; redeemWindowS?: number; autoBrake?: boolean; requirePhoneVerified?: boolean;
  turnstileMode?: 'managed' | 'strict'; messageVi?: string | null; messageEn?: string | null;
}

/** One revoked admission (rv:{jti} lives until expiresAt). */
export interface RevokedAdmission { jti: string; customerId: string; expiresAt: Date }

/** createdAt is PG text (microseconds kept; a JS Date would round them away and replay the row). */
export interface OutboxCursor { id: string; createdAt: string }

export class WrRepo {
  constructor(readonly pool: Pool) {}

  /** Runs `fn` in one transaction (BEGIN/COMMIT, ROLLBACK on throw). */
  async tx<T>(fn: (c: PoolClient) => Promise<T>): Promise<T> {
    const c = await this.pool.connect();
    try {
      await c.query('BEGIN');
      const out = await fn(c);
      await c.query('COMMIT');
      return out;
    } catch (e) {
      await c.query('ROLLBACK').catch(() => {});
      throw e;
    } finally {
      c.release();
    }
  }

  async sessionById(id: string): Promise<SessionRow | null> {
    const r = await this.pool.query(`SELECT * FROM waiting_room_session WHERE id = $1`, [id]);
    return r.rows[0] ? toSession(r.rows[0]) : null;
  }

  async liveSession(qid = 'main'): Promise<SessionRow | null> {
    const r = await this.pool.query(
      `SELECT * FROM waiting_room_session WHERE queue_id = $1 AND state <> 'ENDED'`, [qid]);
    return r.rows[0] ? toSession(r.rows[0]) : null;
  }

  /**
   * New SCHEDULED session with the queue's next epoch (max + 1). Fails on the one-live-session unique
   * index (`wrs_one_live`, 23505) if a non-ENDED session exists. `c`: run inside a caller's transaction.
   */
  async createSession(s: NewSession, c: Pick<Pool, 'query'> = this.pool): Promise<SessionRow> {
    const r = await c.query(
      `INSERT INTO waiting_room_session
         (id, queue_id, epoch, state, prequeue_at, opens_at, closes_at, rate, burst, max_active,
          hold_rate, hold_budget, admission_ttl_s, redeem_window_s, auto_brake, require_phone_verified,
          turnstile_mode, message_vi, message_en, created_by)
       SELECT $1, $2, COALESCE(max(epoch), 0) + 1, 'SCHEDULED', $3, $4, $5, $6, $7, $8,
          COALESCE($9, 150), COALESCE($10, 6), COALESCE($11, 900), COALESCE($12, 600), COALESCE($13, true),
          COALESCE($14, true), COALESCE($15, 'managed'), $16, $17, $18
       FROM waiting_room_session WHERE queue_id = $2
       RETURNING *`,
      [randomUUID(), s.queueId ?? 'main', s.prequeueAt, s.opensAt, s.closesAt ?? null, s.rate,
        s.burst ?? null, s.maxActive ?? null, s.holdRate ?? null, s.holdBudget ?? null, s.admissionTtlS ?? null,
        s.redeemWindowS ?? null, s.autoBrake ?? null, s.requirePhoneVerified ?? null, s.turnstileMode ?? null,
        s.messageVi ?? null, s.messageEn ?? null, s.createdBy]);
    return toSession(r.rows[0]);
  }

  /**
   * CAS: moves the session to `state` only while its PG state is one of `from`. false = someone else
   * (an admin action, typically `end`) changed it first; the caller must not assume its transition
   * happened. A blind write here could resurrect an ENDED session.
   */
  async updateSessionState(id: string, state: SessionState, from: readonly SessionState[]): Promise<boolean> {
    const r = await this.pool.query(
      `UPDATE waiting_room_session SET state = $2, updated_at = now() WHERE id = $1 AND state = ANY($3::text[])`,
      [id, state, from]);
    return (r.rowCount ?? 0) > 0;
  }

  /** Bumps updated_at, so the controller's version sync (§6.1 step 3) picks it up. */
  async setHardPause(id: string, value: boolean): Promise<void> {
    await this.pool.query(
      `UPDATE waiting_room_session SET hard_pause = $2, updated_at = now() WHERE id = $1`, [id, value]);
  }

  /**
   * Persists an automatic hard-pause (§9.2) unless an admin resumed after it (`hard_pause_cleared_at`
   * newer than `pausedAt`): a flush that arrives late must not re-pause what an admin already resumed.
   */
  async persistAutoHardPause(id: string, pausedAt: Date): Promise<boolean> {
    const r = await this.pool.query(
      `UPDATE waiting_room_session SET hard_pause = true, updated_at = now()
       WHERE id = $1 AND (hard_pause_cleared_at IS NULL OR hard_pause_cleared_at <= $2)`, [id, pausedAt]);
    return (r.rowCount ?? 0) > 0;
  }

  /** Monotonic: never lowers the ceiling. */
  async raiseCeiling(sessionId: string, newCeiling: number): Promise<void> {
    await this.pool.query(
      `UPDATE waiting_room_session SET issued_ceiling = GREATEST(issued_ceiling, $2) WHERE id = $1`,
      [sessionId, newCeiling]);
  }

  async insertAdmission(a: AdmissionRow): Promise<void> {
    await this.pool.query(
      `INSERT INTO waiting_room_admission
        (jti, session_id, customer_id, seq, kid, token, redeemed_at, expires_at, holds_used, released_at, revoked_at)
       VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
      [a.jti, a.sessionId, a.customerId, a.seq, a.kid, a.token, a.redeemedAt, a.expiresAt,
        a.holdsUsed, a.releasedAt, a.revokedAt]);
  }

  /** The admission of (session, customer, seq) in any state; the UNIQUE key allows at most one. */
  async admissionForSeq(sessionId: string, cid: string, seq: number): Promise<AdmissionRow | null> {
    const r = await this.pool.query(
      `SELECT * FROM waiting_room_admission WHERE session_id = $1 AND customer_id = $2 AND seq = $3`,
      [sessionId, cid, seq]);
    return r.rows[0] ? toAdmission(r.rows[0]) : null;
  }

  /**
   * §7.7 revoke, PG half, one transaction: waiting_room_revocation rows, `revoked_at` on the customers'
   * live admissions (returned, for rv:{jti}), their OPEN flags → REVOKED, and the optional audit row.
   */
  async revoke(
    sessionId: string, customerIds: string[], reason: string, by: string,
    audit?: { action: string; details: object },
  ): Promise<RevokedAdmission[]> {
    if (customerIds.length === 0) return [];
    return this.tx(async (c) => {
      await c.query(
        `INSERT INTO waiting_room_revocation (session_id, customer_id, reason, by_staff)
         SELECT $1, cid, $3, $4 FROM unnest($2::uuid[]) AS cid
         ON CONFLICT (session_id, customer_id) DO NOTHING`,
        [sessionId, customerIds, reason, by]);
      const r = await c.query(
        `UPDATE waiting_room_admission SET revoked_at = now()
         WHERE session_id = $1 AND customer_id = ANY($2::uuid[]) AND revoked_at IS NULL
           AND released_at IS NULL AND expires_at > now()
         RETURNING jti, customer_id, expires_at`,
        [sessionId, customerIds]);
      await c.query(
        `UPDATE waiting_room_flag SET status = 'REVOKED'
         WHERE session_id = $1 AND customer_id = ANY($2::uuid[]) AND status = 'OPEN'`,
        [sessionId, customerIds]);
      if (audit) await this.audit(by, audit.action, sessionId, audit.details, c);
      return r.rows.map((x) => ({ jti: x.jti, customerId: x.customer_id, expiresAt: x.expires_at }));
    });
  }

  async revokedCustomers(sessionId: string): Promise<Set<string>> {
    const r = await this.pool.query(
      `SELECT customer_id FROM waiting_room_revocation WHERE session_id = $1`, [sessionId]);
    return new Set(r.rows.map((x) => x.customer_id as string));
  }

  async isRevoked(sessionId: string, cid: string): Promise<boolean> {
    const r = await this.pool.query(
      `SELECT 1 FROM waiting_room_revocation WHERE session_id = $1 AND customer_id = $2`, [sessionId, cid]);
    return r.rows.length > 0;
  }

  /** Revoked admissions still inside their lifetime (§9.1: `rv:{jti}` lives until `expires_at`). */
  async revokedAdmissions(sessionId: string, now: Date): Promise<{ jti: string; customerId: string; expiresAt: Date }[]> {
    const r = await this.pool.query(
      `SELECT jti, customer_id, expires_at FROM waiting_room_admission
       WHERE session_id = $1 AND revoked_at IS NOT NULL AND expires_at > $2`, [sessionId, now]);
    return r.rows.map((x) => ({ jti: x.jti, customerId: x.customer_id, expiresAt: x.expires_at }));
  }

  /** Highest seq any ticket or admission of the session holds (0 if none). */
  async maxIssuedSeq(sessionId: string): Promise<number> {
    const r = await this.pool.query(
      `SELECT GREATEST(
         (SELECT max(seq) FROM waiting_room_ticket WHERE session_id = $1),
         (SELECT max(seq) FROM waiting_room_admission WHERE session_id = $1)) AS m`, [sessionId]);
    return Number(r.rows[0]?.m ?? 0);
  }

  /**
   * §6.2 step 4, PG half: `seq` + WAITING for one lot of the pre-queue, synchronous. Only seq, status
   * and updated_at change (client_ip / device_hash / first_try stay); a non-PRE row the writer has made
   * newer since (the customer left) is kept. Rows the 1 s writer has not flushed yet are inserted.
   */
  async assignOpenSeqs(sessionId: string, rows: { cid: string; seq: number }[], at: Date): Promise<Set<string>> {
    if (rows.length === 0) return new Set();
    const r = await this.pool.query(
      `INSERT INTO waiting_room_ticket (session_id, customer_id, seq, status, joined_at, updated_at)
       SELECT $1::uuid, t.cid, t.seq, 'WAITING', $4, $4 FROM unnest($2::uuid[], $3::bigint[]) AS t(cid, seq)
       ON CONFLICT (session_id, customer_id) DO UPDATE SET
         seq = EXCLUDED.seq, status = 'WAITING',
         -- monotonic: a rerun on a lagging clock must not move the row's time back
         updated_at = GREATEST(waiting_room_ticket.updated_at, EXCLUDED.updated_at)
       WHERE waiting_room_ticket.status = 'PRE' OR waiting_room_ticket.updated_at <= EXCLUDED.updated_at
          -- a rerun on a lagging clock: the row is already ours, still report it so Redis gets assigned
          OR (waiting_room_ticket.status = 'WAITING' AND waiting_room_ticket.seq = EXCLUDED.seq)
       RETURNING customer_id`,
      [sessionId, rows.map((x) => x.cid), rows.map((x) => x.seq), at]);
    return new Set(r.rows.map((x) => x.customer_id as string));
  }

  /** Tickets of the session holding a seq in [from, to] (opening resume: which block numbers are taken). */
  async seqsInRange(sessionId: string, from: number, to: number): Promise<{ customerId: string; seq: number }[]> {
    const r = await this.pool.query(
      `SELECT customer_id, seq FROM waiting_room_ticket WHERE session_id = $1 AND seq BETWEEN $2 AND $3`,
      [sessionId, from, to]);
    return r.rows.map((x) => ({ customerId: x.customer_id, seq: num(x.seq) }));
  }

  /**
   * Undo assignOpenSeqs for customers the Redis half skipped (they left between the status read and the
   * Lua): PG gets Redis's status and seq back, so both copies agree.
   */
  async revertTickets(sessionId: string, rows: { cid: string; status: string; seq: number | null }[], at: Date): Promise<void> {
    if (rows.length === 0) return;
    await this.pool.query(
      `UPDATE waiting_room_ticket t SET status = v.status, seq = v.seq, updated_at = GREATEST(t.updated_at, $5)
       FROM unnest($2::uuid[], $3::text[], $4::bigint[]) AS v(cid, status, seq)
       -- S2: a row the ticket writer flushed after this revert's snapshot is newer: leave it
       WHERE t.session_id = $1 AND t.customer_id = v.cid AND t.updated_at <= $5`,
      [sessionId, rows.map((x) => x.cid), rows.map((x) => x.status), rows.map((x) => x.seq), at]);
  }

  async activeAdmissions(sessionId: string, now: Date): Promise<AdmissionRow[]> {
    const r = await this.pool.query(
      `SELECT * FROM waiting_room_admission
       WHERE session_id = $1 AND expires_at > $2 AND released_at IS NULL AND revoked_at IS NULL
       ORDER BY seq`, [sessionId, now]);
    return r.rows.map(toAdmission);
  }

  /** S4: the controller's 5 s holdsUsed sync needs only these columns (never the JWT). */
  async activeAdmissionHolds(sessionId: string, now: Date): Promise<{ customerId: string; jti: string; holdsUsed: number }[]> {
    const r = await this.pool.query(
      `SELECT customer_id, jti, holds_used FROM waiting_room_admission
       WHERE session_id = $1 AND expires_at > $2 AND released_at IS NULL AND revoked_at IS NULL
       ORDER BY seq`, [sessionId, now]);
    return r.rows.map((x) => ({ customerId: x.customer_id as string, jti: x.jti as string, holdsUsed: Number(x.holds_used) }));
  }

  /** The customer's live admission, if any (join branch 4 must not hand out a second one). */
  async activeAdmissionFor(sessionId: string, cid: string, now: Date): Promise<AdmissionRow | null> {
    const r = await this.pool.query(
      `SELECT * FROM waiting_room_admission
       WHERE session_id = $1 AND customer_id = $2 AND expires_at > $3 AND released_at IS NULL AND revoked_at IS NULL
       ORDER BY expires_at DESC LIMIT 1`, [sessionId, cid, now]);
    return r.rows[0] ? toAdmission(r.rows[0]) : null;
  }

  async syncHoldsUsed(rows: { jti: string; holdsUsed: number }[]): Promise<void> {
    if (rows.length === 0) return;
    await this.pool.query(
      `UPDATE waiting_room_admission a SET holds_used = v.h
       FROM unnest($1::uuid[], $2::int[]) AS v(jti, h) WHERE a.jti = v.jti`,
      [rows.map((x) => x.jti), rows.map((x) => x.holdsUsed)]);
  }

  async markReleased(jti: string): Promise<void> {
    await this.pool.query(
      `UPDATE waiting_room_admission SET released_at = now() WHERE jti = $1 AND released_at IS NULL`, [jti]);
  }

  /**
   * §7.6: released_at for `jtis` (bulk, idempotent) and the consumer's outbox cursor (null = unchanged),
   * in one transaction.
   */
  async markReleasedAndAdvance(jtis: string[], consumer: string, cursor: OutboxCursor | null): Promise<void> {
    await this.tx(async (c) => {
      if (jtis.length > 0) {
        await c.query(
          `UPDATE waiting_room_admission SET released_at = now() WHERE jti = ANY($1::uuid[]) AND released_at IS NULL`, [jtis]);
      }
      if (!cursor) return;
      await c.query(
        `INSERT INTO waiting_room_outbox_cursor (consumer, last_id, last_created_at) VALUES ($1, $2, $3::timestamptz)
         ON CONFLICT (consumer) DO UPDATE SET last_id = EXCLUDED.last_id, last_created_at = EXCLUDED.last_created_at`,
        [consumer, cursor.id, cursor.createdAt]);
    });
  }

  async outboxCursor(consumer: string): Promise<OutboxCursor | null> {
    const r = await this.pool.query(
      `SELECT last_id, last_created_at::text AS last_created_at FROM waiting_room_outbox_cursor WHERE consumer = $1`, [consumer]);
    const x = r.rows[0];
    return x && x.last_id ? { id: x.last_id, createdAt: x.last_created_at } : null;
  }

  async appendServingLog(r: { sessionId: string; activeClockMs: number; serving: number; issued: number }): Promise<void> {
    await this.pool.query(
      `INSERT INTO waiting_room_serving_log (session_id, active_clock_ms, serving, issued, at)
       VALUES ($1,$2,$3,$4, now()) ON CONFLICT (session_id, active_clock_ms) DO NOTHING`,
      [r.sessionId, r.activeClockMs, r.serving, r.issued]);
  }

  async servingLog(sessionId: string, sinceClockMs: number): Promise<{ activeClockMs: number; serving: number }[]> {
    const r = await this.pool.query(
      `SELECT active_clock_ms, serving FROM waiting_room_serving_log
       WHERE session_id = $1 AND active_clock_ms > $2 ORDER BY active_clock_ms`, [sessionId, sinceClockMs]);
    return r.rows.map((x) => ({ activeClockMs: num(x.active_clock_ms), serving: num(x.serving) }));
  }

  async latestServing(sessionId: string): Promise<{ serving: number; issued: number; activeClockMs: number } | null> {
    const r = await this.pool.query(
      `SELECT active_clock_ms, serving, issued FROM waiting_room_serving_log
       WHERE session_id = $1 ORDER BY active_clock_ms DESC LIMIT 1`, [sessionId]);
    const x = r.rows[0];
    return x ? { serving: num(x.serving), issued: num(x.issued), activeClockMs: num(x.active_clock_ms) } : null;
  }

  async ticket(sessionId: string, cid: string): Promise<TicketRow | null> {
    const r = await this.pool.query(
      `SELECT * FROM waiting_room_ticket WHERE session_id = $1 AND customer_id = $2`, [sessionId, cid]);
    return r.rows[0] ? toTicket(r.rows[0]) : null;
  }

  /** Keyset-paginated by customer_id, 5,000 rows per batch. */
  async *ticketsForRestore(sessionId: string): AsyncIterable<TicketRow[]> {
    let after: string | null = null;
    for (;;) {
      const r: { rows: any[] } = await this.pool.query(
        `SELECT * FROM waiting_room_ticket
         WHERE session_id = $1 AND ($2::uuid IS NULL OR customer_id > $2::uuid)
         ORDER BY customer_id LIMIT $3`, [sessionId, after, RESTORE_BATCH]);
      if (r.rows.length === 0) return;
      yield r.rows.map(toTicket);
      if (r.rows.length < RESTORE_BATCH) return;
      after = r.rows[r.rows.length - 1].customer_id as string;
    }
  }

  /**
   * Idempotent; an older `updated_at` never overwrites a newer row, and a numbered row is never turned
   * back into PRE (a late PRE snapshot from the writer must not undo the opening's seq). Other
   * seq → null updates (e.g. ABANDONED after a crash between the opening's PG and Redis writes) apply.
   */
  async upsertTicketsSync(sessionId: string, rows: TicketRow[]): Promise<void> {
    if (rows.length === 0) return;
    await this.pool.query(
      `INSERT INTO waiting_room_ticket
         (session_id, customer_id, seq, status, first_try_at_clock, joined_at, updated_at, client_ip, device_hash)
       SELECT $1::uuid, t.* FROM unnest(
         $2::uuid[], $3::bigint[], $4::text[], $5::bigint[], $6::timestamptz[], $7::timestamptz[], $8::inet[], $9::text[]
       ) AS t(customer_id, seq, status, first_try_at_clock, joined_at, updated_at, client_ip, device_hash)
       ON CONFLICT (session_id, customer_id) DO UPDATE SET
         seq = EXCLUDED.seq, status = EXCLUDED.status, first_try_at_clock = EXCLUDED.first_try_at_clock,
         updated_at = EXCLUDED.updated_at, client_ip = EXCLUDED.client_ip, device_hash = EXCLUDED.device_hash
       WHERE waiting_room_ticket.updated_at <= EXCLUDED.updated_at
         AND NOT (EXCLUDED.status = 'PRE' AND waiting_room_ticket.seq IS NOT NULL)`,
      [sessionId,
        rows.map((r) => r.customerId), rows.map((r) => r.seq), rows.map((r) => r.status),
        rows.map((r) => r.firstTryAtClock), rows.map((r) => r.joinedAt), rows.map((r) => r.updatedAt),
        rows.map((r) => r.clientIp), rows.map((r) => r.deviceHash)]);
  }

  /** Latest batch of the session (highest batch_no), or null. */
  async openBatch(sessionId: string): Promise<OpenBatchRow | null> {
    const r = await this.pool.query(
      `SELECT * FROM waiting_room_open_batch WHERE session_id = $1 ORDER BY batch_no DESC LIMIT 1`, [sessionId]);
    return r.rows[0] ? toBatch(r.rows[0]) : null;
  }

  /** First reservation wins; always returns the stored row. */
  async reserveOpenBatch(b: OpenBatchRow): Promise<OpenBatchRow> {
    await this.pool.query(
      `INSERT INTO waiting_room_open_batch (session_id, batch_no, base_seq, size, seed, status)
       VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (session_id, batch_no) DO NOTHING`,
      [b.sessionId, b.batchNo, b.baseSeq, b.size, b.seed, b.status]);
    const r = await this.pool.query(
      `SELECT * FROM waiting_room_open_batch WHERE session_id = $1 AND batch_no = $2`, [b.sessionId, b.batchNo]);
    return toBatch(r.rows[0]);
  }

  async markOpenBatchAssigned(sessionId: string, batchNo: number): Promise<void> {
    await this.pool.query(
      `UPDATE waiting_room_open_batch SET status = 'ASSIGNED' WHERE session_id = $1 AND batch_no = $2`,
      [sessionId, batchNo]);
  }

  async audit(actor: string, action: string, target: string, details: object, c: Pick<Pool, 'query'> = this.pool): Promise<void> {
    await c.query(
      `INSERT INTO audit_log (id, actor, action, target, details) VALUES ($1,$2,$3,$4,$5)`,
      [randomUUID(), actor, action, target, JSON.stringify(details)]);
  }
}
