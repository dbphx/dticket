// Spec 06 §7.7 admin API: sessions, actions, revoke, live stats, flags, report.
//
// DEVIATION (controller ruling, Task 10): the spec puts these routes on `api` under
// /v1/admin/waiting-room/*. They are served by queue-http under /admin/v1/waiting-room/* for now; every
// piece of logic lives here (AdminRoutes is a thin adapter) so the service can move to `api` later.
// TODO(spec 04): RBAC (`waiting_room.control`) and 2FA step-up for write actions; StaffAuth only
// identifies the staff member today.
//
// Writes go to PG only (each with its audit_log row, in the same transaction) and bump `updated_at`; the
// controller's version sync applies them to Redis within one tick (state via its leader-gated CAS
// transition, hard_pause via patchCfg). The one Redis write here is revoke's per-customer Lua, which
// touches only that customer's keys and needs no leader.
import { computeBacklog, computeRedeemRatio } from '@dticket/wr-core';
import type { PoolClient } from 'pg';
import { z } from 'zod';
import { FLAG_PRIORITY_SCORE } from '../controller/flags.js';
import type { Logger } from '../controller/tick.js';
import { ApiError } from '../http/api-error.js';
import { toSession, type WrRepo } from '../pg/repo.js';
import type { FlagRow, SessionRow } from '../pg/types.js';
import type { WrCfg, WrStore } from '../redis/store.js';

const MIN = 60_000;
const DEFAULT_PREQUEUE_LEAD_MS = 15 * MIN; // §4.1: prequeueAt = opensAt − 15 min
const RATE_CONFIRM_RATIO = 0.5;            // §7.7: a rate change of more than ±50 % needs confirm=true
const STATS_WINDOW_S = 10;                 // §10.1: per-second gauges are 10 s averages
const MAX_REVOKE = 1_000;
/** Same limit the controller auto-pauses on (§9.2): resuming while it still holds just re-pauses. */
const WRITER_LAG_LIMIT_MS = 30_000;

export const ADMIN_ACTIONS = ['open-prequeue', 'open', 'pause', 'hard-pause', 'resume', 'drain', 'end'] as const;
export type AdminAction = (typeof ADMIN_ACTIONS)[number];

// ---------- input schemas ----------

const date = z.union([z.string().datetime({ offset: true }), z.number().int().nonnegative()])
  .transform((v) => new Date(v));
const rate = z.number().int().min(1).max(2000);
const positiveInt = z.number().int().min(1);
const message = z.string().max(2000).nullable();

const createSchema = z.object({
  opensAt: date,
  prequeueAt: date.optional(),
  closesAt: date.nullable().optional(),
  rate: rate.default(70),
  burst: positiveInt.nullable().optional(),
  maxActive: positiveInt.nullable().optional(),
  holdRate: positiveInt.max(100_000).optional(),
  holdBudget: positiveInt.max(1_000).optional(),
  admissionTtlS: z.number().int().min(60).max(86_400).optional(),
  redeemWindowS: z.number().int().min(30).max(86_400).optional(),
  autoBrake: z.boolean().optional(),
  requirePhoneVerified: z.boolean().optional(),
  turnstileMode: z.enum(['managed', 'strict']).optional(),
  messageVi: message.optional(),
  messageEn: message.optional(),
}).strict();

/** §7.7 PATCH fields, plus opensAt/prequeueAt while the session is still SCHEDULED (Review#3). */
const patchSchema = z.object({
  rate: rate.optional(),
  holdRate: positiveInt.max(100_000).optional(),
  holdBudget: positiveInt.max(1_000).optional(),
  maxActive: positiveInt.nullable().optional(),
  burst: positiveInt.nullable().optional(),
  messageVi: message.optional(),
  messageEn: message.optional(),
  autoBrake: z.boolean().optional(),
  closesAt: date.nullable().optional(),
  turnstileMode: z.enum(['managed', 'strict']).optional(),
  opensAt: date.optional(),
  prequeueAt: date.optional(),
  confirm: z.boolean().optional(),
}).strict();

const actionOptsSchema = z.object({
  force: z.boolean().optional(),
  reason: z.string().trim().min(1).max(500).optional(),
}).strict();

const revokeSchema = z.object({
  customerIds: z.array(z.string().uuid()).min(1).max(MAX_REVOKE),
  reason: z.string().trim().min(1).max(500),
}).strict();

export type CreateSessionInput = z.input<typeof createSchema>;
export type PatchSessionInput = z.input<typeof patchSchema>;

/** Patch field → column. */
const PATCH_COLUMNS: Record<Exclude<keyof z.output<typeof patchSchema>, 'confirm'>, string> = {
  rate: 'rate', holdRate: 'hold_rate', holdBudget: 'hold_budget', maxActive: 'max_active', burst: 'burst',
  messageVi: 'message_vi', messageEn: 'message_en', autoBrake: 'auto_brake', closesAt: 'closes_at',
  turnstileMode: 'turnstile_mode', opensAt: 'opens_at', prequeueAt: 'prequeue_at',
};

function parse<T extends z.ZodTypeAny>(schema: T, input: unknown): z.output<T> {
  const r = schema.safeParse(input ?? {});
  if (!r.success) {
    throw new ApiError('BAD_REQUEST', 400, { issues: r.error.issues.map((i) => `${i.path.join('.') || '(body)'}: ${i.message}`) });
  }
  return r.data;
}

const notFound = () => new ApiError('NOT_FOUND', 404);
const conflict = (details: object) => new ApiError('CONFLICT', 409, details);

function pgCode(err: unknown): string | undefined {
  const c = (err as { code?: unknown } | null)?.code;
  return typeof c === 'string' ? c : undefined;
}

// ---------- outputs ----------

export interface LiveStats {
  sessionId: string;
  live: boolean;
  state: string;
  [k: string]: unknown;
}

export interface FlagView extends FlagRow { customerScore: number; priority: boolean }

export interface SessionReport {
  sessionId: string;
  epoch: number;
  state: string;
  joins: { total: number; pre: number; post: number };
  called: number;
  redeems: number;
  redeemRatio: number | null;
  waitSeconds: { p50: number | null; p95: number | null; p99: number | null };
  orders: number;
  flags: { total: number; open: number; revoked: number; dismissed: number };
  revocations: number;
  events: { action: string; actor: string; at: string; details: unknown }[];
  shuffleSeed: string | null;
}

/** audit_log actions the report lists as brake / pause / recovery events (§11.3). */
const REPORT_EVENTS = [
  'WR_OPENING', 'WR_OPENING_RECONCILED', 'WR_BRAKE', 'WR_AUTO_HARD_PAUSE', 'WR_RECOVERY', 'WR_OPEN_PREQUEUE', 'WR_OPEN', 'WR_PAUSE',
  'WR_HARD_PAUSE', 'WR_RESUME', 'WR_DRAIN', 'WR_END',
];

export interface AdminDeps {
  repo: WrRepo;
  store: WrStore;
  qid?: string;
  /** Wall clock ms (prequeue/opens pulled forward, hard_pause_cleared_at). */
  clock?: () => number;
  log?: Logger;
}

const silent: Logger = { info: () => {}, warn: () => {}, error: () => {} };

export class AdminService {
  private readonly repo: WrRepo;
  private readonly store: WrStore;
  private readonly qid: string;
  private readonly clock: () => number;
  private readonly log: Logger;

  constructor(d: AdminDeps) {
    this.repo = d.repo;
    this.store = d.store;
    this.qid = d.qid ?? 'main';
    this.clock = d.clock ?? Date.now;
    this.log = d.log ?? silent;
  }

  // ---------- sessions ----------

  async listSessions(limit = 50): Promise<SessionRow[]> {
    const r = await this.repo.pool.query(
      `SELECT * FROM waiting_room_session WHERE queue_id = $1 ORDER BY epoch DESC LIMIT $2`, [this.qid, limit]);
    return r.rows.map(toSession);
  }

  async getSession(id: string): Promise<SessionRow> {
    return this.sessionOr404(id);
  }

  /** §4.1 defaults; one live session per queue (wrs_one_live → 409); epoch = max + 1. */
  async createSession(input: CreateSessionInput, staffId: string): Promise<SessionRow> {
    const v = parse(createSchema, input);
    const prequeueAt = v.prequeueAt ?? new Date(v.opensAt.getTime() - DEFAULT_PREQUEUE_LEAD_MS);
    checkSchedule(prequeueAt, v.opensAt, v.closesAt ?? null);
    try {
      return await this.repo.tx(async (c) => {
        const s = await this.repo.createSession({ ...v, prequeueAt, queueId: this.qid, createdBy: staffId }, c);
        await this.repo.audit(staffId, 'WR_SESSION_CREATE', s.id, { ...v, prequeueAt, epoch: s.epoch }, c);
        return s;
      });
    } catch (err) {
      if (pgCode(err) === '23505') throw conflict({ reason: 'LIVE_SESSION_EXISTS' });
      if (pgCode(err) === '23514') throw new ApiError('BAD_REQUEST', 400, { reason: 'CHECK_VIOLATION' });
      throw err;
    }
  }

  /** Bumps updated_at (= cfg version); NULL burst/maxActive stay derived from rate (§4.1). */
  async patchSession(id: string, patch: PatchSessionInput, staffId: string): Promise<SessionRow> {
    const v = parse(patchSchema, patch);
    const { confirm, ...fields } = v;
    const keys = (Object.keys(fields) as (keyof typeof PATCH_COLUMNS)[]).filter((k) => fields[k] !== undefined);
    if (keys.length === 0) throw new ApiError('BAD_REQUEST', 400, { reason: 'EMPTY_PATCH' });
    return this.repo.tx(async (c) => {
      const cur = await lockSession(c, id);
      if (cur.state === 'ENDED') throw conflict({ reason: 'SESSION_ENDED' });
      if ((fields.opensAt || fields.prequeueAt) && cur.state !== 'SCHEDULED') {
        throw conflict({ reason: 'SCHEDULE_LOCKED', state: cur.state });
      }
      if (fields.rate !== undefined && Math.abs(fields.rate - cur.rate) > cur.rate * RATE_CONFIRM_RATIO && !confirm) {
        throw conflict({ reason: 'RATE_CHANGE_NEEDS_CONFIRM', requiresConfirm: true, from: cur.rate, to: fields.rate });
      }
      checkSchedule(
        fields.prequeueAt ?? cur.prequeueAt, fields.opensAt ?? cur.opensAt,
        fields.closesAt !== undefined ? fields.closesAt : cur.closesAt,
      );
      const sets = keys.map((k, i) => `${PATCH_COLUMNS[k]} = $${i + 2}`);
      const r = await c.query(
        `UPDATE waiting_room_session SET ${sets.join(', ')}, updated_at = clock_timestamp() WHERE id = $1 RETURNING *`,
        [id, ...keys.map((k) => fields[k])]);
      const before = Object.fromEntries(keys.map((k) => [k, (cur as unknown as Record<string, unknown>)[k]]));
      await this.repo.audit(staffId, 'WR_SESSION_PATCH', id, { changes: fields, before, confirm: confirm ?? false }, c);
      return toSession(r.rows[0]);
    });
  }

  // ---------- actions (§4.2) ----------

  /**
   * PG state CAS on the allowed from-states, plus its audit row. The controller applies the new state to
   * Redis on its next tick (Controller.applyPgState / endIfPgEnded); `open` lets the opening job seal.
   */
  async action(
    id: string, a: AdminAction | string, staffId: string, opts: { force?: boolean; reason?: string } = {},
  ): Promise<SessionRow & { writerLagMs?: number | null }> {
    if (!(ADMIN_ACTIONS as readonly string[]).includes(a)) throw new ApiError('BAD_REQUEST', 400, { reason: 'UNKNOWN_ACTION', action: a });
    const o = parse(actionOptsSchema, opts);
    const at = new Date(await this.redisNow());
    const name = a as AdminAction;
    let extra: Record<string, unknown> = {};
    let writerLagMs: number | null | undefined;
    if (name === 'resume') {
      // M3: an automatic pause from writer lag comes straight back while the lag persists
      writerLagMs = await this.store.maxWriterLagMs().catch((err: unknown) => {
        this.log.warn('resume: writer lag unreadable', { err });
        return null;
      });
      extra = { writerLagMs, force: o.force ?? false };
      if (writerLagMs !== null && writerLagMs > WRITER_LAG_LIMIT_MS && !o.force) {
        throw conflict({ reason: 'CAUSE_PERSISTS', writerLagMs, limitMs: WRITER_LAG_LIMIT_MS });
      }
    }
    if (name === 'end') {
      const s = await this.sessionOr404(id);
      const q = await this.queued(s);
      extra = { ...q, force: o.force ?? false };
      const busy = q.unknown || q.waiting > 0 || q.pre > 0;
      if (busy && (!o.force || !o.reason)) throw conflict({ reason: 'QUEUE_NOT_EMPTY', requiresForce: true, ...q });
    }
    return this.repo.tx(async (c) => {
      const cur = await lockSession(c, id);
      const t = transitionFor(name, cur);
      if (!t) throw conflict({ reason: 'BAD_STATE', action: name, state: cur.state, hardPause: cur.hardPause });
      const r = await c.query(
        `UPDATE waiting_room_session SET state = $2,
           prequeue_at = CASE WHEN $3::boolean THEN LEAST(prequeue_at, $6::timestamptz) ELSE prequeue_at END,
           opens_at = CASE WHEN $4::boolean THEN LEAST(opens_at, $6::timestamptz) ELSE opens_at END,
           hard_pause = COALESCE($5::boolean, hard_pause),
           hard_pause_cleared_at = CASE WHEN $5::boolean = false THEN $6::timestamptz ELSE hard_pause_cleared_at END,
           updated_at = clock_timestamp()
         WHERE id = $1 RETURNING *`,
        [id, t.to, name === 'open-prequeue', name === 'open', t.hardPause ?? null, at]);
      const auditName = `WR_${name.toUpperCase().replace('-', '_')}`;
      await this.repo.audit(staffId, auditName, id, {
        from: cur.state, to: t.to, hardPause: t.hardPause ?? cur.hardPause, ...extra, ...(o.reason ? { reason: o.reason } : {}),
      }, c);
      this.log.info('admin action', { action: name, sessionId: id, from: cur.state, to: t.to, staffId });
      const row = toSession(r.rows[0]);
      return writerLagMs === undefined ? row : { ...row, writerLagMs };
    });
  }

  /** §6: queued = issued − serving > 0 or a non-empty pre-queue. Unknown (Redis has another/no cfg) counts as queued. */
  private async queued(s: SessionRow): Promise<{ waiting: number; pre: number; unknown: boolean }> {
    if (s.state === 'SCHEDULED' || s.state === 'ENDED') return { waiting: 0, pre: 0, unknown: false };
    try {
      const cfg = await this.store.readCfg();
      if (!cfg || cfg.sessionId !== s.id) return { waiting: 0, pre: 0, unknown: true };
      const [c, pre] = await Promise.all([this.store.counters(), this.store.preCount()]);
      return { waiting: Math.max(0, c.issued - c.serving), pre, unknown: false };
    } catch (err) {
      this.log.warn('end: queue size unreadable', { err });
      return { waiting: 0, pre: 0, unknown: true };
    }
  }

  // ---------- revoke (§7.7) ----------

  /**
   * PG first, synchronously (revocation rows, admission.revoked_at, flags → REVOKED, audit; one tx), then
   * each customer's own Redis keys (rvc, e.status, active, rv:{jti}) through a non-leader Lua. A Redis
   * failure after the PG commit surfaces as 503: retrying is idempotent, and recovery / the guard's PG
   * fallback (§7.9 step 4) read the PG half.
   */
  async revoke(id: string, customerIds: string[], reason: string, staffId: string): Promise<{ revoked: number; admissions: number }> {
    const v = parse(revokeSchema, { customerIds, reason });
    const cids = [...new Set(v.customerIds.map((x) => x.toLowerCase()))];
    await this.sessionOr404(id);
    const rows = await this.repo.revoke(id, cids, v.reason, staffId, {
      action: 'WR_REVOKE', details: { customerIds: cids, reason: v.reason },
    });
    // the keys carry no epoch: only touch Redis while it runs this session (else recovery restores from PG)
    const cfg = await this.store.readCfg();
    if (cfg?.sessionId === id) {
      const now = this.clock();
      for (const cid of cids) {
        const jtis = rows.filter((r) => r.customerId === cid).map((r) => ({ jti: r.jti, ttlMs: r.expiresAt.getTime() - now }));
        await this.store.revokeCustomer(cid, jtis);
      }
    }
    this.log.warn('customers revoked', { sessionId: id, n: cids.length, staffId });
    return { revoked: cids.length, admissions: rows.length };
  }

  // ---------- live (§10.1) ----------

  async live(id: string): Promise<LiveStats> {
    // S4: Redis first. When Redis runs this session the gauges are the point of /live, so a saturated
    // PG pool only blanks pgState; otherwise PG answers (a PG outage → 503 via the error filter).
    const cfg = z.string().uuid().safeParse(id).success ? await this.store.readCfg() : null;
    if (!cfg || cfg.sessionId !== id) {
      const s = await this.sessionOr404(id);
      return { sessionId: id, live: false, state: s.state };
    }
    const s = await this.repo.sessionById(id).catch((err: unknown) => {
      this.log.warn('live: PG session read failed', { err });
      return null;
    });
    const now = this.clock();
    const sec = Math.floor(now / 1000);
    const [c, pre, w10, w120, w60, origin, hold503, writerLagMs, flagsOpen] = await Promise.all([
      this.store.counters(), this.store.preCount(),
      this.store.statsWindow(sec - STATS_WINDOW_S + 1, sec),
      this.store.statsWindow(sec - 120, sec - 20),
      this.store.statsWindow(sec - 60, sec),
      this.store.statsFieldWindow('statusOrigin', sec - STATS_WINDOW_S + 1, sec),
      // written by packages/admission-guard (hold_budget.lua) on a global valve 2 reject
      this.store.statsFieldWindow('hold503', sec - STATS_WINDOW_S + 1, sec),
      this.store.maxWriterLagMs(),
      // the Redis gauges are the point of /live: a PG hiccup only blanks this one
      this.repo.pool.query(`SELECT count(*)::int AS n FROM waiting_room_flag WHERE session_id = $1 AND status = 'OPEN'`, [id])
        .then((r) => r.rows[0].n as number, (err: unknown) => { this.log.warn('live: flag count failed', { err }); return null; }),
    ]);
    const per = (n: number) => n / STATS_WINDOW_S;
    const redeemRatio = computeRedeemRatio(w120.redeems, w120.called, (now - cfg.opensAt) / 1000);
    const backlog = computeBacklog(w60.called, w60.redeems, redeemRatio);
    const effectiveRate = effective(cfg);
    const waiting = Math.max(0, c.issued - c.serving);
    return {
      sessionId: id, live: true, state: cfg.state, pgState: s?.state ?? null, gen: cfg.gen, version: cfg.version,
      issued: c.issued, serving: c.serving, waiting, preCount: pre,
      joinsPerSec: per(w10.joins), calledPerSec: per(w10.called), redeemsPerSec: per(w10.redeems),
      redeem429PerSec: per(w10.redeem429), abandonsPerSec: per(w10.abandons),
      redeemRatio, backlog,
      activeAdmissions: c.activeCount, maxActive: cfg.maxActive,
      holdsPerSec: per(w10.holds), holdBudget429PerSec: per(w10.hold429),
      holdGlobal503PerSec: per(hold503),
      brakeFactor: cfg.brakeFactor, rate: cfg.rate, effectiveRate,
      etaLastSeconds: effectiveRate > 0 ? Math.ceil(waiting / effectiveRate) : null,
      statusOriginRps: per(origin),
      writerLagMs,
      ceiling: c.ceiling, ceilingHeadroom: c.ceiling - c.issued,
      flagsOpen,
      hardPause: cfg.hardPause, autoHardPausedAt: cfg.autoHardPausedAt ?? null,
      at: new Date(now).toISOString(),
    };
  }

  // ---------- flags (§8.2) ----------

  /** Customers whose total score is ≥ 60 come first (§8.2). */
  async flags(id: string, filter: { rule?: string; status?: string } = {}): Promise<FlagView[]> {
    await this.sessionOr404(id);
    const r = await this.repo.pool.query(
      `SELECT f.*, sum(f.score) OVER (PARTITION BY f.customer_id) AS customer_score
       FROM waiting_room_flag f
       WHERE f.session_id = $1 AND ($2::text IS NULL OR f.rule = $2) AND ($3::text IS NULL OR f.status = $3)
       ORDER BY (sum(f.score) OVER (PARTITION BY f.customer_id) >= $4) DESC, customer_score DESC, f.created_at, f.id
       LIMIT 1000`,
      [id, filter.rule ?? null, filter.status ?? null, FLAG_PRIORITY_SCORE]);
    return r.rows.map((x) => ({
      id: x.id, sessionId: x.session_id, customerId: x.customer_id, rule: x.rule, score: x.score,
      details: x.details, status: x.status, createdAt: x.created_at,
      customerScore: Number(x.customer_score), priority: Number(x.customer_score) >= FLAG_PRIORITY_SCORE,
    }));
  }

  async dismissFlag(id: string, flagId: string, staffId: string): Promise<void> {
    if (!z.string().uuid().safeParse(flagId).success) throw notFound();
    await this.repo.tx(async (c) => {
      const cur = await c.query(`SELECT status FROM waiting_room_flag WHERE id = $1 AND session_id = $2 FOR UPDATE`, [flagId, id]);
      if (!cur.rows[0]) throw notFound();
      if (cur.rows[0].status !== 'OPEN') throw conflict({ reason: 'FLAG_NOT_OPEN', status: cur.rows[0].status });
      await c.query(`UPDATE waiting_room_flag SET status = 'DISMISSED' WHERE id = $1`, [flagId]);
      await this.repo.audit(staffId, 'WR_FLAG_DISMISS', id, { flagId }, c);
    });
  }

  // ---------- report (§11.3) ----------

  async report(id: string): Promise<SessionReport> {
    const s = await this.sessionOr404(id);
    const q = <T = any>(sql: string, args: unknown[] = [id]) => this.repo.pool.query(sql, args).then((r) => r.rows as T[]);
    const [joins, served, adm, waits, flags, revocations, events, seeds] = await Promise.all([
      q(`SELECT count(*)::int AS total,
                count(*) FILTER (WHERE t.joined_at < s.opens_at)::int AS pre,
                count(*) FILTER (WHERE t.joined_at >= s.opens_at)::int AS post
         FROM waiting_room_ticket t JOIN waiting_room_session s ON s.id = t.session_id WHERE t.session_id = $1`),
      q(`SELECT COALESCE(max(serving), 0)::bigint AS called FROM waiting_room_serving_log WHERE session_id = $1`),
      q(`SELECT count(*)::int AS redeems, count(*) FILTER (WHERE released_at IS NOT NULL)::int AS orders
         FROM waiting_room_admission WHERE session_id = $1`),
      q(`SELECT percentile_cont(ARRAY[0.5, 0.95, 0.99]) WITHIN GROUP (ORDER BY extract(epoch FROM a.redeemed_at - t.joined_at)) AS p
         FROM waiting_room_admission a
         JOIN waiting_room_ticket t ON t.session_id = a.session_id AND t.customer_id = a.customer_id
         WHERE a.session_id = $1`),
      q(`SELECT count(*)::int AS total, count(*) FILTER (WHERE status = 'OPEN')::int AS open,
                count(*) FILTER (WHERE status = 'REVOKED')::int AS revoked,
                count(*) FILTER (WHERE status = 'DISMISSED')::int AS dismissed
         FROM waiting_room_flag WHERE session_id = $1`),
      q(`SELECT count(*)::int AS n FROM waiting_room_revocation WHERE session_id = $1`),
      q(`SELECT action, actor, created_at, details FROM audit_log WHERE target = $1 AND action = ANY($2)
         ORDER BY created_at, id`, [id, REPORT_EVENTS]),
      q(`SELECT encode(seed, 'hex') AS seed FROM waiting_room_open_batch WHERE session_id = $1 ORDER BY batch_no`),
    ]);
    let called = Number(served[0]?.called ?? 0);
    try {
      const cfg = await this.store.readCfg();
      if (cfg?.sessionId === id) called = Math.max(called, (await this.store.counters()).serving);
    } catch (err) {
      this.log.warn('report: Redis unreadable; called from PG only', { err });
    }
    const redeems = adm[0]?.redeems ?? 0;
    const p = (waits[0]?.p as (number | null)[] | null) ?? [null, null, null];
    const openings = events.filter((e) => e.action === 'WR_OPENING');
    const auditSeed = openings.map((e) => (e.details as { seed?: unknown })?.seed).find((x) => typeof x === 'string') as string | undefined;
    return {
      sessionId: id, epoch: s.epoch, state: s.state,
      joins: joins[0] ?? { total: 0, pre: 0, post: 0 },
      called, redeems,
      redeemRatio: called > 0 ? redeems / called : null,
      waitSeconds: { p50: p[0] ?? null, p95: p[1] ?? null, p99: p[2] ?? null },
      orders: adm[0]?.orders ?? 0,
      flags: flags[0] ?? { total: 0, open: 0, revoked: 0, dismissed: 0 },
      revocations: revocations[0]?.n ?? 0,
      events: events.map((e) => ({ action: e.action, actor: e.actor, at: new Date(e.created_at).toISOString(), details: e.details })),
      shuffleSeed: auditSeed ?? seeds[0]?.seed ?? null,
    };
  }

  // ---------- helpers ----------

  /**
   * Redis TIME (M2): hard_pause_cleared_at must come from the clock autoHardPausedAt uses, so the sync's
   * "resume newer than the pause" comparison never depends on host clock skew. Falls back to the local
   * clock (logged) when Redis is unreachable.
   */
  private async redisNow(): Promise<number> {
    try {
      return await this.store.redisTimeMs();
    } catch (err) {
      this.log.warn('Redis TIME unreadable; using the local clock', { err });
      return this.clock();
    }
  }

  private async sessionOr404(id: string): Promise<SessionRow> {
    if (!z.string().uuid().safeParse(id).success) throw notFound();
    const s = await this.repo.sessionById(id);
    if (!s) throw notFound();
    return s;
  }
}

function effective(cfg: WrCfg): number {
  return cfg.rate * cfg.brakeFactor;
}

function checkSchedule(prequeueAt: Date, opensAt: Date, closesAt: Date | null): void {
  if (prequeueAt.getTime() > opensAt.getTime()) throw new ApiError('BAD_REQUEST', 400, { reason: 'PREQUEUE_AFTER_OPEN' });
  if (closesAt && closesAt.getTime() <= opensAt.getTime()) throw new ApiError('BAD_REQUEST', 400, { reason: 'CLOSES_BEFORE_OPEN' });
}

async function lockSession(c: PoolClient, id: string): Promise<SessionRow> {
  if (!z.string().uuid().safeParse(id).success) throw notFound();
  const r = await c.query(`SELECT * FROM waiting_room_session WHERE id = $1 FOR UPDATE`, [id]);
  if (!r.rows[0]) throw notFound();
  return toSession(r.rows[0]);
}

/** §4.2 admin transitions on the PG state. null = not allowed from the current state. */
function transitionFor(a: AdminAction, s: SessionRow): { to: SessionRow['state']; hardPause?: boolean } | null {
  switch (a) {
    case 'open-prequeue': return s.state === 'SCHEDULED' ? { to: 'PREQUEUE' } : null;
    case 'open': return s.state === 'PREQUEUE' ? { to: 'OPENING' } : null;
    case 'pause': return s.state === 'ACTIVE' ? { to: 'PAUSED' } : null;
    case 'hard-pause': return s.state === 'ACTIVE' || s.state === 'PAUSED' ? { to: 'PAUSED', hardPause: true } : null;
    // resume also clears an automatic hard-pause in ACTIVE / DRAINING (hard_pause_cleared_at)
    case 'resume':
      if (s.state === 'PAUSED') return { to: 'ACTIVE', hardPause: false };
      return s.state === 'ACTIVE' || s.state === 'DRAINING' ? { to: s.state, hardPause: false } : null;
    case 'drain': return s.state === 'ACTIVE' || s.state === 'PAUSED' ? { to: 'DRAINING' } : null;
    case 'end': return s.state !== 'ENDED' ? { to: 'ENDED' } : null;
  }
}
