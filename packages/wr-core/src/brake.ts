export interface Health { holdP95Ms: number; pgCpu: number; api5xxPct: number; ts: number }
export interface BrakeState {
  factor: number;
  lastChangeMs: number;
  zeroSinceMs: number | null;
  /** Start of the current continuous run of api5xxPct < 1; null if not currently in one. */
  okSinceMs: number | null;
}

const STALE_MS = 30_000;
const RECOVER_EVERY_MS = 30_000;
const ZERO_RESTART_MS = 60_000;
const round = (n: number) => Math.round(n * 1000) / 1000;

/** Spec 06 §6.4. Call once per 5s evaluation. */
export function nextBrake(prev: BrakeState, h: Health | null, nowMs: number): BrakeState {
  if (!h || nowMs - h.ts > STALE_MS) return prev;

  const okSinceMs = h.api5xxPct < 1 ? (prev.okSinceMs ?? nowMs) : null;

  if (h.api5xxPct > 2) {
    return { factor: 0, lastChangeMs: prev.factor === 0 ? prev.lastChangeMs : nowMs, zeroSinceMs: prev.zeroSinceMs ?? nowMs, okSinceMs };
  }
  if (prev.factor === 0) {
    if (okSinceMs !== null && nowMs - okSinceMs >= ZERO_RESTART_MS) {
      return { factor: 0.2, lastChangeMs: nowMs, zeroSinceMs: null, okSinceMs };
    }
    return { ...prev, okSinceMs };
  }
  if (h.holdP95Ms > 500 || h.pgCpu > 75) {
    return { ...prev, factor: Math.max(0.2, round(prev.factor * 0.7)), lastChangeMs: nowMs, okSinceMs };
  }
  if (nowMs - prev.lastChangeMs >= RECOVER_EVERY_MS && prev.factor < 1) {
    return { ...prev, factor: Math.min(1, round(prev.factor + 0.1)), lastChangeMs: nowMs, okSinceMs };
  }
  return { ...prev, okSinceMs };
}
