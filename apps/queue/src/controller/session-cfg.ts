import { toWrState } from '@dticket/wr-core';
import type { SessionRow } from '../pg/types.js';
import type { CfgPatch, WrCfg } from '../redis/store.js';

/** The PG-owned cfg fields of a session (spec 06 §4.1); `version` = `updated_at` in ms. */
export function sessionParams(s: SessionRow) {
  return {
    sessionId: s.id,
    version: s.updatedAt.getTime(),
    rate: s.rate,
    burst: s.burst ?? s.rate * 2,
    maxActive: s.maxActive ?? s.rate * 300,
    holdRate: s.holdRate,
    holdBudget: s.holdBudget,
    admissionTtlS: s.admissionTtlS,
    redeemWindowS: s.redeemWindowS,
    hardPause: s.hardPause,
    autoBrake: s.autoBrake,
    requirePhoneVerified: s.requirePhoneVerified,
    turnstileMode: s.turnstileMode,
    messageVi: s.messageVi,
    messageEn: s.messageEn,
    opensAt: s.opensAt.getTime(),
    prequeueAt: s.prequeueAt.getTime(),
    closesAt: s.closesAt ? s.closesAt.getTime() : null,
  } satisfies CfgPatch;
}

/** A full cfg seeded from PG (new session, or recovery with cfg lost). */
export function cfgFromSession(s: SessionRow, o: Partial<Pick<WrCfg, 'state' | 'gen' | 'brakeFactor'>> = {}): WrCfg {
  return { ...sessionParams(s), state: o.state ?? toWrState(s.state), epoch: s.epoch, gen: o.gen ?? 0, brakeFactor: o.brakeFactor ?? 1 };
}
