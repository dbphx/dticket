/** Spec 06 §7.3: clamp(1000 * backlog / max(effRate, 1), 500, 5000), then jitter +-30%. `rand` returns [0,1). */
export function retryAfterMs(backlog: number, effRate: number, rand: () => number): number {
  const base = Math.min(5000, Math.max(500, (1000 * backlog) / Math.max(effRate, 1)));
  return Math.round(base * (1 + (rand() * 2 - 1) * 0.3));
}
