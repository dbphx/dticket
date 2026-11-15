import { randomBytes } from 'node:crypto';
import { hostname } from 'node:os';
import type { WrStore } from '../redis/store.js';

export const LEADER_TTL_MS = 3_000;

export function defaultLeaderId(): string {
  return `${hostname()}-${process.pid}-${randomBytes(4).toString('hex')}`;
}

/**
 * Spec 06 §6.1 step 1 / §9.2. Acquire (SET NX PX) when not held, otherwise renew (Lua compare + PEXPIRE).
 * A failed renew means another instance took over: the caller must stop mutating at once.
 */
export class LeaderLock {
  private held = false;

  constructor(private readonly store: WrStore, readonly id: string, private readonly ttlMs = LEADER_TTL_MS) {}

  get isHeld(): boolean {
    return this.held;
  }

  /** `gained` is true on the tick that (re)acquires leadership. */
  async ensure(): Promise<{ leader: boolean; gained: boolean }> {
    if (this.held) {
      if (await this.store.renewLeader(this.id, this.ttlMs)) return { leader: true, gained: false };
      this.held = false;
      return { leader: false, gained: false };
    }
    // renew covers a key that already carries our id (e.g. a lost renew reply)
    this.held = (await this.store.acquireLeader(this.id, this.ttlMs)) || (await this.store.renewLeader(this.id, this.ttlMs));
    return { leader: this.held, gained: this.held };
  }
}
