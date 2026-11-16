// Spec 06 §7.2–7.5: join, redeem, me, leave. Route classes only adapt HTTP to these methods.
import { decodeJwt } from 'jose';
import { v7 as uuidv7 } from 'uuid';
import { retryAfterMs, signTicket, verifyTicket, wrKeys, type TicketPayload, type WrState } from '@dticket/wr-core';
import type { Logger } from '../controller/tick.js';
import type { Entry, PendingAdmission, RedeemOutcome, WrCfg } from '../redis/store.js';
import { recovering, wrError, ApiError } from './api-error.js';
import { BacklogEstimator } from './backlog.js';
import { consoleLog, type HttpDeps } from './deps.js';
import type { FlagRecorder } from './flag-recorder.js';
import { ticketCookie, type Caller } from './request.js';

export const POLL_AFTER_MS = 3000;
const JOIN_LIMIT = 5;          // per account per minute (§7.2 step 1)
const JOIN_WINDOW_S = 60;
const MAX_TICKET_LEN = 2048;
/** A reservation without a committed JWT older than this is stranded (its request died), not in flight. */
const STRANDED_AFTER_MS = 5_000;
const COMMIT_ATTEMPTS = 3;
const COMMIT_BACKOFF_MS = [50, 150];

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
/** WR_BUSY for a reservation still in flight: retry in 0.5–1 s. */
const inFlightBusy = () => wrError('WR_BUSY', { retryAfterMs: 500 + Math.floor(Math.random() * 501) }, { retryAfterS: 1 });

/**
 * settle(): the admission PG holds, or what happened to the reservation instead. USED_UP = PG's admission
 * for the seq is spent (released after purchase, or expired): the reservation ended as USED_UP.
 */
type Settled = RedeemResult | 'ROLLED_BACK' | 'IN_FLIGHT' | 'USED_UP';

export interface EntryView {
  ticket: string;
  status: Entry['status'];
  seq: number | null;
  admission: string | null;
}
export interface JoinResult extends EntryView { pollAfterMs: number }
export interface RedeemResult { admission: string; expiresAtMs: number }

const asString = (v: unknown): string | undefined => (typeof v === 'string' ? v : undefined);

function stateError(state: WrState): ApiError {
  if (state === 'OFF') return wrError('WR_OFF');
  if (state === 'DRAINING') return wrError('WR_CLOSED');
  return recovering(); // RECOVERING, or anything unexpected: never claim OFF when unsure
}

export class QueueService {
  private readonly log: Logger;
  private readonly k;
  private readonly backlog: BacklogEstimator;

  constructor(private readonly d: HttpDeps, private readonly flags?: FlagRecorder) {
    this.log = d.log ?? consoleLog;
    this.k = wrKeys(d.qid);
    this.backlog = new BacklogEstimator(d.store);
  }

  /** §7 preamble: cfg unreadable (Redis error or lost) → 503 WR_RECOVERING, never WR_OFF. */
  async requireCfg(): Promise<WrCfg> {
    let cfg: WrCfg | null;
    try {
      cfg = await this.d.store.readCfg();
    } catch (err) {
      this.log.warn('cfg read failed', { err });
      throw recovering();
    }
    if (!cfg) throw recovering();
    return cfg;
  }

  /** Ruling 5: signature + kid not compromised (verifyTicket), cid, epoch, qid. Anything else → null. */
  validTicket(raw: unknown, cid: string, cfg: WrCfg): TicketPayload | null {
    if (typeof raw !== 'string' || raw.length === 0 || raw.length > MAX_TICKET_LEN) return null;
    let p: TicketPayload;
    try {
      p = verifyTicket(raw, this.d.ring);
    } catch {
      return null;
    }
    return p.cid === cid && p.ep === cfg.epoch && p.qid === this.d.qid ? p : null;
  }

  signTicketFor(cfg: WrCfg, cid: string, seq: number | null): string {
    return signTicket(
      { v: 1, kid: this.d.ring.activeKid, qid: this.d.qid, ep: cfg.epoch, cid, seq, iat: Math.floor(Date.now() / 1000) },
      this.d.ring,
    );
  }

  // ---------- POST /wr/v1/join (§7.2) ----------

  async join(cfg: WrCfg, who: Caller, body: Record<string, unknown>): Promise<JoinResult> {
    const r = await this.joinOnce(cfg, who, body);
    this.flag(() => this.flags?.onJoin(cfg, who));
    return r;
  }

  private async joinOnce(cfg: WrCfg, who: Caller, body: Record<string, unknown>): Promise<JoinResult> {
    await this.rateLimitJoin(who.cid);
    // step 2 up front from cfg (cheap, and before the identity/turnstile calls); the Lua re-checks it
    if (cfg.state === 'OFF' || cfg.state === 'DRAINING' || cfg.state === 'RECOVERING') throw stateError(cfg.state);

    const c = await this.d.adapters.customers.get(who.cid, who.claims);
    if (cfg.requirePhoneVerified && !c.phoneVerified) throw wrError('PHONE_NOT_VERIFIED');
    if (c.blocked) throw wrError('ACCOUNT_BLOCKED');

    const t = this.validTicket(body.existingTicket, who.cid, cfg);
    if (!t && !(await this.d.adapters.turnstile.verify(asString(body.turnstileToken), 'wr-join', who.ip ?? ''))) {
      throw wrError('BOT_CHECK_FAILED');
    }

    // A pre-queue ticket (seq null) cannot reach Lua branch 4, so restore it here when e:{cid} is gone.
    if (t && t.seq === null && !(await this.d.store.getEntry(who.cid))) await this.restore(cfg, who.cid, null);

    let out = await this.d.store.join(who.cid, t?.seq ?? null);
    if (out.kind === 'NEED_PG_RESTORE') {
      const restored = await this.restore(cfg, who.cid, t!.seq);
      if (restored?.status === 'REVOKED') throw wrError('WR_REVOKED');
      // restored: e exists now, so join answers from it; not restored: the customer is new
      out = await this.d.store.join(who.cid, restored ? t!.seq : null);
    }

    // reserved by a redeem whose JWT is not committed: settle it from PG; never hand out a null token
    if (out.kind === 'ADMITTED' && !out.entry.admJwt) {
      const p = await this.d.store.pendingAdmission(who.cid);
      const r: Settled = p ? await this.settle(cfg, who, p) : 'IN_FLIGHT';
      if (r === 'IN_FLIGHT') throw inFlightBusy();
      if (r === 'USED_UP') {
        // M-5: the number is spent; this join re-queues the customer with a fresh seq (branch 5)
        out = await this.d.store.join(who.cid, null);
      } else if (r !== 'ROLLED_BACK') {
        return {
          ticket: this.signTicketFor(cfg, who.cid, out.entry.seq), status: 'ADMITTED', seq: out.entry.seq,
          admission: r.admission, pollAfterMs: POLL_AFTER_MS,
        };
      } else {
        // stranded reservation rolled back: the customer is WAITING on the same number again
        out = await this.d.store.join(who.cid, out.entry.seq);
      }
      if (out.kind === 'ADMITTED' && !out.entry.admJwt) throw inFlightBusy();
    }

    switch (out.kind) {
      case 'STATE': throw stateError(out.state);
      case 'REVOKED': throw wrError('WR_REVOKED');
      case 'CEILING_REACHED': throw recovering();
      case 'NEED_PG_RESTORE': throw recovering(); // a concurrent writer removed e:{cid} again
      case 'ADMITTED':
        break;
      case 'NEW':
        this.enqueue(cfg, who, out.entry);
        break;
      case 'EXISTING':
        break;
    }
    const e = out.entry;
    return {
      ticket: this.signTicketFor(cfg, who.cid, e.seq), status: e.status, seq: e.seq,
      admission: out.kind === 'ADMITTED' ? e.admJwt : null, pollAfterMs: POLL_AFTER_MS,
    };
  }

  /** INCR + EXPIRE NX: a fixed 60 s window that starts at the account's first join. */
  private async rateLimitJoin(cid: string): Promise<void> {
    const key = this.k.rlJoin(cid);
    const res = await this.d.redis.multi().incr(key).expire(key, JOIN_WINDOW_S, 'NX').pttl(key).exec();
    const n = Number(res?.[0]?.[1] ?? 0);
    if (n > JOIN_LIMIT) {
      const pttl = Number(res?.[2]?.[1] ?? 0);
      throw wrError('RATE_LIMITED', undefined, { retryAfterS: Math.max(1, Math.ceil(pttl / 1000)) });
    }
  }

  // ---------- POST /wr/v1/redeem (§7.3) ----------

  async redeem(cfg: WrCfg, who: Caller, body: Record<string, unknown>): Promise<RedeemResult> {
    const t = this.validTicket(body.ticket, who.cid, cfg);
    if (!t) throw wrError('WR_TICKET_INVALID');
    if (cfg.turnstileMode === 'strict'
      && !(await this.d.adapters.turnstile.verify(asString(body.turnstileToken), 'wr-redeem', who.ip ?? ''))) {
      throw wrError('BOT_CHECK_FAILED');
    }
    const r = await this.redeemOnce(cfg, who, t, false);
    this.flag(() => this.flags?.onRedeem(cfg, who, t.seq as number));
    return r;
  }

  private async redeemOnce(cfg: WrCfg, who: Caller, t: TicketPayload, healed: boolean): Promise<RedeemResult> {
    const jti = uuidv7();
    // seq 0 is never issued: a pre-queue ticket after opening gets WR_TICKET_STALE with the right one
    const out = await this.d.store.redeem(who.cid, t.seq ?? 0, jti);
    // §9.1: a newly set firstTryAt (or the USED_UP flip) must reach PG whatever the outcome, or a Redis
    // loss would restart the customer's redeem window. RESERVED: issueAdmission enqueues the entry once,
    // after the commit (a full writer then cannot strand the fresh reservation).
    const metaChanged = out.firstTryAt !== undefined || out.usedUp === true;
    if (metaChanged && out.kind !== 'RESERVED') {
      const e = await this.d.store.getEntry(who.cid);
      if (e) this.enqueue(cfg, who, e);
    }
    switch (out.kind) {
      case 'ADMITTED_EXISTING': {
        const e = await this.d.store.getEntry(who.cid);
        const exp = e?.admJwt === out.admJwt && e.admExp ? e.admExp : (decodeJwt(out.admJwt).exp ?? 0) * 1000;
        return { admission: out.admJwt, expiresAtMs: exp };
      }
      case 'PENDING': {
        const r = await this.settle(cfg, who, out);
        if (r === 'IN_FLIGHT') throw inFlightBusy();
        if (r === 'USED_UP') throw wrError('WR_TICKET_EXPIRED', { reason: 'USED_UP' });
        if (r !== 'ROLLED_BACK') return r;
        // stranded reservation undone (firstTryAt kept): redeem again, once
        if (healed) throw inFlightBusy();
        return this.redeemOnce(cfg, who, t, true);
      }
      case 'RESERVED':
        return this.issueAdmission(cfg, who, t.seq as number, out.jti, out.exp, metaChanged);
      case 'ERROR':
        throw await this.redeemError(cfg, who, out);
    }
  }

  /**
   * Review fix 1(b)/2: a reservation whose JWT never reached Redis. PG is the truth:
   * - a row for (session, customer, seq) exists → the entry takes its jti/exp/token (jti swapped in `active`
   *   when it differs, e.g. an earlier attempt's INSERT committed) and the token is returned;
   * - no row and the reservation is older than 5 s → its request died: roll it back (firstTryAt stays);
   * - no row, younger → still in flight.
   * Never marks anything revoked or released in PG.
   */
  private async settle(cfg: WrCfg, who: Caller, p: PendingAdmission): Promise<Settled> {
    let row;
    try {
      row = await this.d.repo.admissionForSeq(cfg.sessionId, who.cid, p.seq);
    } catch (err) {
      this.log.warn('settle: PG lookup failed', { err });
      throw recovering();
    }
    if (!row) {
      if (Date.now() - p.reservedAt < STRANDED_AFTER_MS) return 'IN_FLIGHT';
      await this.d.store.rollbackAdmission(who.cid, p.jti);
      this.log.warn('settle: stranded reservation rolled back', { cid: who.cid, jti: p.jti });
      return 'ROLLED_BACK';
    }
    if (row.revokedAt) throw await this.revoked(who, p.jti);
    const expMs = row.expiresAt.getTime();
    if (row.releasedAt || expMs <= Date.now()) {
      // M-2: spent (bought, or ran out): the number is used up and the jti never goes back into `active`
      // S1: an entry revoked meanwhile stays REVOKED; the writer gets the status actually applied
      const applied = await this.d.store.releaseReservation(who.cid, p.jti, 'USED_UP');
      const e = await this.d.store.getEntry(who.cid);
      if (e) this.enqueue(cfg, who, applied && e.status !== applied ? { ...e, status: applied } : e);
      if (applied === 'REVOKED' || e?.status === 'REVOKED') throw wrError('WR_REVOKED');
      return 'USED_UP';
    }
    if (!(await this.d.store.settleAdmission(who.cid, p.jti, { jti: row.jti, expMs, token: row.token }))) {
      // someone else moved the entry on: answer from what it holds now
      const e = await this.d.store.getEntry(who.cid);
      if (e?.status === 'REVOKED' || (await this.d.store.cidRevoked(who.cid))) throw await this.revoked(who, p.jti);
      if (e?.status === 'ADMITTED' && e.admJwt && e.admExp) return { admission: e.admJwt, expiresAtMs: e.admExp };
      throw recovering();
    }
    this.log.warn('settle: admission settled from PG', { cid: who.cid, reserved: p.jti, jti: row.jti });
    const e = await this.d.store.getEntry(who.cid);
    if (e) this.enqueue(cfg, who, e);
    return { admission: row.token, expiresAtMs: expMs };
  }

  /** M-4: a revoked reservation must not hold a maxActive slot. Returns the error to throw. */
  private async revoked(who: Caller, jti: string): Promise<ApiError> {
    try {
      await this.d.store.releaseReservation(who.cid, jti, 'REVOKED');
    } catch (err) {
      this.log.warn('release of a revoked reservation failed', { err, jti });
    }
    return wrError('WR_REVOKED');
  }

  /** Sign, INSERT synchronously, then commit the JWT to Redis. Sign/insert failure → rollback + 503. */
  private async issueAdmission(
    cfg: WrCfg, who: Caller, seq: number, jti: string, expMs: number, metaChanged: boolean,
  ): Promise<RedeemResult> {
    let jwt: string;
    try {
      const iat = Math.floor(Date.now() / 1000);
      jwt = await this.d.signer.sign({
        sub: who.cid, qid: 'main', ep: cfg.epoch, jti, seq, iat, nbf: iat, exp: Math.floor(expMs / 1000),
      });
      await this.d.repo.insertAdmission({
        jti, sessionId: cfg.sessionId, customerId: who.cid, seq, kid: this.d.signer.activeKid, token: jwt,
        redeemedAt: new Date(), expiresAt: new Date(expMs), holdsUsed: 0, releasedAt: null, revokedAt: null,
      });
    } catch (err) {
      // Ambiguous: the INSERT may have committed (lost reply), or an earlier attempt's row holds this seq
      // (23505). If PG has an admission for the seq, adopt it; otherwise undo the reservation.
      this.log.error('redeem: admission sign/insert failed', { err, jti });
      const r = await this.settle(cfg, who, { jti, seq, reservedAt: Date.now() }).catch((e: unknown) => {
        if (e instanceof ApiError && e.code !== 'WR_RECOVERING') throw e;
        return 'IN_FLIGHT' as const;
      });
      if (r === 'USED_UP') throw wrError('WR_TICKET_EXPIRED', { reason: 'USED_UP' });
      if (r !== 'IN_FLIGHT' && r !== 'ROLLED_BACK') return r;
      try {
        await this.d.store.rollbackAdmission(who.cid, jti);
      } catch (rbErr) {
        // the reservation stays; the next join/redeem settles it (stranded after 5 s)
        this.log.error('redeem: rollback failed', { err: rbErr, jti });
      }
      // the 503 stands either way; still try to persist a firstTryAt this call set
      if (metaChanged) await this.tryEnqueueCurrent(cfg, who);
      throw recovering();
    }
    await this.commitWithRetry(who, jti, jwt);
    const e = await this.d.store.getEntry(who.cid);
    this.enqueue(cfg, who, e ?? { seq, status: 'ADMITTED', firstTryAt: null, jti, admExp: expMs, admJwt: jwt, holdsUsed: 0 });
    return { admission: jwt, expiresAtMs: expMs };
  }

  /**
   * The PG row exists, so a failure here must not roll back: retry, then 503 (the next join/redeem settles
   * the entry from PG). false from Lua = the reservation is gone (revoked meanwhile, or settled elsewhere).
   */
  private async commitWithRetry(who: Caller, jti: string, jwt: string): Promise<void> {
    let ok = false;
    for (let i = 0; ; i++) {
      try {
        ok = await this.d.store.commitAdmission(who.cid, jti, jwt);
        break;
      } catch (err) {
        if (i + 1 >= COMMIT_ATTEMPTS) {
          this.log.error('redeem: commitAdmission failed; left for self-heal', { err, jti });
          throw recovering();
        }
        await sleep(COMMIT_BACKOFF_MS[i] ?? 150);
      }
    }
    if (ok) return;
    const e = await this.d.store.getEntry(who.cid);
    if (e?.status === 'REVOKED' || (await this.d.store.cidRevoked(who.cid))) throw await this.revoked(who, jti);
    if (e?.status === 'ADMITTED' && e.jti === jti && e.admJwt === jwt) return;
    throw recovering();
  }

  private async redeemError(cfg: WrCfg, who: Caller, out: Extract<RedeemOutcome, { kind: 'ERROR' }>): Promise<ApiError> {
    const details = (out.details ?? {}) as Record<string, unknown>;
    switch (out.code) {
      case 'WR_TICKET_STALE': {
        const seq = typeof details.seq === 'number' ? details.seq : null;
        const ticket = this.signTicketFor(cfg, who.cid, seq);
        return wrError('WR_TICKET_STALE', { ticket }, { setCookie: ticketCookie(ticket) });
      }
      case 'WR_BUSY': {
        let est = { backlog: 0, effRate: cfg.rate * cfg.brakeFactor };
        try {
          est = await this.backlog.estimate(cfg);
        } catch (err) {
          this.log.warn('backlog estimate failed', { err });
        }
        const ms = retryAfterMs(est.backlog, est.effRate, Math.random);
        return wrError('WR_BUSY', { retryAfterMs: ms }, { retryAfterS: Math.max(1, Math.ceil(ms / 1000)) });
      }
      case 'WR_TICKET_EXPIRED': {
        if (typeof details.reason === 'string') return wrError('WR_TICKET_EXPIRED', { reason: details.reason });
        const e = await this.d.store.getEntry(who.cid);
        if (e?.status === 'EXPIRED') this.enqueue(cfg, who, e);
        return wrError('WR_TICKET_EXPIRED', { reason: e?.status ?? 'NO_ENTRY' });
      }
      default:
        return wrError(out.code, out.details);
    }
  }

  // ---------- GET /wr/v1/me (§7.4) ----------

  async me(cfg: WrCfg, who: Caller, tickets: unknown[]): Promise<EntryView> {
    // revoked is final for the session (§4.3): no ticket, no admission
    if (await this.d.store.cidRevoked(who.cid)) throw wrError('WR_REVOKED');
    let e = await this.d.store.getEntry(who.cid);
    if (!e) {
      const t = tickets.map((x) => this.validTicket(x, who.cid, cfg)).find((x) => x !== null);
      e = await this.restore(cfg, who.cid, t?.seq ?? null);
    }
    if (!e) throw wrError('WR_TICKET_EXPIRED', { reason: 'NO_ENTRY' }, { status: 404 });
    if (e.status === 'REVOKED') throw wrError('WR_REVOKED');
    const live = e.status === 'ADMITTED' && e.admExp !== null && e.admExp > Date.now();
    return {
      ticket: this.signTicketFor(cfg, who.cid, e.seq),
      status: e.status === 'ADMITTED' && !live ? 'USED_UP' : e.status,
      seq: e.seq,
      admission: live ? e.admJwt : null,
    };
  }

  // ---------- DELETE /wr/v1/me (§7.5) ----------

  async leave(cfg: WrCfg, who: Caller): Promise<void> {
    if (!(await this.d.store.leave(who.cid))) return;
    const e = await this.d.store.getEntry(who.cid);
    if (e) this.enqueue(cfg, who, e);
  }

  // ---------- helpers ----------

  /** §8.2 flagging is detached and best effort: it must never fail or slow the request. */
  private flag(fn: () => void): void {
    try {
      fn();
    } catch (err) {
      this.log.warn('flag recorder failed', { err });
    }
  }

  /** EntryRestorer; a PG failure means we cannot tell → 503, never "new customer". */
  private async restore(cfg: WrCfg, cid: string, ticketSeq: number | null): Promise<Entry | null> {
    try {
      return await this.d.restorer.restoreEntryFromPg(cfg.sessionId, cid, ticketSeq);
    } catch (err) {
      this.log.warn('restore from PG failed', { err });
      throw recovering();
    }
  }

  /** Best effort (the caller is already failing): enqueue the entry as it is now. */
  private async tryEnqueueCurrent(cfg: WrCfg, who: Caller): Promise<void> {
    try {
      const e = await this.d.store.getEntry(who.cid);
      if (e) this.enqueue(cfg, who, e);
    } catch {
      // logged by enqueue; nothing more to do
    }
  }

  /** Ruling 8: every entry change goes to waiting_room_ticket; a full buffer → 503. */
  private enqueue(cfg: WrCfg, who: Caller, e: Entry): void {
    const now = new Date();
    try {
      this.d.writer.enqueue(cfg.sessionId, {
        customerId: who.cid, seq: e.seq, status: e.status, firstTryAtClock: e.firstTryAt,
        // joined_at is only written on INSERT (the upsert never updates it)
        joinedAt: now, updatedAt: now, clientIp: who.ip, deviceHash: who.deviceHash,
      });
    } catch (err) {
      this.log.error('ticket writer enqueue failed', { err });
      throw recovering();
    }
  }
}
