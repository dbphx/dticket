// Test-only helpers: write Redis state directly through wrKeys so tests can set up
// cfg, serving, passed, ceiling and entries without going through the controller.
import { Redis } from 'ioredis';
import { wrKeys } from '@dticket/wr-core';
import { startRedis, type TestService } from '@dticket/testkit';
import { WrStore, cfgToHash, entryToHash, type Entry, type WrCfg } from '../../src/redis/store.js';

export function defaultCfg(over: Partial<WrCfg> = {}): WrCfg {
  return {
    state: 'ACTIVE', sessionId: 's1', epoch: 7, gen: 1, version: 1,
    rate: 70, burst: 140, maxActive: 21000, holdRate: 150, holdBudget: 6,
    admissionTtlS: 900, redeemWindowS: 600, brakeFactor: 1, hardPause: false, autoBrake: true,
    requirePhoneVerified: true, turnstileMode: 'managed', messageVi: null, messageEn: null,
    opensAt: 1_763_640_000_000, prequeueAt: 1_763_639_100_000, closesAt: null, autoHardPausedAt: null,
    ...over,
  };
}

export interface Ctx {
  svc: TestService;
  redis: Redis;
  store: WrStore;
}

export async function startCtx(): Promise<Ctx> {
  const svc = await startRedis();
  const redis = new Redis(svc.url);
  return { svc, redis, store: new WrStore(redis) };
}

export async function stopCtx(c: Ctx | undefined): Promise<void> {
  if (!c) return;
  c.redis.disconnect();
  await c.svc.stop();
}

export function helpers(redis: Redis, qid = 'main') {
  const k = wrKeys(qid);
  return {
    k,
    /** Full cfg (defaults + overrides); also sets a large ceiling unless told otherwise. */
    async setCfg(over: Partial<WrCfg> = {}, ceiling = 1_000_000) {
      await redis.hset(k.cfg, cfgToHash(defaultCfg(over)));
      await redis.set(k.ceiling, String(ceiling));
    },
    async patchCfg(over: Partial<WrCfg>) {
      const full = cfgToHash(defaultCfg(over));
      const part: Record<string, string> = {};
      for (const key of Object.keys(over)) part[key] = full[key]!;
      await redis.hset(k.cfg, part);
    },
    setServing: (n: number) => redis.set(k.serving, String(n)),
    setIssued: (n: number) => redis.set(k.issued, String(n)),
    setCeiling: (n: number) => redis.set(k.ceiling, String(n)),
    setActiveClock: (ms: number) => redis.set(k.activeClock, String(ms)),
    /** Record that N reached `serving` at `activeClockMs` (same member format as advance.lua). */
    addPassed: (activeClockMs: number, serving: number) =>
      redis.zadd(k.passed, serving, String(activeClockMs).padStart(16, '0')),
    revokeCid: (cid: string) => redis.set(k.rvCid(cid), '1', 'EX', 3600),
    async putEntry(cid: string, e: Partial<Entry>) {
      const full: Entry = {
        seq: null, status: 'WAITING', firstTryAt: null, jti: null, admExp: null, admJwt: null,
        holdsUsed: 0, ...e,
      };
      await redis.del(k.entry(cid));
      await redis.hset(k.entry(cid), entryToHash(full));
      await redis.expire(k.entry(cid), 86_400);
    },
  };
}

export type Helpers = ReturnType<typeof helpers>;

export function seqOf(x: unknown): number {
  const seq = (x as { entry?: { seq?: number | null } }).entry?.seq;
  if (typeof seq !== 'number') throw new Error(`no seq in ${JSON.stringify(x)}`);
  return seq;
}
