/**
 * Context the controller hands to every background job.
 *
 * Contract for implementations (Task 8):
 * - Every Redis write a job makes must be leader-gated: pass `leaderId` to the store method, so
 *   the Lua compares it with `wr:{qid}:leader` in the same script (spec 06 §9.2, two leaders).
 * - A job must stop as soon as `signal.aborted` is true: check it between batches and before each
 *   write. The controller aborts the signal when it loses leadership and on `stop()`. The job is
 *   re-run (idempotently) by whichever instance leads next.
 */
export interface JobCtx {
  leaderId: string;
  signal: AbortSignal;
}

import type { SessionRow } from '../pg/types.js';

/** Spec 06 §6.2. Holds `openLock`, seals the pre-queue, moves the state to ACTIVE. Safe to re-run. */
export interface OpeningJob {
  run(ctx: JobCtx): Promise<void>;
}

export type RecoveryReason = 'BOOT_MISSING' | 'ISSUED_REGRESSED' | 'FAILOVER_EVENT';

/** Spec 06 §9.1. */
export interface RecoveryJob {
  /** `session`: the live session the tick already read (null = none). Omitted → the job reads it. */
  needed(session?: SessionRow | null): Promise<boolean>;
  run(reason: RecoveryReason, ctx: JobCtx): Promise<void>;
}
