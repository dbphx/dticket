export type WrErrorCode =
  | 'WR_OFF' | 'WR_CLOSED' | 'WR_RECOVERING' | 'WR_PAUSED' | 'WR_NOT_YET' | 'WR_TICKET_STALE'
  | 'WR_TICKET_EXPIRED' | 'WR_TICKET_INVALID' | 'WR_REVOKED' | 'WR_BUSY' | 'BOT_CHECK_FAILED'
  | 'PHONE_NOT_VERIFIED' | 'ACCOUNT_BLOCKED' | 'RATE_LIMITED' | 'ADMISSION_REQUIRED' | 'ADMISSION_INVALID'
  | 'ADMISSION_EXPIRED' | 'HOLD_BUDGET_EXCEEDED' | 'INVENTORY_BUSY';

/** Spec 06 §7.8. */
export const HTTP_STATUS: Record<WrErrorCode, number> = {
  WR_OFF: 409, WR_CLOSED: 409, WR_RECOVERING: 503, WR_PAUSED: 503, WR_NOT_YET: 409,
  WR_TICKET_STALE: 409, WR_TICKET_EXPIRED: 410, WR_TICKET_INVALID: 400, WR_REVOKED: 403,
  WR_BUSY: 429, BOT_CHECK_FAILED: 403, PHONE_NOT_VERIFIED: 403, ACCOUNT_BLOCKED: 403, RATE_LIMITED: 429,
  ADMISSION_REQUIRED: 403, ADMISSION_INVALID: 403, ADMISSION_EXPIRED: 403,
  HOLD_BUDGET_EXCEEDED: 429, INVENTORY_BUSY: 503,
};

export class WrError extends Error {
  readonly code: WrErrorCode;
  readonly httpStatus: number;
  readonly details?: object;
  constructor(code: WrErrorCode, details?: object) {
    super(code);
    this.name = 'WrError';
    this.code = code;
    this.httpStatus = HTTP_STATUS[code];
    this.details = details;
  }
}
