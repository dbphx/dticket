// Spec 06 §8.2 on queue-http: keeps the recent-activity index in Redis, evaluates the rules after a join or
// redeem, and writes hits to waiting_room_flag in small batches. Nothing here may block or fail a join or
// redeem: evaluation runs detached, and every error is logged and dropped. Flags never revoke anyone.
import { randomUUID } from 'node:crypto';
import { Inject, Injectable, type OnApplicationBootstrap, type OnApplicationShutdown } from '@nestjs/common';
import { wrKeys } from '@dticket/wr-core';
import {
  evaluateFlags, IP_WINDOW_MS, isNewAccountBurstCandidate, subnetOf, SUPERHUMAN_MS,
  type FlagHit, type JoinEvent, type RecentIndex,
} from '../controller/flags.js';
import type { Logger } from '../controller/tick.js';
import type { WrCfg } from '../redis/store.js';
import { consoleLog, HTTP_DEPS, type HttpDeps } from './deps.js';
import type { Caller } from './request.js';

const FLUSH_MS = 1_000;
const MAX_BUFFER = 10_000;
const DEVICE_TTL_S = 86_400;
const NEW_ACCOUNT_TTL_S = 3_600;
const FAST_TTL_S = 3_600;

interface PendingFlag { sessionId: string; customerId: string; hit: FlagHit }

/** `account_created_at` claim: seconds since epoch (number or numeric string) or an ISO date. null = absent. */
export function accountCreatedAtMs(claims: Record<string, unknown>): number | null {
  const v = claims.account_created_at;
  if (typeof v === 'number' && Number.isFinite(v)) return v * 1000;
  if (typeof v === 'string' && v) {
    if (/^\d+$/.test(v)) return Number(v) * 1000;
    const t = Date.parse(v);
    if (Number.isFinite(t)) return t;
  }
  return null;
}

@Injectable()
export class FlagRecorder implements OnApplicationBootstrap, OnApplicationShutdown {
  private readonly k;
  private readonly log: Logger;
  private buf: PendingFlag[] = [];
  private readonly inflight = new Set<Promise<void>>();
  private timer: NodeJS.Timeout | null = null;
  private flushing: Promise<void> | null = null;

  constructor(@Inject(HTTP_DEPS) private readonly d: HttpDeps) {
    this.k = wrKeys(d.qid);
    this.log = d.log ?? consoleLog;
  }

  onApplicationBootstrap(): void {
    this.timer = setInterval(() => void this.flush(), FLUSH_MS);
    this.timer.unref();
  }

  async onApplicationShutdown(): Promise<void> {
    if (this.timer) clearInterval(this.timer);
    this.timer = null;
    await this.settle();
    await this.flush();
  }

  /** After a successful join. Returns at once; the work runs detached. */
  onJoin(cfg: WrCfg, who: Caller, at: number = Date.now()): void {
    const ev: JoinEvent = {
      kind: 'join', cid: who.cid, ip: who.ip, deviceHash: who.deviceHash, at, prequeueAt: cfg.prequeueAt,
      accountCreatedAt: accountCreatedAtMs(who.claims),
    };
    this.detach(cfg.sessionId, ev, () => this.joinIndex(ev));
  }

  /** After a successful redeem of `seq`. Returns at once; the work runs detached. */
  onRedeem(cfg: WrCfg, who: Caller, seq: number, at: number = Date.now()): void {
    const ev: JoinEvent = {
      kind: 'redeem', cid: who.cid, ip: who.ip, deviceHash: who.deviceHash, at, prequeueAt: cfg.prequeueAt,
      accountCreatedAt: accountCreatedAtMs(who.claims),
    };
    this.detach(cfg.sessionId, ev, () => this.redeemIndex(ev, seq));
  }

  /** Waits for every detached evaluation started so far (tests, shutdown). */
  async settle(): Promise<void> {
    while (this.inflight.size > 0) await Promise.allSettled([...this.inflight]);
  }

  /** Writes the buffered hits; one (session, customer, rule) is stored once. Failures drop the batch. */
  async flush(): Promise<void> {
    while (this.flushing) await this.flushing;
    if (this.buf.length === 0) return;
    const batch = this.buf;
    this.buf = [];
    this.flushing = this.write(batch).finally(() => { this.flushing = null; });
    await this.flushing;
  }

  private async write(batch: PendingFlag[]): Promise<void> {
    try {
      await this.d.repo.pool.query(
        `INSERT INTO waiting_room_flag (id, session_id, customer_id, rule, score, details)
         SELECT * FROM unnest($1::uuid[], $2::uuid[], $3::uuid[], $4::text[], $5::int[], $6::jsonb[])
         ON CONFLICT (session_id, customer_id, rule) DO NOTHING`,
        [batch.map(() => randomUUID()), batch.map((x) => x.sessionId), batch.map((x) => x.customerId),
          batch.map((x) => x.hit.rule), batch.map((x) => x.hit.score), batch.map((x) => JSON.stringify(x.hit.details))]);
    } catch (err) {
      this.log.warn('flags: batch write failed; dropped', { err, n: batch.length });
    }
  }

  private detach(sessionId: string, ev: JoinEvent, index: () => Promise<RecentIndex>): void {
    if (!sessionId) return;
    const p = (async () => {
      const hits = evaluateFlags(ev, await index());
      for (const hit of hits) this.push({ sessionId, customerId: ev.cid, hit });
    })().catch((err) => this.log.warn('flags: evaluation failed', { err }))
      .finally(() => { this.inflight.delete(p); });
    this.inflight.add(p);
  }

  private push(f: PendingFlag): void {
    if (this.buf.length >= MAX_BUFFER) {
      this.log.warn('flags: buffer full; hit dropped', { rule: f.hit.rule });
      return;
    }
    this.buf.push(f);
  }

  /** IP: ZSET of cids (10 min window). Device: SET. New accounts in the /24: ZSET (only burst candidates). */
  private async joinIndex(ev: JoinEvent): Promise<RecentIndex> {
    const r: RecentIndex = { ipAccounts: 0, deviceAccounts: 0, newAccountsSameSubnet: 0, fastRedeemAccounts: 0 };
    const m = this.d.redis.multi();
    const counts: [keyof RecentIndex, number][] = []; // slot, reply index of its ZCARD/SCARD
    let n = 0;
    if (ev.ip) {
      const key = `${this.k.prefix}fl:ip:${ev.ip}`;
      m.zadd(key, ev.at, ev.cid).zremrangebyscore(key, '-inf', ev.at - IP_WINDOW_MS).zcard(key).pexpire(key, IP_WINDOW_MS);
      counts.push(['ipAccounts', n + 2]);
      n += 4;
    }
    if (ev.deviceHash) {
      const key = `${this.k.prefix}fl:dev:${ev.deviceHash}`;
      m.sadd(key, ev.cid).scard(key).expire(key, DEVICE_TTL_S);
      counts.push(['deviceAccounts', n + 1]);
      n += 3;
    }
    const subnet = subnetOf(ev.ip);
    if (subnet && isNewAccountBurstCandidate(ev)) {
      const key = `${this.k.prefix}fl:new:${subnet}`;
      m.zadd(key, ev.at, ev.cid).zcard(key).expire(key, NEW_ACCOUNT_TTL_S);
      counts.push(['newAccountsSameSubnet', n + 1]);
      n += 3;
    }
    if (n === 0) return r;
    const res = (await m.exec()) ?? [];
    for (const [slot, i] of counts) r[slot] = replyNumber(res[i]);
    return r;
  }

  /**
   * Latency = activeClock now − activeClock when the number was called (`passed`). activeClock moves once
   * per tick, so a redeem within the tick of the call reads 0 (see report: coarse, flag-only).
   */
  private async redeemIndex(ev: JoinEvent, seq: number): Promise<RecentIndex> {
    const r: RecentIndex = { ipAccounts: 0, deviceAccounts: 0, newAccountsSameSubnet: 0, fastRedeemAccounts: 0 };
    const [hit, clock] = await Promise.all([
      this.d.redis.zrangebyscore(this.k.passed, seq, '+inf', 'WITHSCORES', 'LIMIT', 0, 1),
      this.d.redis.get(this.k.activeClock),
    ]);
    if (hit.length === 0 || clock === null) return r;
    const latency = Math.max(0, Number(clock) - Number(hit[0]));
    ev.redeemLatencyMs = latency;
    if (latency >= SUPERHUMAN_MS) return r;
    const keys = [
      ev.ip ? `${this.k.prefix}fl:fast:ip:${ev.ip}` : null,
      ev.deviceHash ? `${this.k.prefix}fl:fast:dev:${ev.deviceHash}` : null,
    ].filter((x): x is string => x !== null);
    if (keys.length === 0) return r;
    const m = this.d.redis.multi();
    for (const key of keys) m.sadd(key, ev.cid).scard(key).expire(key, FAST_TTL_S);
    const res = (await m.exec()) ?? [];
    r.fastRedeemAccounts = Math.max(...keys.map((_, i) => replyNumber(res[i * 3 + 1])));
    return r;
  }
}

function replyNumber(x: [Error | null, unknown] | undefined): number {
  if (!x) return 0;
  if (x[0]) throw x[0];
  return Number(x[1]);
}
