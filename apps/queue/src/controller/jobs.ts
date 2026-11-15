/** Spec 06 §6.2. Holds `openLock`, seals the pre-queue, moves the state to ACTIVE. Safe to re-run. Task 8 implements it. */
export interface OpeningJob {
  run(): Promise<void>;
}

export type RecoveryReason = 'BOOT_MISSING' | 'ISSUED_REGRESSED' | 'FAILOVER_EVENT';

/** Spec 06 §9.1. Task 8 implements it. */
export interface RecoveryJob {
  needed(): Promise<boolean>;
  run(reason: RecoveryReason): Promise<void>;
}
