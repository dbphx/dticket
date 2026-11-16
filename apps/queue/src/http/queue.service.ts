// Spec 06 §7.2–7.5: join, redeem, me, leave. Route classes only adapt HTTP to these methods.
import { decodeJwt } from 'jose';
import { v7 as uuidv7 } from 'uuid';
import { retryAfterMs, signTicket, verifyTicket, wrKeys, type TicketPayload, type WrState } from '@dticket/wr-core';
import type { Logger } from '../controller/tick.js';
import type { Entry, RedeemOutcome, WrCfg } from '../redis/store.js';
import { recovering, wrError, ApiError } from './api-error.js';
import { BacklogEstimator } from './backlog.js';
import { consoleLog, type HttpDeps } from './deps.js';
import { ticketCookie, type Caller } from './request.js';

export const POLL_AFTER_MS = 3000;
const JOIN_LIMIT = 5;          // per account per minute (§7.2 step 1)
const JOIN_WINDOW_S = 60;
const MAX_TICKET_LEN = 2048;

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

  constructor(private readonly d: HttpDeps) {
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

    switch (out.kind) {
      case 'STATE': throw stateError(out.state);
      case 'REVOKED': throw wrError('WR_REVOKED');
      case 'CEILING_REACHED': throw recovering();
      case 'NEED_PG_RESTORE': throw recovering(); // a concurrent writer removed e:{cid} again
      case 'ADMITTED':
        // reserved by a redeem whose JWT is not committed yet: never hand out a null token
        if (!out.entry.admJwt) {
          const ms = 500 + Math.floor(Math.random() * 501);
          throw wrError('WR_BUSY', { retryAfterMs: ms }, { retryAfterS: 1 });
        }
        break;
      case 'NEW':
        this.enqueue(cfg, who, out.entry, true);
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
    const jti = uuidv7();
    // seq 0 is never issued: a pre-queue ticket after opening gets WR_TICKET_STALE with the right one
    const out = await this.d.store.redeem(who.cid, t.seq ?? 0, jti);
    switch (out.kind) {
      case 'ADMITTED_EXISTING': {
        const e = await this.d.store.getEntry(who.cid);
        const exp = e?.admJwt === out.admJwt && e.admExp ? e.admExp : (decodeJwt(out.admJwt).exp ?? 0) * 1000;
        return { admission: out.admJwt, expiresAtMs: exp };
      }
      case 'RESERVED':
        return this.issueAdmission(cfg, who, t.seq as number, out.jti, out.exp);
      case 'ERROR':
        throw await this.redeemError(cfg, who, out);
    }
  }

  /** Sign, INSERT synchronously, then commit the JWT to Redis. Sign/insert failure → rollback + 503. */
  private async issueAdmission(cfg: WrCfg, who: Caller, seq: number, jti: string, expMs: number): Promise<RedeemResult> {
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
      this.log.error('redeem: admission sign/insert failed; rolling back', { err, jti });
      try {
        await this.d.store.rollbackAdmission(who.cid, jti);
      } catch (rbErr) {
        // the reservation stays until admExp; join/redeem answer WR_BUSY meanwhile
        this.log.error('redeem: rollback failed', { err: rbErr, jti });
      }
      throw recovering();
    }
    await this.d.store.commitAdmission(who.cid, jti, jwt);
    const e = await this.d.store.getEntry(who.cid);
    this.enqueue(cfg, who, e ?? { seq, status: 'ADMITTED', firstTryAt: null, jti, admExp: expMs, admJwt: jwt, holdsUsed: 0 }, false);
    return { admission: jwt, expiresAtMs: expMs };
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
        if (e?.status === 'EXPIRED') this.enqueue(cfg, who, e, false);
        return wrError('WR_TICKET_EXPIRED', { reason: e?.status ?? 'NO_ENTRY' });
      }
      default:
        return wrError(out.code, out.details);
    }
  }

  // ---------- GET /wr/v1/me (§7.4) ----------

  async me(cfg: WrCfg, who: Caller, tickets: unknown[]): Promise<EntryView> {
    let e = await this.d.store.getEntry(who.cid);
    if (!e) {
      const t = tickets.map((x) => this.validTicket(x, who.cid, cfg)).find((x) => x !== null);
      e = await this.restore(cfg, who.cid, t?.seq ?? null);
    }
    if (!e) throw wrError('WR_TICKET_EXPIRED', { reason: 'NO_ENTRY' }, { status: 404 });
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
    if (e) this.enqueue(cfg, who, e, false);
  }

  // ---------- helpers ----------

  /** EntryRestorer; a PG failure means we cannot tell → 503, never "new customer". */
  private async restore(cfg: WrCfg, cid: string, ticketSeq: number | null): Promise<Entry | null> {
    try {
      return await this.d.restorer.restoreEntryFromPg(cfg.sessionId, cid, ticketSeq);
    } catch (err) {
      this.log.warn('restore from PG failed', { err });
      throw recovering();
    }
  }

  /** Ruling 8: every entry change goes to waiting_room_ticket; a full buffer → 503. */
  private enqueue(cfg: WrCfg, who: Caller, e: Entry, joined: boolean): void {
    const now = new Date();
    try {
      this.d.writer.enqueue(cfg.sessionId, {
        customerId: who.cid, seq: e.seq, status: e.status, firstTryAtClock: e.firstTryAt,
        // joined_at is only written on INSERT (the upsert never updates it)
        joinedAt: now, updatedAt: now, clientIp: who.ip, deviceHash: who.deviceHash,
      });
    } catch (err) {
      this.log.error('ticket writer enqueue failed', { err, joined });
      throw recovering();
    }
  }
}
