export interface GuardLogger {
  info(msg: string, meta?: unknown): void;
  warn(msg: string, meta?: unknown): void;
  error(msg: string, meta?: unknown): void;
}

export const silentLogger: GuardLogger = { info() {}, warn() {}, error() {} };

export type Clock = () => number;

/** withTimeout gave up waiting. The call itself may still complete (and commit) in Redis. */
export class TimeoutError extends Error {
  constructor(what: string, ms: number) { super(`${what}: timed out after ${ms} ms`); this.name = 'TimeoutError'; }
}

/** Rejects with TimeoutError after `ms` so a hung Redis call never stalls the request. */
export function withTimeout<T>(p: Promise<T>, ms: number, what: string): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  const t = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new TimeoutError(what, ms)), ms);
  });
  return Promise.race([p, t]).finally(() => clearTimeout(timer));
}

const CONN_CODES = new Set(['ECONNREFUSED', 'ECONNRESET', 'EPIPE', 'ENOTFOUND', 'EHOSTUNREACH', 'ENETUNREACH', 'ETIMEDOUT']);

/** ioredis errors that mean the connection (or the node) cannot serve, as opposed to one slow call. */
export function isConnectionError(err: unknown): boolean {
  if (!(err instanceof Error)) return false;
  const code = (err as { code?: unknown }).code;
  if (typeof code === 'string' && CONN_CODES.has(code)) return true;
  if (err.name === 'MaxRetriesPerRequestError') return true;
  return err.message.startsWith('Connection is closed') || err.message.startsWith('Stream isn\'t writeable')
    || /^(READONLY|LOADING|MASTERDOWN)\b/.test(err.message);
}

/**
 * M2: a small circuit breaker shared by the guard's Redis callers. ≥ `threshold` consecutive failures
 * within `windowMs` open it for `openMs`; while open, Redis counts as down (in-process fallbacks).
 */
export class RedisBreaker {
  private fails = 0;
  private firstFailAt = 0;
  private openUntil = Number.NEGATIVE_INFINITY;
  constructor(private readonly o: { clock?: Clock; threshold?: number; windowMs?: number; openMs?: number } = {}) {}
  private now(): number { return (this.o.clock ?? Date.now)(); }
  isOpen(): boolean { return this.now() < this.openUntil; }
  success(): void { this.fails = 0; }
  failure(): void {
    const now = this.now();
    if (this.fails === 0 || now - this.firstFailAt > (this.o.windowMs ?? 2_000)) {
      this.fails = 0;
      this.firstFailAt = now;
    }
    if (++this.fails >= (this.o.threshold ?? 5)) {
      this.openUntil = now + (this.o.openMs ?? 5_000);
      this.fails = 0;
    }
  }
}

/**
 * M2: Redis is "down" (in-process fallbacks allowed) only when the client is not connected, the error is
 * connection-class, or the breaker is open. A plain timeout on a ready connection is "slow": callers
 * fail closed (503) instead, because the abandoned call may still commit in Redis.
 */
export function redisDown(redis: { status: string }, err: unknown, breaker: RedisBreaker): boolean {
  return redis.status !== 'ready' || isConnectionError(err) || breaker.isOpen();
}

/** Insertion-ordered Map used as an LRU: get() moves the key to the end, set() evicts the oldest. */
export class Lru<K, V> {
  private readonly m = new Map<K, V>();
  constructor(private readonly max: number) {}
  get(k: K): V | undefined {
    const v = this.m.get(k);
    if (v !== undefined) {
      this.m.delete(k);
      this.m.set(k, v);
    }
    return v;
  }
  set(k: K, v: V): void {
    this.m.delete(k);
    this.m.set(k, v);
    while (this.m.size > this.max) this.m.delete(this.m.keys().next().value as K);
  }
  get size() { return this.m.size; }
}
