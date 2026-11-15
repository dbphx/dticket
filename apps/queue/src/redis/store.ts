import { readFileSync } from 'node:fs';
import type { Redis } from 'ioredis';
import { wrKeys, type EntryStatus, type WrErrorCode, type WrKeys, type WrState } from '@dticket/wr-core';

/** Customer entry `e:{cid}` (spec 06 §4.3). Task 11 adds `lastHoldAt` to the same hash. */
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

export type RedeemOutcome =
  | { kind: 'ADMITTED_EXISTING'; admJwt: string }
  | { kind: 'RESERVED'; jti: string; exp: number }
  | { kind: 'ERROR'; code: WrErrorCode; details?: object };

export interface WrCfg {
  state: WrState; sessionId: string; epoch: number; gen: number; version: number;
  rate: number; burst: number; maxActive: number; holdRate: number; holdBudget: number;
  admissionTtlS: number; redeemWindowS: number; brakeFactor: number; hardPause: boolean;
  /** §6.4: false = admin override, brakeFactor stays 1. */
  autoBrake: boolean;
  requirePhoneVerified: boolean; turnstileMode: 'managed' | 'strict'; messageVi: string | null; messageEn: string | null;
  opensAt: number; prequeueAt: number; closesAt: number | null;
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
// Scripts are read at runtime from ./lua next to this module (resolved via import.meta.url).
// The package runs from source (main: src/index.ts, like the rest of the monorepo), so no copy
// step exists. If a build to dist/ is ever added, it must copy src/redis/lua/*.lua alongside.

const COMMON = readLua('common');
function readLua(name: string): string {
  return readFileSync(new URL(`./lua/${name}.lua`, import.meta.url), 'utf8');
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
  wrAdvance: { file: 'advance', keys: 5 },
  wrSealPrequeue: { file: 'seal_prequeue', keys: 5 },
  wrCounters: { file: 'counters', keys: 5 },
  wrPatchCfg: { file: 'patch_cfg', keys: 2 },
  wrTransition: { file: 'transition', keys: 2 },
  wrPruneActive: { file: 'prune_active', keys: 2 },
  wrSetCeiling: { file: 'set_ceiling', keys: 2 },
  wrWriteStatus: { file: 'write_status', keys: 2 },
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
    switch (r[0]) {
      case 'ADMITTED_EXISTING': return { kind: 'ADMITTED_EXISTING', admJwt: r[1]! };
      case 'RESERVED': return { kind: 'RESERVED', jti: r[1]!, exp: Number(r[2]) };
      case 'ERROR': {
        const out: RedeemOutcome = { kind: 'ERROR', code: r[1] as WrErrorCode };
        if (r[2] !== undefined) out.details = JSON.parse(r[2]) as object;
        return out;
      }
      default: throw new Error(`redeem.lua: unexpected reply ${JSON.stringify(r)}`);
    }
  }

  async commitAdmission(cid: string, jti: string, admJwt: string): Promise<void> {
    await this.r.wrCommitAdmission(this.k.entry(cid), jti, admJwt);
  }

  async rollbackAdmission(cid: string, jti: string): Promise<void> {
    await this.r.wrRollbackAdmission(this.k.entry(cid), this.k.active, jti);
  }

  async leave(cid: string): Promise<void> {
    await this.r.wrLeave(this.k.entry(cid), this.k.pre, cid, this.k.prefix);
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

  async advance(leaderId: string, step: number, dtMs: number, counting: boolean): Promise<{ serving: number; activeClock: number }> {
    const k = this.k;
    const r = (await this.r.wrAdvance(
      k.leader, k.issued, k.serving, k.activeClock, k.passed,
      leaderId, Math.max(0, Math.floor(step)), Math.max(0, Math.round(dtMs)), counting ? '1' : '0', k.prefix,
    )) as string[];
    if (r[0] === 'NOT_LEADER') throw new NotLeaderError('advance');
    return { serving: Number(r[1]), activeClock: Number(r[2]) };
  }

  async sealPrequeue(leaderId: string): Promise<{ base: number; size: number } | null> {
    const k = this.k;
    const r = (await this.r.wrSealPrequeue(k.leader, k.cfg, k.pre, k.preSnap, k.issued, leaderId)) as string[];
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

  async bootExists(): Promise<boolean> {
    return (await this.r.exists(this.k.boot)) === 1;
  }
}
