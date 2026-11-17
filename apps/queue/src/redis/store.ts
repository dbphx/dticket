import { randomUUID } from 'node:crypto';
import type { RedisEvent } from '../adapters/redis-events.js';
import { readFileSync } from 'node:fs';
import type { Redis } from 'ioredis';
import { wrKeys, type EntryStatus, type WrErrorCode, type WrKeys, type WrState } from '@dticket/wr-core';

/**
 * Customer entry `e:{cid}` (spec 06 §4.3). packages/admission-guard (hold_budget.lua) also writes
 * `lastHoldAt` / `lastHoldJti` to the same hash; they are not part of this view.
 */
export interface Entry {
  seq: number | null;
  status: EntryStatus;
  /** activeClock ms of the first redeem attempt for the current seq. */
  firstTryAt: number | null;
  jti: string | null;
  /** Wall-clock ms (Redis TIME). */
  admExp: number | null;
  admJwt: string | null;
  holdsUsed: number;
}

export type JoinOutcome =
  | { kind: 'REVOKED' }
  | { kind: 'ADMITTED'; entry: Entry }
  | { kind: 'EXISTING'; entry: Entry }
  | { kind: 'NEED_PG_RESTORE' } // branch 4: e missing + ticketSeq given
  | { kind: 'NEW'; entry: Entry }
  | { kind: 'CEILING_REACHED' }
  | { kind: 'STATE'; state: WrState };

/** Side effects redeem.lua reports so HTTP can persist them to waiting_room_ticket (§9.1). */
export interface RedeemMeta {
  /** activeClock ms, present only when this call set firstTryAt (step 9). */
  firstTryAt?: number;
  /** Step 2 flipped a lapsed ADMITTED to USED_UP. */
  usedUp?: true;
}

export type RedeemOutcome = RedeemMeta & (
  | { kind: 'ADMITTED_EXISTING'; admJwt: string }
  | { kind: 'RESERVED'; jti: string; exp: number }
  /** Reserved but the JWT was never committed: in flight, or stranded by a crash/commit failure. */
  | { kind: 'PENDING'; jti: string; reservedAt: number; seq: number }
  | { kind: 'ERROR'; code: WrErrorCode; details?: object });

/** A reservation without a committed JWT (see RedeemOutcome PENDING). */
export interface PendingAdmission { jti: string; seq: number; reservedAt: number }

export interface WrCfg {
  state: WrState; sessionId: string; epoch: number; gen: number; version: number;
  rate: number; burst: number; maxActive: number; holdRate: number; holdBudget: number;
  admissionTtlS: number; redeemWindowS: number; brakeFactor: number; hardPause: boolean;
  /** §6.4: false = admin override, brakeFactor stays 1. */
  autoBrake: boolean;
  requirePhoneVerified: boolean; turnstileMode: 'managed' | 'strict'; messageVi: string | null; messageEn: string | null;
  opensAt: number; prequeueAt: number; closesAt: number | null;
  /**
   * Clock ms of an automatic hard-pause (PG outage / writer lag, §9.2); null/absent = none. The version
   * sync keeps hardPause while this is set, unless PG `hard_pause_cleared_at` (an admin resume) is newer.
   */
  autoHardPausedAt?: number | null;
}

export type StatsField = 'joins' | 'called' | 'redeems' | 'redeem429' | 'abandons' | 'holds' | 'hold429';
const STATS_FIELDS: readonly StatsField[] = ['joins', 'called', 'redeems', 'redeem429', 'abandons', 'holds', 'hold429'];

/** Fields a tick may write outside a transition. state/gen/epoch are excluded on purpose (see patchCfg). */
export type CfgPatch = Partial<Omit<WrCfg, 'state' | 'gen' | 'epoch'>>;
const UNPATCHABLE = new Set(['state', 'gen', 'epoch']);

/** Same encoding as cfgToHash: null → '', booleans '1'/'0'. */
function patchToFlat(p: CfgPatch): string[] {
  const out: string[] = [];
  for (const [k, v] of Object.entries(p)) {
    if (v === undefined) continue;
    if (UNPATCHABLE.has(k)) throw new Error(`patchCfg: field ${k} is not patchable`);
    out.push(k, v === null ? '' : typeof v === 'boolean' ? (v ? '1' : '0') : String(v));
  }
  return out;
}

export interface Counters { issued: number; serving: number; ceiling: number; activeClock: number; activeCount: number }

export const ENTRY_TTL_S = 86_400;
/** A writerLag field not refreshed for this long belongs to an instance that stopped publishing. */
export const WRITER_LAG_STALE_MS = 30_000;
/** rvc:{cid} lifetime (§7.7): longer than any session's tail. */
export const RVC_TTL_MS = 86_400_000;
/** A failover event nobody consumed (no live session) goes stale after 10 min. */
const FAILOVER_EVENT_TTL_S = 600;

/** One e:{cid} rebuilt from waiting_room_ticket (§9.1). */
export interface RestoreTicket { cid: string; updatedAtMs: number; seq: number | null; status: EntryStatus; firstTryAt: number | null }
/** One live admission from waiting_room_admission (§9.1). */
export interface RestoreAdmission { cid: string; jti: string; seq: number; admExp: number; admJwt: string; holdsUsed: number }
export type RestoreRevocation = { kind: 'cid'; id: string; ttlMs: number } | { kind: 'jti'; id: string; ttlMs: number };
export interface Gap { from: number; to: number }
export interface OpenSeal { base: number; size: number; resume: boolean; ovBase: number | null }

/** Checks a Lua reply of the form {'NOT_LEADER'} | {'OK', ...}. */
function okOrThrow(op: string, r: unknown): (string | number)[] {
  const a = r as (string | number)[];
  if (a[0] === 'NOT_LEADER') throw new NotLeaderError(op);
  return a;
}

export class NotLeaderError extends Error {
  constructor(op: string) {
    super(`${op}: caller is not the leader`);
    this.name = 'NotLeaderError';
  }
}

// ---------- serialization (hash fields are strings; '' = null, booleans '1'/'0') ----------

const optStr = (v: string | null) => v ?? '';
const optNum = (v: number | null) => (v === null ? '' : String(v));
const parseOptNum = (v: string | undefined) => (v === undefined || v === '' ? null : Number(v));
const parseOptStr = (v: string | undefined) => (v === undefined || v === '' ? null : v);

export function cfgToHash(c: WrCfg): Record<string, string> {
  return {
    state: c.state, sessionId: c.sessionId, epoch: String(c.epoch), gen: String(c.gen), version: String(c.version),
    rate: String(c.rate), burst: String(c.burst), maxActive: String(c.maxActive), holdRate: String(c.holdRate),
    holdBudget: String(c.holdBudget), admissionTtlS: String(c.admissionTtlS), redeemWindowS: String(c.redeemWindowS),
    brakeFactor: String(c.brakeFactor), hardPause: c.hardPause ? '1' : '0', autoBrake: c.autoBrake ? '1' : '0',
    requirePhoneVerified: c.requirePhoneVerified ? '1' : '0', turnstileMode: c.turnstileMode,
    messageVi: optStr(c.messageVi), messageEn: optStr(c.messageEn),
    opensAt: String(c.opensAt), prequeueAt: String(c.prequeueAt), closesAt: optNum(c.closesAt),
    autoHardPausedAt: optNum(c.autoHardPausedAt ?? null),
  };
}

export function hashToCfg(h: Record<string, string>): WrCfg {
  const n = (k: string) => Number(h[k]);
  return {
    state: h.state as WrState, sessionId: h.sessionId ?? '', epoch: n('epoch'), gen: n('gen'), version: n('version'),
    rate: n('rate'), burst: n('burst'), maxActive: n('maxActive'), holdRate: n('holdRate'), holdBudget: n('holdBudget'),
    admissionTtlS: n('admissionTtlS'), redeemWindowS: n('redeemWindowS'), brakeFactor: n('brakeFactor'),
    hardPause: h.hardPause === '1', autoBrake: h.autoBrake !== '0', requirePhoneVerified: h.requirePhoneVerified === '1',
    turnstileMode: h.turnstileMode === 'strict' ? 'strict' : 'managed',
    messageVi: parseOptStr(h.messageVi), messageEn: parseOptStr(h.messageEn),
    opensAt: n('opensAt'), prequeueAt: n('prequeueAt'), closesAt: parseOptNum(h.closesAt),
    autoHardPausedAt: parseOptNum(h.autoHardPausedAt),
  };
}

export function entryToHash(e: Entry): Record<string, string> {
  return {
    seq: optNum(e.seq), status: e.status, firstTryAt: optNum(e.firstTryAt), jti: optStr(e.jti),
    admExp: optNum(e.admExp), admJwt: optStr(e.admJwt), holdsUsed: String(e.holdsUsed),
  };
}

function hashToEntry(h: Record<string, string | undefined>): Entry {
  return {
    seq: parseOptNum(h.seq), status: h.status as EntryStatus, firstTryAt: parseOptNum(h.firstTryAt),
    jti: parseOptStr(h.jti), admExp: parseOptNum(h.admExp), admJwt: parseOptStr(h.admJwt),
    holdsUsed: Number(h.holdsUsed || 0),
  };
}

const ENTRY_FIELDS = ['seq', 'status', 'firstTryAt', 'jti', 'admExp', 'admJwt', 'holdsUsed'] as const;

/** Lua entry_reply: [kind, ...fields in ENTRY_FIELDS order]. */
function entryFromReply(r: string[]): Entry {
  const h: Record<string, string | undefined> = {};
  ENTRY_FIELDS.forEach((f, i) => (h[f] = r[i + 1]));
  return hashToEntry(h);
}

// ---------- Lua loading ----------
// Scripts are shared with the Go service and live in backend/internal/wr/store/lua (resolved via
// import.meta.url). The package runs from source (main: src/index.ts, like the rest of the monorepo), so
// no copy step exists. If a build to dist/ is ever added, it must copy those files alongside.

const COMMON = readLua('common');
function readLua(name: string): string {
  return readFileSync(new URL(`../../../../backend/internal/wr/store/lua/${name}.lua`, import.meta.url), 'utf8');
}

const SCRIPTS = {
  wrJoin: { file: 'join', keys: 6 },
  wrRedeem: { file: 'redeem', keys: 8 },
  wrCommitAdmission: { file: 'commit_admission', keys: 1 },
  wrRollbackAdmission: { file: 'rollback_admission', keys: 2 },
  wrRestoreEntry: { file: 'restore_entry', keys: 3 },
  wrLeave: { file: 'leave', keys: 2 },
  wrRenewLeader: { file: 'leader', keys: 1 },
  wrWriteCfg: { file: 'write_cfg', keys: 2 },
  wrAdvance: { file: 'advance', keys: 6 },
  wrSealPrequeue: { file: 'seal_prequeue', keys: 6 },
  wrCounters: { file: 'counters', keys: 5 },
  wrPatchCfg: { file: 'patch_cfg', keys: 2 },
  wrTransition: { file: 'transition', keys: 2 },
  wrPruneActive: { file: 'prune_active', keys: 2 },
  wrSetCeiling: { file: 'set_ceiling', keys: 2 },
  wrWriteStatus: { file: 'write_status', keys: 2 },
  // Task 8: opening (§6.2) and recovery (§9.1)
  wrAssignOpen: { file: 'assign_open', keys: 1 },
  wrResumeSeal: { file: 'resume_seal', keys: 5 },
  wrReserveOverflow: { file: 'reserve_overflow', keys: 3 },
  wrFinishOpening: { file: 'finish_opening', keys: 2 },
  wrForceState: { file: 'force_state', keys: 2 },
  wrUnlinkKeys: { file: 'unlink_keys', keys: 1 },
  wrSeedSession: { file: 'seed_session', keys: 3 },
  wrSetBoot: { file: 'set_boot', keys: 2 },
  wrOpenLock: { file: 'open_lock', keys: 1 },
  wrRestoreCounters: { file: 'restore_counters', keys: 5 },
  wrRestorePassed: { file: 'restore_passed', keys: 2 },
  wrRestoreEntries: { file: 'restore_entries', keys: 3 },
  wrRestoreAdmissions: { file: 'restore_admissions', keys: 2 },
  wrRestoreRevocations: { file: 'restore_revocations', keys: 3 },
  // Task 9: http → controller failover bridge
  wrCompareDel: { file: 'compare_del', keys: 1 },
  wrSettleAdmission: { file: 'settle_admission', keys: 2 },
  wrReleaseReservation: { file: 'release_reservation', keys: 2 },
  // Task 10: admin revoke and the order consumer (non-leader: the customer's own keys only)
  wrRevokeCustomer: { file: 'revoke_customer', keys: 4 },
  wrReleaseActive: { file: 'release_active', keys: 2 },
} as const;
type ScriptName = keyof typeof SCRIPTS;
const SCRIPT_SOURCE = Object.fromEntries(
  Object.entries(SCRIPTS).map(([name, s]) => [name, `${COMMON}\n${readLua(s.file)}`]),
) as Record<ScriptName, string>;

type Cmd = (...args: (string | number)[]) => Promise<unknown>;
type WithCommands = Redis & Record<ScriptName, Cmd>;

// ---------- store ----------

export class WrStore {
  private readonly r: WithCommands;
  readonly k: WrKeys;

  constructor(redis: Redis, qid = 'main') {
    for (const [name, s] of Object.entries(SCRIPTS)) {
      redis.defineCommand(name, { numberOfKeys: s.keys, lua: SCRIPT_SOURCE[name as ScriptName] });
    }
    this.r = redis as WithCommands;
    this.k = wrKeys(qid);
  }

  async readCfg(): Promise<WrCfg | null> {
    const h = await this.r.hgetall(this.k.cfg);
    return Object.keys(h).length === 0 ? null : hashToCfg(h);
  }

  /**
   * Full overwrite of every cfg field, incl. state and gen. Only for seeding: a missing cfg, a new
   * session, or recovery (Task 8). Tick paths use patchCfg / transition, never this.
   */
  async writeCfg(cfg: WrCfg, leaderId: string): Promise<boolean> {
    const flat = Object.entries(cfgToHash(cfg)).flat();
    return (await this.r.wrWriteCfg(this.k.leader, this.k.cfg, leaderId, ...flat)) === 1;
  }

  async join(cid: string, ticketSeq: number | null): Promise<JoinOutcome> {
    const k = this.k;
    const r = (await this.r.wrJoin(
      k.cfg, k.entry(cid), k.rvCid(cid), k.issued, k.ceiling, k.pre,
      cid, ticketSeq === null ? '' : String(ticketSeq), k.prefix,
    )) as string[];
    switch (r[0]) {
      case 'STATE': return { kind: 'STATE', state: r[1] as WrState };
      case 'REVOKED': return { kind: 'REVOKED' };
      case 'NEED_PG_RESTORE': return { kind: 'NEED_PG_RESTORE' };
      case 'CEILING_REACHED': return { kind: 'CEILING_REACHED' };
      case 'ADMITTED': case 'EXISTING': case 'NEW':
        return { kind: r[0], entry: entryFromReply(r) };
      default: throw new Error(`join.lua: unexpected reply ${JSON.stringify(r)}`);
    }
  }

  /**
   * Writes a record restored from PG after NEED_PG_RESTORE. No-op if `e:{cid}` exists by now
   * (a concurrent join won); the caller then just calls join again.
   */
  async restoreEntry(cid: string, e: Entry): Promise<void> {
    const flat = Object.entries(entryToHash(e)).flat();
    await this.r.wrRestoreEntry(this.k.entry(cid), this.k.cfg, this.k.pre, cid, ...flat);
  }

  async redeem(cid: string, ticketSeq: number, jti: string): Promise<RedeemOutcome> {
    const k = this.k;
    const r = (await this.r.wrRedeem(
      k.cfg, k.entry(cid), k.rvCid(cid), k.serving, k.activeClock, k.passed, k.active, k.bucket1,
      String(ticketSeq), jti, k.prefix,
    )) as string[];
    const m = JSON.parse(r[r.length - 1] ?? '{}') as { firstTryAt?: string; usedUp?: number };
    const meta: RedeemMeta = {};
    if (m.firstTryAt !== undefined) meta.firstTryAt = Number(m.firstTryAt);
    if (m.usedUp) meta.usedUp = true;
    switch (r[0]) {
      case 'ADMITTED_EXISTING': return { kind: 'ADMITTED_EXISTING', admJwt: r[1]!, ...meta };
      case 'RESERVED': return { kind: 'RESERVED', jti: r[1]!, exp: Number(r[2]), ...meta };
      case 'PENDING': return { kind: 'PENDING', jti: r[1]!, reservedAt: Number(r[2]), seq: Number(r[3]), ...meta };
      case 'ERROR': {
        const out: RedeemOutcome = { kind: 'ERROR', code: r[1] as WrErrorCode, ...meta };
        if (r[2]) out.details = JSON.parse(r[2]) as object;
        return out;
      }
      default: throw new Error(`redeem.lua: unexpected reply ${JSON.stringify(r)}`);
    }
  }

  /** false = the entry no longer holds that reservation (revoked / rolled back meanwhile). */
  async commitAdmission(cid: string, jti: string, admJwt: string): Promise<boolean> {
    return (await this.r.wrCommitAdmission(this.k.entry(cid), jti, admJwt)) === 1;
  }

  /** Reservation `oldJti` takes the admission PG holds (jti/exp/token). See settle_admission.lua. */
  async settleAdmission(cid: string, oldJti: string, a: { jti: string; expMs: number; token: string }): Promise<boolean> {
    return (await this.r.wrSettleAdmission(this.k.entry(cid), this.k.active, oldJti, a.jti, String(a.expMs), a.token)) === 1;
  }

  /** The reservation of an ADMITTED entry whose JWT is not committed; null otherwise. */
  async pendingAdmission(cid: string): Promise<PendingAdmission | null> {
    const [status, jti, admJwt, seq, resAt, updatedAt] = await this.r.hmget(
      this.k.entry(cid), 'status', 'jti', 'admJwt', 'seq', 'resAt', 'updatedAt');
    if (status !== 'ADMITTED' || !jti || admJwt || !seq) return null;
    return { jti, seq: Number(seq), reservedAt: Number(resAt || updatedAt || 0) };
  }

  async cidRevoked(cid: string): Promise<boolean> {
    return (await this.r.exists(this.k.rvCid(cid))) === 1;
  }

  /** Undoes an UNCOMMITTED reservation only; false = no-op (committed meanwhile, or not current). */
  async rollbackAdmission(cid: string, jti: string): Promise<boolean> {
    return (await this.r.wrRollbackAdmission(this.k.entry(cid), this.k.active, jti)) === 1;
  }

  /** Ends an uncommitted reservation as USED_UP / REVOKED and frees its `active` slot. See release_reservation.lua. */
  /** The status applied (REVOKED stays REVOKED even when USED_UP is asked for), or null = no-op. */
  async releaseReservation(cid: string, jti: string, status: 'USED_UP' | 'REVOKED'): Promise<'USED_UP' | 'REVOKED' | null> {
    const r = await this.r.wrReleaseReservation(this.k.entry(cid), this.k.active, jti, status);
    return r === 'USED_UP' || r === 'REVOKED' ? r : null;
  }

  /** true = PRE/WAITING → ABANDONED happened; false = nothing to leave. */
  async leave(cid: string): Promise<boolean> {
    return (await this.r.wrLeave(this.k.entry(cid), this.k.pre, cid, this.k.prefix)) === 1;
  }

  async getEntry(cid: string): Promise<Entry | null> {
    const h = await this.r.hgetall(this.k.entry(cid));
    return Object.keys(h).length === 0 ? null : hashToEntry(h);
  }

  async acquireLeader(id: string, ttlMs: number): Promise<boolean> {
    return (await this.r.set(this.k.leader, id, 'PX', ttlMs, 'NX')) === 'OK';
  }

  async renewLeader(id: string, ttlMs: number): Promise<boolean> {
    return (await this.r.wrRenewLeader(this.k.leader, id, ttlMs)) === 1;
  }

  /**
   * `skipGaps`: when N+1 lies in a recovery gap (numbers nobody holds), jump over it (and adjacent
   * gaps) instead of stepping; the jump is not counted as called and the gaps are removed in the same Lua.
   */
  async advance(
    leaderId: string, step: number, dtMs: number, counting: boolean, skipGaps = false,
  ): Promise<{ serving: number; activeClock: number }> {
    const k = this.k;
    const r = (await this.r.wrAdvance(
      k.leader, k.issued, k.serving, k.activeClock, k.passed, k.gap,
      leaderId, Math.max(0, Math.floor(step)), Math.max(0, Math.round(dtMs)), counting ? '1' : '0', k.prefix,
      skipGaps ? '1' : '0',
    )) as string[];
    if (r[0] === 'NOT_LEADER') throw new NotLeaderError('advance');
    return { serving: Number(r[1]), activeClock: Number(r[2]) };
  }

  async sealPrequeue(leaderId: string): Promise<{ base: number; size: number } | null> {
    const k = this.k;
    const r = (await this.r.wrSealPrequeue(k.leader, k.cfg, k.pre, k.preSnap, k.issued, k.openSeal, leaderId)) as string[];
    switch (r[0]) {
      case 'NOOP': return null;
      case 'NOT_LEADER': throw new NotLeaderError('sealPrequeue');
      case 'BAD_STATE': throw new Error(`sealPrequeue: state ${r[1] || '(missing)'} cannot be sealed`);
      case 'OK': return { base: Number(r[1]), size: Number(r[2]) };
      default: throw new Error(`seal_prequeue.lua: unexpected reply ${JSON.stringify(r)}`);
    }
  }

  /** Sums stats:{sec} for sec in [fromSec, toSec] (both inclusive). */
  async statsWindow(fromSec: number, toSec: number): Promise<Record<StatsField, number>> {
    const sum = Object.fromEntries(STATS_FIELDS.map((f) => [f, 0])) as Record<StatsField, number>;
    if (toSec < fromSec) return sum;
    const p = this.r.pipeline();
    for (let s = fromSec; s <= toSec; s++) p.hmget(this.k.stats(s), ...STATS_FIELDS);
    const res = (await p.exec()) ?? [];
    for (const [err, vals] of res) {
      if (err) throw err;
      (vals as (string | null)[]).forEach((v, i) => {
        if (v !== null) sum[STATS_FIELDS[i]!] += Number(v);
      });
    }
    return sum;
  }

  // ---------- controller (Task 7) ----------

  /** Leader-gated HSET of only `fields`. Rejects state/gen/epoch. false = not leader or cfg missing. */
  async patchCfg(leaderId: string, fields: CfgPatch): Promise<boolean> {
    const flat = patchToFlat(fields);
    return (await this.r.wrPatchCfg(this.k.leader, this.k.cfg, leaderId, ...flat)) === 1;
  }

  /** CAS: sets state `to` (+ `extra`) only if the current state is `from`. false = state differs / cfg missing. */
  async transition(leaderId: string, from: WrState, to: WrState, extra: CfgPatch = {}): Promise<boolean> {
    const flat = patchToFlat(extra);
    const r = (await this.r.wrTransition(this.k.leader, this.k.cfg, leaderId, from, to, ...flat)) as string[];
    if (r[0] === 'NOT_LEADER') throw new NotLeaderError('transition');
    return r[0] === 'OK';
  }

  /** One consistent read of the tick counters; activeCount = ZCOUNT active (now +inf (Redis TIME). */
  async counters(): Promise<Counters> {
    const k = this.k;
    const r = (await this.r.wrCounters(k.issued, k.serving, k.ceiling, k.activeClock, k.active)) as (string | number)[];
    const [issued, serving, ceiling, activeClock, activeCount] = r.map(Number) as [number, number, number, number, number];
    return { issued, serving, ceiling, activeClock, activeCount };
  }

  /** §6.1 step 6: drop expired members of `active`. Returns the number removed. */
  async pruneActive(leaderId: string): Promise<number> {
    const r = (await this.r.wrPruneActive(this.k.leader, this.k.active, leaderId)) as (string | number)[];
    if (r[0] === 'NOT_LEADER') throw new NotLeaderError('pruneActive');
    return Number(r[1]);
  }

  /** §5.5: raise-only. PG `issued_ceiling` must already hold `value`. Returns the ceiling now in Redis. */
  async setCeiling(leaderId: string, value: number): Promise<number> {
    const r = (await this.r.wrSetCeiling(this.k.leader, this.k.ceiling, leaderId, String(Math.floor(value)))) as string[];
    if (r[0] === 'NOT_LEADER') throw new NotLeaderError('setCeiling');
    return Number(r[1]);
  }

  async writeStatus(leaderId: string, json: string): Promise<boolean> {
    return (await this.r.wrWriteStatus(this.k.leader, this.k.status, leaderId, json)) === 1;
  }

  async readStatus(): Promise<string | null> {
    return this.r.get(this.k.status);
  }

  /** `jti` + `holdsUsed` of each `e:{cid}`, in input order; null where the entry is missing. */
  async readEntryHoldsUsed(cids: string[]): Promise<({ jti: string | null; holdsUsed: number } | null)[]> {
    if (cids.length === 0) return [];
    const p = this.r.pipeline();
    for (const c of cids) p.hmget(this.k.entry(c), 'jti', 'holdsUsed', 'status');
    const res = (await p.exec()) ?? [];
    return res.map(([err, v]) => {
      if (err) throw err;
      const [jti, holds, status] = v as (string | null)[];
      if (status === null || status === undefined) return null;
      return { jti: jti ? jti : null, holdsUsed: Number(holds || 0) };
    });
  }

  // ---------- admin / order consumer (Task 10) ----------

  /**
   * §7.7 revoke, Redis half (PG first). rvc:{cid} 24 h, entry REVOKED, the entry's jti and `jtis` (the
   * customer's live admissions in PG) out of `active` with rv:{jti} for their remaining lifetime.
   */
  async revokeCustomer(cid: string, jtis: { jti: string; ttlMs: number }[]): Promise<void> {
    const k = this.k;
    const flat = jtis.flatMap((x) => [x.jti, String(Math.max(0, Math.floor(x.ttlMs)))]);
    await this.r.wrRevokeCustomer(k.entry(cid), k.rvCid(cid), k.active, k.pre, cid, String(RVC_TTL_MS), k.prefix, ...flat);
  }

  /** §7.6 order.paid: ZREM active jti, only while e:{cid}.jti is that jti. */
  async releaseActive(cid: string, jti: string): Promise<boolean> {
    return (await this.r.wrReleaseActive(this.k.entry(cid), this.k.active, jti)) === 1;
  }

  /**
   * Max ticket-writer lag over the http instances (0 when none). Fields are `lagMs:publishedAtMs`
   * (WriterLifecycle); one older than `staleMs` is ignored: the hash TTL is refreshed by every live
   * publisher, so a dead instance's last report would otherwise count forever.
   */
  async maxWriterLagMs(nowMs: number = Date.now(), staleMs = WRITER_LAG_STALE_MS): Promise<number> {
    const h = await this.r.hgetall(this.k.writerLag);
    let max = 0;
    for (const v of Object.values(h)) {
      const [lag, at] = v.split(':').map(Number);
      if (!Number.isFinite(lag) || !Number.isFinite(at) || nowMs - at! > staleMs) continue;
      max = Math.max(max, lag!);
    }
    return max;
  }

  /** Redis TIME in ms: the one clock both pause stamps (autoHardPausedAt, hard_pause_cleared_at) use. */
  async redisTimeMs(): Promise<number> {
    const [sec, us] = await this.r.time();
    return Number(sec) * 1000 + Math.floor(Number(us) / 1000);
  }

  /** releaseActive for many (customer, jti) pairs in one pipeline. Returns how many were removed. */
  async releaseActiveMany(rows: { customerId: string; jti: string }[]): Promise<number> {
    if (rows.length === 0) return 0;
    const p = this.r.pipeline() as unknown as Record<ScriptName, (...a: string[]) => unknown> & {
      exec(): Promise<[Error | null, unknown][] | null>;
    };
    for (const x of rows) p.wrReleaseActive(this.k.entry(x.customerId), this.k.active, x.jti);
    const res = (await p.exec()) ?? [];
    return res.reduce((n, [err, v]) => {
      if (err) throw err;
      return n + Number(v);
    }, 0);
  }

  /** Sum of one stats:{sec} field (e.g. 'statusOrigin', written outside Lua) for sec in [fromSec, toSec]. */
  async statsFieldWindow(field: string, fromSec: number, toSec: number): Promise<number> {
    if (toSec < fromSec) return 0;
    const p = this.r.pipeline();
    for (let s = fromSec; s <= toSec; s++) p.hget(this.k.stats(s), field);
    const res = (await p.exec()) ?? [];
    return res.reduce((sum, [err, v]) => {
      if (err) throw err;
      return sum + (v === null ? 0 : Number(v));
    }, 0);
  }

  async preCount(): Promise<number> {
    return this.r.scard(this.k.pre);
  }

  // ---------- failover bridge (Task 9, §9.1) ----------
  // POST /internal/redis-events lands on queue-http, the RedisEventSink lives in the controller:
  // http writes the event here, the controller's recovery check takes it every tick.

  async publishFailoverEvent(ev: RedisEvent): Promise<void> {
    await this.r.set(this.k.failoverEvent, JSON.stringify({ ...ev, id: randomUUID() }), 'EX', FAILOVER_EVENT_TTL_S);
  }

  /** Reads and clears the pending event (compare-delete: an event written meanwhile survives). */
  async takeFailoverEvent(): Promise<RedisEvent | null> {
    const raw = await this.r.get(this.k.failoverEvent);
    if (raw === null) return null;
    await this.clearFailoverEvent(raw);
    try {
      const v = JSON.parse(raw) as { type?: unknown; at?: unknown };
      const type = v.type === 'REBOOT' ? 'REBOOT' : 'FAILOVER';
      return { type, at: Number.isFinite(v.at) ? Number(v.at) : Date.now() };
    } catch {
      return { type: 'FAILOVER', at: Date.now() }; // unreadable still means "something happened"
    }
  }

  /** DEL only if the key still holds `raw`. */
  async clearFailoverEvent(raw: string): Promise<boolean> {
    return (await this.r.wrCompareDel(this.k.failoverEvent, raw)) === 1;
  }

  async bootExists(): Promise<boolean> {
    return (await this.r.exists(this.k.boot)) === 1;
  }
  // ---------- opening job (Task 8, §6.2) ----------

  /**
   * The block the seal reserved, written in the same Lua as the seal. null once the job cleaned up.
   * `resume`: written by resumeSeal (Redis lost the snapshot; members go onto the block's free numbers).
   * `ovBase`/`ovSize`: overflow block reserved by reserveOverflow.
   */
  async readOpenSeal(): Promise<OpenSeal | null> {
    const h = await this.r.hgetall(this.k.openSeal);
    if (h.base === undefined) return null;
    return {
      base: Number(h.base), size: Number(h.size), resume: h.resume === '1',
      ovBase: h.ovBase === undefined ? null : Number(h.ovBase),
    };
  }

  /** See resume_seal.lua. false = openSeal already existed (nothing done). */
  async resumeSeal(leaderId: string, base: number, size: number): Promise<boolean> {
    const k = this.k;
    const r = okOrThrow('resumeSeal', await this.r.wrResumeSeal(
      k.leader, k.cfg, k.pre, k.preSnap, k.openSeal, leaderId, String(base), String(size)));
    if (r[0] === 'BAD_STATE') throw new Error(`resumeSeal: state ${r[1] || '(missing)'}`);
    return r[0] === 'OK';
  }

  /** Reserves (once; stored in openSeal) `n` fresh numbers after issued. Returns the base (first = base+1). */
  async reserveOverflow(leaderId: string, n: number): Promise<number> {
    const k = this.k;
    return Number(okOrThrow('reserveOverflow', await this.r.wrReserveOverflow(k.leader, k.openSeal, k.issued, leaderId, String(n)))[1]);
  }

  /** Every member of pre:snap (SSCAN; may contain duplicates, the caller dedupes). */
  async scanPreSnap(): Promise<string[]> {
    const out: string[] = [];
    let cursor = '0';
    do {
      const [next, batch] = await this.r.sscan(this.k.preSnap, cursor, 'COUNT', 5000);
      out.push(...batch);
      cursor = next;
    } while (cursor !== '0');
    return out;
  }

  /** status + seq of each e:{cid}, in input order; null where the entry is missing. */
  async entryStatuses(cids: string[]): Promise<({ status: EntryStatus; seq: number | null } | null)[]> {
    if (cids.length === 0) return [];
    const p = this.r.pipeline();
    for (const c of cids) p.hmget(this.k.entry(c), 'status', 'seq');
    const res = (await p.exec()) ?? [];
    return res.map(([err, v]) => {
      if (err) throw err;
      const [status, seq] = v as (string | null)[];
      return status ? { status: status as EntryStatus, seq: parseOptNum(seq ?? undefined) } : null;
    });
  }

  /** §6.2 step 4, Redis half: seq + WAITING for entries still PRE. `skipped`: cids no longer PRE. */
  async assignOpen(leaderId: string, rows: { cid: string; seq: number }[]): Promise<{ assigned: number; skipped: string[] }> {
    if (rows.length === 0) return { assigned: 0, skipped: [] };
    const flat = rows.flatMap((x) => [x.cid, String(x.seq)]);
    const r = okOrThrow('assignOpen', await this.r.wrAssignOpen(this.k.leader, leaderId, this.k.prefix, ...flat));
    return { assigned: Number(r[1]), skipped: r.slice(2).map(String) };
  }

  /** §6.2 step 5: CAS OPENING → ACTIVE, gen + 1. false = state was not OPENING. */
  async finishOpening(leaderId: string): Promise<boolean> {
    return okOrThrow('finishOpening', await this.r.wrFinishOpening(this.k.leader, this.k.cfg, leaderId))[0] === 'OK';
  }

  /** SET openLock NX PX. `token` is per run, so one run can never renew or release another's lock. */
  async acquireOpenLock(token: string, ttlMs: number): Promise<boolean> {
    return (await this.r.set(this.k.openLock, token, 'PX', ttlMs, 'NX')) === 'OK';
  }

  async renewOpenLock(id: string, ttlMs: number): Promise<boolean> {
    return (await this.r.wrOpenLock(this.k.openLock, id, 'renew', ttlMs)) === 1;
  }

  async releaseOpenLock(id: string): Promise<void> {
    await this.r.wrOpenLock(this.k.openLock, id, 'release', 0);
  }

  /** Leader-gated UNLINK; returns how many keys existed. */
  async unlinkKeys(leaderId: string, keys: string[]): Promise<number> {
    if (keys.length === 0) return 0;
    return Number(okOrThrow('unlinkKeys', await this.r.wrUnlinkKeys(this.k.leader, leaderId, ...keys))[1]);
  }

  // ---------- recovery (Task 8, §9.1) ----------

  /** Sets cfg.state whatever it is, gen + 1. Returns the new gen, or null when cfg is missing. */
  async forceState(leaderId: string, state: WrState): Promise<number | null> {
    const r = okOrThrow('forceState', await this.r.wrForceState(this.k.leader, this.k.cfg, leaderId, state));
    return r[0] === 'OK' ? Number(r[1]) : null;
  }

  async setBoot(leaderId: string, value: string = randomUUID()): Promise<boolean> {
    return (await this.r.wrSetBoot(this.k.leader, this.k.boot, leaderId, value)) === 1;
  }

  /** Recovery gaps (ZSET member 'from:to', score from), ascending. advance.lua consumes them. */
  async readGaps(): Promise<Gap[]> {
    const m = await this.r.zrange(this.k.gap, 0, -1);
    return m.map((x) => {
      const [from, to] = x.split(':');
      return { from: Number(from), to: Number(to) };
    });
  }

  /**
   * serving/activeClock raised to PG's values, issued := max(issued, ceilingFloor), and the gap after
   * `knownIssued` (the highest number PG knows was handed out) recorded. PG ceiling must already be raised.
   */
  async restoreCounters(
    leaderId: string, v: { serving: number; activeClock: number; ceilingFloor: number; knownIssued: number },
  ): Promise<{ oldIssued: number; issued: number }> {
    const k = this.k;
    const r = okOrThrow('restoreCounters', await this.r.wrRestoreCounters(
      k.leader, k.serving, k.activeClock, k.issued, k.gap,
      leaderId, String(v.serving), String(v.activeClock), String(v.ceilingFloor), String(v.knownIssued)));
    return { oldIssued: Number(r[1]), issued: Number(r[2]) };
  }

  /** `passed` members in advance.lua's format (16-digit zero-padded activeClock), score = serving. */
  async restorePassed(leaderId: string, rows: { activeClockMs: number; serving: number }[]): Promise<void> {
    if (rows.length === 0) return;
    const flat = rows.flatMap((x) => [String(x.activeClockMs).padStart(16, '0'), String(x.serving)]);
    if ((await this.r.wrRestorePassed(this.k.leader, this.k.passed, leaderId, ...flat)) !== 1) {
      throw new NotLeaderError('restorePassed');
    }
  }

  /** Returns how many entries were (re)written from PG. */
  async restoreEntries(leaderId: string, rows: RestoreTicket[]): Promise<number> {
    if (rows.length === 0) return 0;
    const flat = rows.flatMap((x) => [x.cid, String(x.updatedAtMs), optNum(x.seq), x.status, optNum(x.firstTryAt)]);
    const k = this.k;
    return Number(okOrThrow('restoreEntries',
      await this.r.wrRestoreEntries(k.leader, k.pre, k.preSnap, leaderId, k.prefix, ...flat))[1]);
  }

  async restoreAdmissions(leaderId: string, rows: RestoreAdmission[]): Promise<number> {
    if (rows.length === 0) return 0;
    const flat = rows.flatMap((x) => [x.cid, x.jti, String(x.seq), String(x.admExp), x.admJwt, String(x.holdsUsed)]);
    const k = this.k;
    return Number(okOrThrow('restoreAdmissions',
      await this.r.wrRestoreAdmissions(k.leader, k.active, leaderId, k.prefix, ...flat))[1]);
  }

  async restoreRevocations(leaderId: string, rows: RestoreRevocation[]): Promise<void> {
    if (rows.length === 0) return;
    const flat = rows.flatMap((x) => [x.kind === 'cid' ? 'c' : 'j', x.id, String(Math.max(1, Math.floor(x.ttlMs)))]);
    const k = this.k;
    okOrThrow('restoreRevocations', await this.r.wrRestoreRevocations(k.leader, k.pre, k.active, leaderId, k.prefix, ...flat));
  }

  /**
   * New session (keys carry no epoch): delete every `wr:{qid}:*` key except `leader` and `openLock`,
   * then write the full cfg and a new boot. Runs ONLY between sessions. cfg goes first, so join/redeem
   * fail closed (WR_RECOVERING) while the SCAN runs. SCAN + leader-gated UNLINK in batches, then a
   * leader-gated seed. Also used by recovery when Redis holds another session's cfg.
   * false = not the leader (nothing deleted, or the deletion stopped at the batch where leadership was lost).
   */
  async resetForSession(leaderId: string, cfg: WrCfg): Promise<boolean> {
    const k = this.k;
    if ((await this.r.get(k.leader)) !== leaderId) return false;
    const keep = new Set<string>([k.leader, k.openLock]);
    const pattern = `${k.prefix.replace(/[*?[\]\\]/g, (c) => `\\${c}`)}*`;
    let cursor = '0';
    try {
      await this.unlinkKeys(leaderId, [k.cfg]);
      do {
        const [next, keys] = await this.r.scan(cursor, 'MATCH', pattern, 'COUNT', 1000);
        cursor = next;
        await this.unlinkKeys(leaderId, keys.filter((x) => !keep.has(x)));
      } while (cursor !== '0');
    } catch (err) {
      if (err instanceof NotLeaderError) return false;
      throw err;
    }
    const flat = Object.entries(cfgToHash(cfg)).flat();
    return (await this.r.wrSeedSession(k.leader, k.cfg, k.boot, leaderId, randomUUID(), ...flat)) === 1;
  }
}
