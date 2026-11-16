const MAX_SAMPLES = 5;

/**
 * Server time for the countdown and the staleness check (ruling 4, review fix 2).
 *
 * Primary source: `serverTime` (ms) in origin responses (join/me/redeem/errors), which are never cached.
 * offset = serverTime − midpoint(request sent, response received); the median of the last 5 offsets.
 *
 * Fallback, low confidence: `status.updatedAt` (offset = updatedAt − receivedAt). The CDN may serve /status
 * seconds or minutes old, which would make the clock run slow by that much, so these samples are used only
 * until the first serverTime sample arrives, then discarded and ignored. A body whose updatedAt was already
 * seen (re-served from cache) adds nothing.
 */
export class ServerClock {
  private samples: number[] = [];
  private fromServerTime = false;
  private lastIso: string | null = null;

  constructor(private readonly local: () => number = Date.now) {}

  observeServerTime(serverTimeMs: number, sentAtMs: number, receivedAtMs: number): void {
    if (![serverTimeMs, sentAtMs, receivedAtMs].every(Number.isFinite)) return;
    if (!this.fromServerTime) {
      this.fromServerTime = true;
      this.samples = [];
    }
    this.push(serverTimeMs - (sentAtMs + receivedAtMs) / 2);
  }

  /** Fallback sample from `status.updatedAt`; ignored once a serverTime sample exists. */
  observe(updatedAtIso: string, receivedAtMs: number): void {
    if (this.fromServerTime || updatedAtIso === this.lastIso) return;
    const t = Date.parse(updatedAtIso);
    if (!Number.isFinite(t) || !Number.isFinite(receivedAtMs)) return;
    this.lastIso = updatedAtIso;
    this.push(t - receivedAtMs);
  }

  /** True once the clock rests on serverTime samples. */
  confident(): boolean {
    return this.fromServerTime;
  }

  private push(offset: number): void {
    this.samples.push(offset);
    if (this.samples.length > MAX_SAMPLES) this.samples.shift();
  }

  offsetMs(): number {
    if (this.samples.length === 0) return 0;
    const s = [...this.samples].sort((a, b) => a - b);
    const mid = s.length >> 1;
    return s.length % 2 ? s[mid]! : Math.round((s[mid - 1]! + s[mid]!) / 2);
  }

  now(): number {
    return this.local() + this.offsetMs();
  }
}
