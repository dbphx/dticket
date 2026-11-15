export type WrState = 'OFF' | 'PREQUEUE' | 'OPENING' | 'ACTIVE' | 'PAUSED' | 'DRAINING' | 'RECOVERING';
export type SessionState =
  | 'SCHEDULED' | 'PREQUEUE' | 'OPENING' | 'ACTIVE' | 'PAUSED' | 'DRAINING' | 'RECOVERING' | 'ENDED';
export type EntryStatus = 'PRE' | 'WAITING' | 'ADMITTED' | 'USED_UP' | 'ABANDONED' | 'EXPIRED' | 'REVOKED';

/** Spec 06 §4.2: SCHEDULED and ENDED both map to OFF. */
export function toWrState(s: SessionState): WrState {
  return s === 'SCHEDULED' || s === 'ENDED' ? 'OFF' : s;
}
