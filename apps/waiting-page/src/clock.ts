const MAX_SAMPLES = 5;

/**
 * Server time from `status.updatedAt` (ruling 4): offset = updatedAt − receivedAt per sample, median of
 * the last 5. A body whose updatedAt we already saw (a CDN re-serving a cached or stale copy) carries no
 * new information and is ignored, so an origin outage stays visible as a growing `updatedAt` age.
 */
export class ServerClock {
  private readonly samples: number[] = [];
  private lastIso: string | null = null;

  constructor(private readonly local: () => number = Date.now) {}

  observe(updatedAtIso: string, receivedAtMs: number): void {
    if (updatedAtIso === this.lastIso) return;
    const t = Date.parse(updatedAtIso);
    if (!Number.isFinite(t) || !Number.isFinite(receivedAtMs)) return;
    this.lastIso = updatedAtIso;
    this.samples.push(t - receivedAtMs);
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
