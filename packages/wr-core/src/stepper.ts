export interface StepInput {
  rate: number; brakeFactor: number; redeemRatio: number; backlog: number;
  active: number; maxActive: number; issued: number; serving: number;
}

/** Spec 06 §6.3. `redeemRatio` must already be clamped (see computeRedeemRatio). */
export function computeStep(i: StepInput): number {
  const effRate = i.rate * i.brakeFactor;
  if (!(effRate > 0)) return 0;
  if (i.backlog > effRate * 10) return 0;
  if (i.active >= i.maxActive * 0.9) return 0;
  const step = Math.ceil(effRate / i.redeemRatio);
  return Math.max(0, Math.min(step, i.issued - i.serving));
}

/** Spec 06 §6.3: 0.8 for the first 60s after open (or with no samples), else redeems/called in [0.2, 1]. */
export function computeRedeemRatio(redeems: number, called: number, sinceOpenSec: number): number {
  if (sinceOpenSec < 60 || called === 0) return 0.8;
  return Math.min(1, Math.max(0.2, redeems / called));
}

/** called60 * ratio - redeems60: people called, expected to redeem, who have not yet. Floored at 0. */
export function computeBacklog(called60: number, redeems60: number, ratio: number): number {
  return Math.max(0, called60 * ratio - redeems60);
}
