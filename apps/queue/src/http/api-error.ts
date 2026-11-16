import { HTTP_STATUS, type WrErrorCode } from '@dticket/wr-core';

/** Response codes outside spec 06 §7.8. */
export type ExtraCode = 'UNAUTHENTICATED' | 'BAD_REQUEST' | 'NOT_FOUND' | 'CONFLICT' | 'INTERNAL';

const MESSAGES: Partial<Record<WrErrorCode | ExtraCode, string>> = {
  WR_OFF: 'The waiting room is not open.',
  WR_CLOSED: 'The waiting room no longer accepts new customers.',
  WR_RECOVERING: 'The waiting room is temporarily unavailable; retry shortly.',
  WR_PAUSED: 'Admissions are paused.',
  WR_NOT_YET: 'Your number has not been called yet.',
  WR_TICKET_STALE: 'This ticket is out of date; use the ticket in details.',
  WR_TICKET_EXPIRED: 'This ticket is no longer valid; join the queue again.',
  WR_TICKET_INVALID: 'The queue ticket is invalid.',
  WR_REVOKED: 'Access to this sale has been revoked.',
  WR_BUSY: 'Checkout is busy; retry after the given delay.',
  BOT_CHECK_FAILED: 'The bot check failed.',
  PHONE_NOT_VERIFIED: 'A verified phone number is required.',
  ACCOUNT_BLOCKED: 'This account is blocked.',
  RATE_LIMITED: 'Too many requests.',
  UNAUTHENTICATED: 'Authentication required.',
  BAD_REQUEST: 'Bad request.',
  NOT_FOUND: 'Not found.',
  CONFLICT: 'The request conflicts with the current state.',
  INTERNAL: 'Internal error.',
};

/** An error with its full HTTP rendering. The error filter turns it into `{error:{code,message,details}}`. */
export class ApiError extends Error {
  constructor(
    readonly code: WrErrorCode | ExtraCode,
    readonly status: number,
    readonly details?: object,
    readonly opts: { retryAfterS?: number; setCookie?: string } = {},
  ) {
    super(MESSAGES[code] ?? code);
    this.name = 'ApiError';
  }
}

/** §7.8 status; 503s carry Retry-After: 5 unless told otherwise. */
export function wrError(
  code: WrErrorCode, details?: object, o: { status?: number; retryAfterS?: number; setCookie?: string } = {},
): ApiError {
  const status = o.status ?? HTTP_STATUS[code];
  const retryAfterS = o.retryAfterS ?? (status === 503 ? 5 : undefined);
  return new ApiError(code, status, details, { retryAfterS, setCookie: o.setCookie });
}

export const recovering = () => wrError('WR_RECOVERING');

export function messageFor(code: string): string {
  return MESSAGES[code as WrErrorCode] ?? code;
}
