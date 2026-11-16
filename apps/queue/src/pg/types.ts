import type { EntryStatus, SessionState } from '@dticket/wr-core';

/** Row shapes for the waiting-room tables (camelCase 1:1 with the DDL). bigint columns are JS numbers (< 2^53). */
export interface SessionRow {
  id: string;
  queueId: string;
  epoch: number;
  state: SessionState;
  prequeueAt: Date;
  opensAt: Date;
  closesAt: Date | null;
  rate: number;
  burst: number | null;
  maxActive: number | null;
  holdRate: number;
  holdBudget: number;
  admissionTtlS: number;
  redeemWindowS: number;
  autoBrake: boolean;
  hardPause: boolean;
  /** Set by an admin `resume`; the sync clears an automatic hard-pause only when this is newer (Task 10). */
  hardPauseClearedAt: Date | null;
  requirePhoneVerified: boolean;
  turnstileMode: 'managed' | 'strict';
  messageVi: string | null;
  messageEn: string | null;
  issuedCeiling: number;
  createdBy: string;
  createdAt: Date;
  updatedAt: Date;
}

export interface TicketRow {
  customerId: string;
  seq: number | null;
  status: EntryStatus;
  firstTryAtClock: number | null;
  joinedAt: Date;
  updatedAt: Date;
  clientIp: string | null;
  deviceHash: string | null;
}

export interface AdmissionRow {
  jti: string;
  sessionId: string;
  customerId: string;
  seq: number;
  kid: string;
  token: string;
  redeemedAt: Date;
  expiresAt: Date;
  holdsUsed: number;
  releasedAt: Date | null;
  revokedAt: Date | null;
}

export interface OpenBatchRow {
  sessionId: string;
  batchNo: number;
  baseSeq: number;
  size: number;
  seed: Buffer;
  status: 'RESERVED' | 'ASSIGNED';
}

export interface FlagRow {
  id: string;
  sessionId: string;
  customerId: string;
  rule: string;
  score: number;
  details: unknown;
  status: 'OPEN' | 'REVOKED' | 'DISMISSED';
  createdAt: Date;
}
